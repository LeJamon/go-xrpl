package subscription

import (
	"errors"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func (sm *Manager) BroadcastToStream(stream types.SubscriptionType, data []byte) int {
	targets := sm.collectStreamTargets(stream)
	sm.deliver(targets, data)
	return len(targets)
}

func (sm *Manager) BroadcastToStreamVersioned(stream types.SubscriptionType, v1, v2 []byte) {
	sm.deliverVersioned(sm.collectStreamTargets(stream), v1, v2)
}

func (sm *Manager) BroadcastAcceptedTransaction(
	encode func(int) ([]byte, error),
	accounts []string,
	issuances func() []string,
	books []types.OrderBookSpec,
) error {
	var ids []string
	return sm.deliverTransaction(encode, func() [][]*connectionRecord {
		if issuances != nil && sm.HasMPTIssuanceSubscribers() {
			ids = issuances()
			issuances = nil
		}
		return [][]*connectionRecord{
			sm.collectStreamTargets(types.SubTransactions),
			sm.collectStreamTargets(types.SubTransactionsProposed),
			sm.collectAccountTargetsForStreams([]types.SubscriptionType{types.SubAccounts, types.SubAccountsProposed}, accounts),
			sm.collectAccountTargets(types.SubMPTIssuances, ids),
			sm.collectOrderBookTargets(books),
		}
	})
}

func (sm *Manager) BroadcastProposedTransaction(encode func(int) ([]byte, error), accounts []string) error {
	return sm.deliverTransaction(encode, func() [][]*connectionRecord {
		return [][]*connectionRecord{
			sm.collectStreamTargets(types.SubTransactionsProposed),
			sm.collectAccountTargets(types.SubAccountsProposed, accounts),
		}
	})
}

func (sm *Manager) BroadcastBookTransaction(encode func(int) ([]byte, error), books []types.OrderBookSpec) error {
	return sm.deliverTransaction(encode, func() [][]*connectionRecord {
		return [][]*connectionRecord{sm.collectOrderBookTargets(books)}
	})
}

func (r *connectionRecord) transactionVersion() int {
	if r.conn.APIVersion() == types.ApiVersion1 {
		return types.ApiVersion1
	}
	return types.ApiVersion2
}

func (sm *Manager) deliverTransaction(encode func(int) ([]byte, error), collect func() [][]*connectionRecord) error {
	var payloads [types.ApiVersion2 + 1][]byte
	prepare := func(version int) error {
		data, err := encode(version)
		if err != nil {
			return err
		}
		if data == nil {
			return errors.New("empty transaction payload")
		}
		payloads[version] = data
		return nil
	}

	revision := sm.subscriptionRevision.Load()
	groups := collect()
	missingVersion := func() int {
		for _, group := range groups {
			for _, record := range group {
				version := record.transactionVersion()
				if payloads[version] == nil {
					return version
				}
			}
		}
		return 0
	}
	// A connection can change its version during encoding even when the
	// subscription indexes stay the same. At most two payloads are needed.
	for payloads[types.ApiVersion1] == nil || payloads[types.ApiVersion2] == nil {
		version := missingVersion()
		if version == 0 {
			break
		}
		if err := prepare(version); err != nil {
			return err
		}
		if current := sm.subscriptionRevision.Load(); current != revision {
			revision = current
			groups = collect()
		}
	}

	for _, group := range groups {
		for _, record := range group {
			for {
				record.deliveryMu.RLock()
				if !record.active {
					record.deliveryMu.RUnlock()
					break
				}
				version := record.transactionVersion()
				if data := payloads[version]; data != nil {
					sm.recordDelivery(record.conn.trySend(data))
					record.deliveryMu.RUnlock()
					break
				}
				record.deliveryMu.RUnlock()

				// A resubscription changed the API version during preparation.
				// Encode outside the lock, then check the connection again.
				if err := prepare(version); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (sm *Manager) collectStreamTargets(stream types.SubscriptionType) []*connectionRecord {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	targets := make([]*connectionRecord, 0, len(sm.streamIndex[stream]))
	for record := range sm.streamIndex[stream] {
		if !record.detaching {
			targets = append(targets, record)
		}
	}
	return targets
}

func (sm *Manager) deliver(targets []*connectionRecord, data []byte) {
	for _, record := range targets {
		record.deliveryMu.RLock()
		if record.active {
			sm.recordDelivery(record.conn.trySend(data))
		}
		record.deliveryMu.RUnlock()
	}
}

func (sm *Manager) deliverVersioned(targets []*connectionRecord, v1, v2 []byte) {
	for _, record := range targets {
		record.deliveryMu.RLock()
		if !record.active {
			record.deliveryMu.RUnlock()
			continue
		}
		data := v2
		if record.conn.APIVersion() == types.ApiVersion1 {
			data = v1
		}
		sm.recordDelivery(record.conn.trySend(data))
		record.deliveryMu.RUnlock()
	}
}

func (sm *Manager) BroadcastToAccountsVersioned(v1, v2 []byte, accounts []string) {
	sm.deliverVersioned(sm.collectAccountTargets(types.SubAccounts, accounts), v1, v2)
}

func (sm *Manager) BroadcastToAccountsProposedVersioned(v1, v2 []byte, accounts []string) {
	sm.deliverVersioned(sm.collectAccountTargets(types.SubAccountsProposed, accounts), v1, v2)
}

func (sm *Manager) BroadcastToAcceptedAccountsVersioned(v1, v2 []byte, accounts []string) {
	sm.deliverVersioned(sm.collectAccountTargetsForStreams([]types.SubscriptionType{
		types.SubAccounts,
		types.SubAccountsProposed,
	}, accounts), v1, v2)
}

// BroadcastToMPTIssuancesVersioned delivers a validated transaction once to
// every connection subscribed to at least one of the given issuance IDs.
func (sm *Manager) BroadcastToMPTIssuancesVersioned(v1, v2 []byte, mptIssuanceIDs []string) {
	sm.deliverVersioned(sm.collectAccountTargets(types.SubMPTIssuances, mptIssuanceIDs), v1, v2)
}

func (sm *Manager) collectAccountTargets(stream types.SubscriptionType, accounts []string) []*connectionRecord {
	return sm.collectAccountTargetsForStreams([]types.SubscriptionType{stream}, accounts)
}

func (sm *Manager) collectAccountTargetsForStreams(streams []types.SubscriptionType, accounts []string) []*connectionRecord {
	if len(accounts) == 0 {
		return nil
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	set := make(map[*connectionRecord]struct{})
	for _, stream := range streams {
		for _, account := range accounts {
			for record := range sm.accountIndex[stream][account] {
				if !record.detaching {
					set[record] = struct{}{}
				}
			}
		}
	}
	targets := make([]*connectionRecord, 0, len(set))
	for record := range set {
		targets = append(targets, record)
	}
	return targets
}

func (sm *Manager) BroadcastToOrderBooksVersioned(v1, v2 []byte, books []types.OrderBookSpec) {
	sm.deliverVersioned(sm.collectOrderBookTargets(books), v1, v2)
}

func (sm *Manager) collectOrderBookTargets(books []types.OrderBookSpec) []*connectionRecord {
	if len(books) == 0 {
		return nil
	}
	canonical := make([]book, 0, len(books))
	for _, spec := range books {
		if book, ok := bookFromSpec(spec); ok {
			canonical = append(canonical, book)
		}
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	set := make(map[*connectionRecord]struct{})
	for _, book := range canonical {
		for record := range sm.bookIndex[book] {
			if !record.detaching {
				set[record] = struct{}{}
			}
		}
	}
	targets := make([]*connectionRecord, 0, len(set))
	for record := range set {
		targets = append(targets, record)
	}
	return targets
}
