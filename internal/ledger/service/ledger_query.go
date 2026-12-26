package service

import (
	"context"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	ledgerselector "github.com/LeJamon/go-xrpl/internal/ledger/selector"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// GetLedgerRange retrieves ledger hashes for a range of sequences.
// The supplied ctx is forwarded to the relational DB lookup.
func (s *Service) GetLedgerRange(ctx context.Context, minSeq, maxSeq uint32) (*query.LedgerRangeResult, error) {
	result := &query.LedgerRangeResult{
		LedgerFirst: minSeq,
		LedgerLast:  maxSeq,
		Hashes:      s.historyComponent.hashesByRange(minSeq, maxSeq),
	}

	// If we have RelationalDB, fill in gaps
	if s.relationalDB != nil && len(result.Hashes) < int(maxSeq-minSeq+1) {
		hashPairs, err := s.relationalDB.Ledger().GetHashesByRange(ctx,
			relationaldb.LedgerIndex(minSeq),
			relationaldb.LedgerIndex(maxSeq))
		if err == nil {
			for seq, pair := range hashPairs {
				if _, exists := result.Hashes[uint32(seq)]; !exists {
					result.Hashes[uint32(seq)] = [32]byte(pair.LedgerHash)
				}
			}
		}
	}

	return result, nil
}

// parentCloseTimeRippleEpoch returns the parent ledger's close time in
// Ripple-epoch seconds. Returns 0 for a nil ledger or pre-epoch time
// so EngineConfig.ParentCloseTime stays uint32-safe.
func parentCloseTimeRippleEpoch(parent *ledger.Ledger) uint32 {
	if parent == nil {
		return 0
	}
	return protocol.ToRippleTime(parent.CloseTime())
}

// GetClosedLedgerForRead reports validation by ancestry without promoting the
// local consensus candidate or requiring its hash to remain in history.
func (s *Service) GetClosedLedgerForRead(ctx context.Context) (*ledger.Ledger, error) {
	closed := s.GetClosedLedger()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if closed == nil {
		return nil, svcerr.ErrNoOpenLedger
	}
	return s.validatedPersistedLedger(ctx, closed)
}

// ResolveLedger selects the ledger named by an RPC ledger selector (an index,
// a hash, or "current", "closed" or "validated") and reports whether it is
// validated. Open-ledger selections return an immutable snapshot, so the
// caller may query the result without holding any service lock.
func (s *Service) ResolveLedger(ctx context.Context, ledgerIndex string) (*ledger.Ledger, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	selection, err := ledgerselector.Parse(ledgerIndex)
	if err != nil {
		return nil, false, serviceLedgerSelectorError(selection, err)
	}
	if hash, ok := selection.Hash(); ok {
		l, err := s.getLedgerByHash(ctx, hash)
		if err != nil {
			return nil, false, err
		}
		return l, l.IsValidated(), nil
	}
	if sequence, ok := selection.Sequence(); ok {
		l, err := s.getLedgerBySequence(ctx, sequence)
		if err != nil {
			return nil, false, serviceLedgerSelectorError(selection, err)
		}
		if l.IsOpen() {
			if l, err = l.SnapshotContext(ctx); err != nil {
				return nil, false, err
			}
		}
		return l, l.IsValidated(), nil
	}

	current := func() (*ledger.Ledger, bool, error) {
		l := s.GetOpenLedger()
		if l == nil {
			return nil, false, nil
		}
		snapshot, err := l.SnapshotContext(ctx)
		return snapshot, err == nil, err
	}
	result, err := ledgerselector.Resolve(selection, ledgerselector.Callbacks[*ledger.Ledger]{
		Absent:  current,
		Current: current,
		Closed: func() (*ledger.Ledger, bool, error) {
			l, err := s.GetClosedLedgerForRead(ctx)
			return l, l != nil, err
		},
		Validated: func() (*ledger.Ledger, bool, error) {
			l := s.GetValidatedLedger()
			return l, l != nil, nil
		},
	})
	if err != nil {
		return nil, false, serviceLedgerSelectorError(selection, err)
	}
	return result.Value, result.Validated, nil
}

func serviceLedgerSelectorError(selection ledgerselector.Selector, err error) error {
	switch {
	case errors.Is(err, ledgerselector.ErrInvalidHash):
		return svcerr.ErrInvalidLedgerHash
	case errors.Is(err, ledgerselector.ErrInvalidIndex), errors.Is(err, ledgerselector.ErrInvalidSelector):
		return svcerr.ErrInvalidLedgerIndex
	case errors.Is(err, ledgerselector.ErrLedgerNotFound):
		switch selection.Kind() {
		case ledgerselector.KindAbsent, ledgerselector.KindCurrent, ledgerselector.KindClosed, ledgerselector.KindValidated:
			return svcerr.ErrNoOpenLedger
		default:
			return svcerr.ErrLedgerNotFound
		}
	default:
		return err
	}
}
