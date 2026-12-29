package node

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

const genesisHistoryAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

type accountHistorySubscriptions struct {
	ledger    *service.Service
	networkID uint32
	manager   *subscription.Manager

	mu        sync.Mutex
	byAccount map[string]map[types.AccountHistorySubscriptionSink]*accountHistoryStream
	pending   bool
}

type accountHistoryStream struct {
	conn       types.AccountHistorySubscriptionSink
	account    string
	stop       context.CancelFunc
	stopped    bool
	separation uint32
	historical bool
	next       int64
}

func newAccountHistorySubscriptions(svc *service.Service, networkID uint32, manager *subscription.Manager) *accountHistorySubscriptions {
	return &accountHistorySubscriptions{
		ledger:    svc,
		networkID: networkID,
		manager:   manager,
		byAccount: make(map[string]map[types.AccountHistorySubscriptionSink]*accountHistoryStream),
	}
}

func (h *accountHistorySubscriptions) ValidateSubscribe(conn types.AccountHistorySubscriptionSink, account string) *types.RpcError {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byAccount[account][conn] != nil {
		return rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return nil
}

func (h *accountHistorySubscriptions) Subscribe(conn types.AccountHistorySubscriptionSink, account string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if conn.Context().Err() != nil || h.byAccount[account][conn] != nil {
		return
	}
	if h.byAccount[account] == nil {
		h.byAccount[account] = make(map[types.AccountHistorySubscriptionSink]*accountHistoryStream)
	}
	stream := &accountHistoryStream{account: account, conn: conn}
	h.byAccount[account][conn] = stream
	if tip := h.ledger.GetValidatedLedger(); tip != nil {
		h.startLocked(stream, tip)
	} else {
		h.pending = true
	}
}

func (h *accountHistorySubscriptions) startPending(tip *ledger.Ledger) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.pending || tip == nil {
		return
	}
	for _, streams := range h.byAccount {
		for _, stream := range streams {
			if stream.separation == 0 {
				h.startLocked(stream, tip)
			}
		}
	}
	h.pending = false
}

func (stream *accountHistoryStream) hasHistory(tip *ledger.Ledger) (bool, error) {
	id, err := state.DecodeAccountID(stream.account)
	if err != nil {
		return false, err
	}
	data, err := tip.ReadContext(stream.conn.Context(), keylet.Account(id))
	if err != nil || data == nil {
		return false, err
	}
	if stream.account != genesisHistoryAccount {
		return true, nil
	}
	root, err := state.ParseAccountRoot(data)
	if err != nil {
		return false, err
	}
	return root.Sequence != 1, nil
}

func (h *accountHistorySubscriptions) startLocked(stream *accountHistoryStream, tip *ledger.Ledger) {
	// Replay includes this ledger. Live publication starts strictly after it.
	stream.separation = tip.Sequence()
	historical, err := stream.hasHistory(tip)
	stream.historical = historical
	if stream.stopped || (!historical && err == nil) {
		return
	}
	ctx, cancel := context.WithCancel(stream.conn.Context())
	stream.stop = cancel
	go func() {
		defer cancel()
		if err != nil || h.replay(ctx, stream) != nil {
			h.fail(ctx, stream)
		}
	}()
}

func (h *accountHistorySubscriptions) fail(ctx context.Context, stream *accountHistoryStream) {
	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		return
	}
	h.removeLocked(stream.conn, stream.account, false)
	h.manager.ReleaseAccountHistory(stream.conn, stream.account)
	h.mu.Unlock()
	msg, _ := json.Marshal(rpcerrors.RpcErrorInternal().ResponseFields())
	stream.conn.TrySend(msg)
}

func (h *accountHistorySubscriptions) Unsubscribe(conn types.AccountHistorySubscriptionSink, account string, historyOnly bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(conn, account, historyOnly)
}

func (h *accountHistorySubscriptions) removeLocked(conn types.AccountHistorySubscriptionSink, account string, historyOnly bool) {
	streams := h.byAccount[account]
	stream := streams[conn]
	if stream == nil {
		return
	}
	stream.stopped = true
	if stream.stop != nil {
		stream.stop()
	}
	if historyOnly {
		return
	}
	delete(streams, conn)
	if len(streams) == 0 {
		delete(h.byAccount, account)
	}
}

func (h *accountHistorySubscriptions) RemoveConnection(conn types.AccountHistorySubscriptionSink) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for account := range h.byAccount {
		h.removeLocked(conn, account, false)
	}
}

func (h *accountHistorySubscriptions) HasSubscriptions(conn types.AccountHistorySubscriptionSink) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, streams := range h.byAccount {
		if streams[conn] != nil {
			return true
		}
	}
	return false
}

func (h *accountHistorySubscriptions) publish(pub acceptedPublication, boundary bool) {
	if !pub.event.Validated {
		return
	}
	type delivery struct {
		conn  types.AccountHistorySubscriptionSink
		index int64
		first bool
	}
	var targets []delivery
	h.mu.Lock()
	for _, account := range pub.projection.affectedAccounts {
		for conn, stream := range h.byAccount[account] {
			if pub.event.LedgerIndex <= stream.separation {
				continue
			}
			targets = append(targets, delivery{conn, stream.next, stream.next == 0 && !stream.historical})
			stream.next++
		}
	}
	h.mu.Unlock()
	for _, target := range targets {
		data, err := pub.event.MarshalAccountHistory(target.conn.APIVersion(), target.index, target.first, boundary)
		if err == nil {
			target.conn.TrySend(data)
		}
	}
}

func (h *accountHistorySubscriptions) replay(ctx context.Context, stream *accountHistoryStream) error {
	const searchDepth = 1024
	const pageSize = 200
	index := int64(-1)
	var event service.LedgerAcceptedEvent
	for last := stream.separation; last >= 2 && ctx.Err() == nil; {
		low := uint32(2)
		if last > searchDepth+2 {
			low = last - searchDepth
		}
		info := h.ledger.GetServerInfo()
		if !info.HaveValidatedRange || low < info.ValidatedRangeMin || last > info.ValidatedRangeMax {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(4 * time.Second):
				continue
			}
		}
		var marker *relationaldb.AccountTxMarker
		for ctx.Err() == nil {
			page, err := h.ledger.GetAccountTransactionsWithDelegate(ctx, stream.account, int64(low), int64(last), pageSize, marker, false, nil)
			if err != nil {
				return err
			}
			for i, row := range page.Transactions {
				if err := ctx.Err(); err != nil {
					return err
				}
				msg, projection, err := h.historyEvent(ctx, &event, row)
				if err != nil {
					return err
				}
				first := firstAccountTransaction(stream.account, projection)
				// A full page ends a batch even when the ledger continues on the next page.
				boundary := i+1 == len(page.Transactions) || page.Transactions[i+1].LedgerIndex != row.LedgerIndex
				data, err := msg.MarshalAccountHistory(stream.conn.APIVersion(), index, first, boundary)
				if err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				stream.conn.TrySend(data)
				if first {
					return nil
				}
				index--
			}
			marker = page.Marker
			if marker == nil {
				break
			}
		}
		last = low - 1
	}
	return ctx.Err()
}

func (h *accountHistorySubscriptions) historyEvent(ctx context.Context, event *service.LedgerAcceptedEvent, row query.AccountTransaction) (*rpc.TransactionEvent, *acceptedTransactionProjection, error) {
	if event.LedgerInfo == nil || event.LedgerInfo.Sequence != row.LedgerIndex {
		header, err := h.ledger.GetLedgerContext(ctx, row.LedgerIndex)
		if err != nil {
			return nil, nil, err
		}
		event.LedgerInfo = &service.LedgerInfo{
			Sequence: row.LedgerIndex, Hash: header.Hash,
			CloseTime: time.Unix(protocol.RippleEpochUnix+header.CloseTime, 0),
			Validated: true,
		}
		event.Ledger = nil
	}
	txn, err := tx.EncodeWithVL(row.TxBlob)
	if err != nil {
		return nil, nil, err
	}
	meta, err := tx.EncodeWithVL(row.Meta)
	if err != nil {
		return nil, nil, err
	}
	result := service.TransactionResultEvent{TxHash: row.Hash, TxData: append(txn, meta...), LedgerIndex: row.LedgerIndex, Validated: true}
	projection, err := projectTransactionResult(result, handlers.SyntheticMetadataContext{
		LedgerSequence: row.LedgerIndex,
		CloseTime:      rippleEpochSeconds(event.LedgerInfo.CloseTime),
	})
	if err != nil {
		return nil, nil, err
	}
	if applicable, _ := handlers.TransactionOwnerFundsRequirements(projection.transaction); applicable && event.Ledger == nil {
		event.Ledger, err = h.ledger.GetLedgerBySequenceContext(ctx, row.LedgerIndex)
		if err != nil {
			return nil, nil, err
		}
	}
	msg, _, err := buildProjectedValidatedTransactionEvent(result, projection, event, h.networkID)
	return msg, projection, err
}

func firstAccountTransaction(account string, projection *acceptedTransactionProjection) bool {
	if account == genesisHistoryAccount && projection.transaction["Account"] == account {
		seq, _ := uint32JSONValue(projection.transaction["Sequence"])
		if seq == 1 {
			return true
		}
	}
	nodes, _ := projection.metadata["AffectedNodes"].([]any)
	for _, raw := range nodes {
		wrapper, _ := raw.(map[string]any)
		created, _ := wrapper["CreatedNode"].(map[string]any)
		fields, _ := created["NewFields"].(map[string]any)
		if created["LedgerEntryType"] == "AccountRoot" && fields["Account"] == account {
			return true
		}
	}
	return false
}
