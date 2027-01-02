package adapter

import (
	"context"
	"fmt"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
)

type LocalLedgerLookup func(context.Context, *inbound.Ledger) (*ledger.Ledger, error)

func NewLedgerRequester(
	lookup LocalLedgerLookup,
	acquire func([32]byte, uint32, inbound.LocalLookup) (*ledger.Ledger, map[string]any, error),
) types.LedgerRequester {
	return func(ctx context.Context, hash [32]byte, seq uint32) (types.LedgerReader, map[string]any, error) {
		l, progress, err := acquire(hash, seq, func(target *inbound.Ledger) (*ledger.Ledger, error) {
			return lookup(ctx, target)
		})
		if err != nil || l == nil {
			return nil, progress, err
		}
		return &ledgerReaderAdapter{l: l}, nil, nil
	}
}

// BindStandaloneAcquisitions shares peerless requests with fetch_info until shutdown.
func BindStandaloneAcquisitions(ctx context.Context, services *types.ServiceContainer, lookup LocalLedgerLookup) {
	tracker := inbound.NewTrackerWithClock(nil)
	services.FetchInfo = tracker.RPCInfo
	services.FetchInfoClear = func() { tracker.Clear() }
	services.RequestLedger = NewLedgerRequester(lookup, func(
		hash [32]byte, seq uint32, local inbound.LocalLookup,
	) (*ledger.Ledger, map[string]any, error) {
		if ctx.Err() != nil || (hash == [32]byte{} && seq != 0) {
			return nil, nil, nil
		}
		return tracker.RequestLocal(hash, seq, func() *inbound.Ledger {
			return inbound.NewGeneric(hash, seq, 0, nil)
		}, nil, local)
	})
	go tracker.RunStandalone(ctx)
}

// GetLedgerBySequence returns a ledger by its sequence number
func (a *LedgerServiceAdapter) GetLedgerBySequence(seq uint32) (types.LedgerReader, error) {
	_, reader, err := a.GetLedgerViewBySeq(seq)
	return reader, err
}

// GetLedgerByHash returns a ledger by its hash
func (a *LedgerServiceAdapter) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	l, err := a.svc.GetLedgerByHash(hash)
	if err != nil {
		return nil, err
	}
	return &ledgerReaderAdapter{l: l}, nil
}

func (a *LedgerServiceAdapter) GetLedgerByHashContext(ctx context.Context, hash [32]byte) (types.LedgerReader, error) {
	l, err := a.svc.GetLedgerByHashContext(ctx, hash)
	if err != nil {
		return nil, err
	}
	return &ledgerReaderAdapter{l: l}, nil
}

// GetGenesisAccount returns the genesis account address
func (a *LedgerServiceAdapter) GetGenesisAccount() (string, error) {
	return a.svc.GetGenesisAccount()
}

// ledgerReaderAdapter adapts ledger.Ledger to types.LedgerReader interface
type ledgerReaderAdapter struct {
	l *ledger.Ledger
}

var _ types.LedgerDataSource = (*ledgerReaderAdapter)(nil)

func (a *ledgerReaderAdapter) LedgerView() types.LedgerStateView { return a.l }

func (a *ledgerReaderAdapter) Sequence() uint32 {
	return a.l.Sequence()
}

func (a *ledgerReaderAdapter) Hash() [32]byte {
	return a.l.Hash()
}

func (a *ledgerReaderAdapter) HashOfSeqContext(ctx context.Context, seq uint32) ([32]byte, bool, error) {
	return a.l.HashOfSeqContext(ctx, seq)
}

func (a *ledgerReaderAdapter) ParentHash() [32]byte {
	return a.l.ParentHash()
}

func (a *ledgerReaderAdapter) IsClosed() bool {
	return a.l.IsClosed()
}

func (a *ledgerReaderAdapter) IsValidated() bool {
	return a.l.IsValidated()
}

func (a *ledgerReaderAdapter) TotalDrops() uint64 {
	return a.l.TotalDrops()
}

func (a *ledgerReaderAdapter) CloseTime() int64 {
	return protocol.RippleSeconds(a.l.CloseTime())
}

func (a *ledgerReaderAdapter) CloseTimeResolution() uint32 {
	return uint32(a.l.Header().CloseTimeResolution)
}

func (a *ledgerReaderAdapter) CloseFlags() uint8 {
	return a.l.Header().CloseFlags
}

func (a *ledgerReaderAdapter) ParentCloseTime() int64 {
	return protocol.RippleSeconds(a.l.ParentCloseTime())
}

func (a *ledgerReaderAdapter) TxMapHash() [32]byte {
	return a.l.Header().TxHash
}

func (a *ledgerReaderAdapter) StateMapHash() [32]byte {
	return a.l.Header().AccountHash
}

func (a *ledgerReaderAdapter) ForEachTransaction(fn func(txHash [32]byte, txData []byte) bool) error {
	return a.l.ForEachTransaction(fn)
}

func (a *ledgerReaderAdapter) ForEachTransactionContext(ctx context.Context, fn func(txHash [32]byte, txData []byte) bool) error {
	return a.l.ForEachTransactionContext(ctx, fn)
}

func (a *ledgerReaderAdapter) GetLedgerTransaction(txHash [32]byte) ([]byte, bool, error) {
	return a.l.GetTransaction(txHash)
}

func (a *ledgerReaderAdapter) GetLedgerTransactionContext(ctx context.Context, txHash [32]byte) ([]byte, bool, error) {
	return a.l.GetTransactionContext(ctx, txHash)
}

func (a *ledgerReaderAdapter) ForEachLedgerStateContext(ctx context.Context, fn func(key [32]byte, data []byte) bool) error {
	return a.l.ForEachContext(ctx, fn)
}

func (a *ledgerReaderAdapter) GetLedgerData(ctx context.Context, limit uint32, marker string) (*types.LedgerDataResult, error) {
	return GetLedgerDataForLedger(ctx, a.l, a.l.IsValidated(), limit, marker)
}

func (a *ledgerReaderAdapter) DepositAuthorized(ctx context.Context, sourceAccount, destinationAccount string, credentials []string) (bool, error) {
	return query.DepositAuthorized(ctx, a.l, sourceAccount, destinationAccount, credentials)
}

func (a *ledgerReaderAdapter) LedgerAmendmentRules() *amendment.Rules {
	return a.l.Rules()
}

func (a *ledgerReaderAdapter) LedgerAmendmentRulesWithError() (*amendment.Rules, error) {
	rules := a.l.Rules()
	if rules == nil {
		return nil, fmt.Errorf("ledger %d amendment rules unavailable", a.l.Sequence())
	}
	return rules, nil
}

// GetClosedLedgerView returns a read-only view of the last closed ledger
// for use by pathfinding and other operations that need direct state access.
func (a *LedgerServiceAdapter) GetClosedLedgerView() (types.LedgerStateView, error) {
	l := a.svc.GetClosedLedger()
	if l == nil {
		return nil, fmt.Errorf("no closed ledger available")
	}
	return l, nil
}

func (a *LedgerServiceAdapter) GetLedgerViewByShortcut(ctx context.Context, shortcut string) (types.LedgerStateView, types.LedgerReader, error) {
	l, _, err := a.svc.ResolveLedger(ctx, shortcut)
	if err != nil {
		return nil, nil, err
	}
	return l, &ledgerReaderAdapter{l: l}, nil
}

// GetOpenLedgerView returns an immutable snapshot of the current open ledger,
// plus its metadata reader.
func (a *LedgerServiceAdapter) GetOpenLedgerView() (types.LedgerStateView, types.LedgerReader, error) {
	l := a.svc.GetOpenLedger()
	if l == nil {
		return nil, nil, fmt.Errorf("no open ledger available")
	}
	snapshot, err := l.Snapshot()
	if err != nil {
		return nil, nil, err
	}
	return snapshot, &ledgerReaderAdapter{l: snapshot}, nil
}

// GetLedgerViewBySeq returns a state view of the ledger with the given
// sequence, plus its metadata reader.
func (a *LedgerServiceAdapter) GetLedgerViewBySeq(seq uint32) (types.LedgerStateView, types.LedgerReader, error) {
	l, err := a.svc.GetLedgerBySequence(seq)
	if err != nil {
		return nil, nil, err
	}
	if l.IsOpen() {
		l, err = l.Snapshot()
		if err != nil {
			return nil, nil, err
		}
	}
	return l, &ledgerReaderAdapter{l: l}, nil
}

// GetLedgerViewByHash returns a state view of the ledger with the given
// hash, plus its metadata reader.
func (a *LedgerServiceAdapter) GetLedgerViewByHash(hash [32]byte) (types.LedgerStateView, types.LedgerReader, error) {
	l, err := a.svc.GetLedgerByHash(hash)
	if err != nil {
		return nil, nil, err
	}
	return l, &ledgerReaderAdapter{l: l}, nil
}
