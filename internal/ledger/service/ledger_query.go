package service

import (
	"context"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	ledgerselector "github.com/LeJamon/go-xrpl/internal/ledger/selector"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// GetLedgerRange retrieves ledger hashes for a range of sequences.
// The supplied ctx is forwarded to the relational DB lookup.
func (q *queryFacade) GetLedgerRange(ctx context.Context, minSeq, maxSeq uint32) (*query.LedgerRangeResult, error) {
	result := &query.LedgerRangeResult{
		LedgerFirst: minSeq,
		LedgerLast:  maxSeq,
		Hashes:      q.history.hashesByRange(minSeq, maxSeq),
	}

	// If we have RelationalDB, fill in gaps
	if q.relationalDB != nil && len(result.Hashes) < int(maxSeq-minSeq+1) {
		hashPairs, err := q.relationalDB.Ledger().GetHashesByRange(ctx,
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

type contextLedgerView struct {
	*ledger.Ledger
	ctx context.Context
}

func (v contextLedgerView) Read(k keylet.Keylet) ([]byte, error) {
	return v.Ledger.ReadContext(v.ctx, k)
}

func (v contextLedgerView) Exists(k keylet.Keylet) (bool, error) {
	return v.Ledger.ExistsContext(v.ctx, k)
}

// GetLedgerEntry retrieves a specific ledger entry by its index/key
func (q *queryFacade) GetLedgerEntry(ctx context.Context, entryKey [32]byte, ledgerIndex string) (*query.LedgerEntryResult, error) {
	s := q.service
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetLedger, validated, err := s.resolveLedgerForQuery(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}

	k := keylet.Keylet{Key: entryKey}
	exists, err := targetLedger.ExistsContext(ctx, k)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, svcerr.ErrLedgerEntryNotFound
	}

	data, err := targetLedger.ReadContext(ctx, k)
	if err != nil {
		return nil, err
	}

	return &query.LedgerEntryResult{
		Index:       protocol.Hash256Hex(entryKey),
		LedgerIndex: targetLedger.Sequence(),
		LedgerHash:  targetLedger.Hash(),
		Node:        data,
		Validated:   validated,
	}, nil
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

// GetLedgerData retrieves all ledger state entries with optional pagination
func (q *queryFacade) GetLedgerData(ctx context.Context, ledgerIndex string, limit uint32, marker string) (*query.LedgerDataResult, error) {
	s := q.service
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetLedger, validated, err := s.resolveLedgerForQuery(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}
	return query.GetLedgerDataForLedger(ctx, targetLedger, validated, limit, marker)
}

func (q *queryFacade) resolveLedgerForQuery(ctx context.Context, ledgerIndex string) (*ledger.Ledger, bool, error) {
	s := q.service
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
		s.mu.RLock()
		current := s.currentOpenLedgerLocked()
		if q.history.ledgerBySequence(sequence) == nil &&
			current != nil && current.Sequence() == sequence {
			snapshot, snapshotErr := current.Snapshot()
			s.mu.RUnlock()
			if snapshotErr != nil {
				return nil, false, snapshotErr
			}
			return snapshot, snapshot.IsValidated(), nil
		}
		s.mu.RUnlock()

		l, err := s.getLedgerBySequence(ctx, sequence)
		if err != nil {
			return nil, false, serviceLedgerSelectorError(selection, err)
		}
		return l, l.IsValidated(), nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	current := func() (*ledger.Ledger, bool, error) {
		l := s.currentOpenLedgerLocked()
		if l == nil {
			return nil, false, nil
		}
		snapshot, err := l.Snapshot()
		return snapshot, err == nil, err
	}
	result, err := ledgerselector.Resolve(selection, ledgerselector.Callbacks[*ledger.Ledger]{
		Absent:  current,
		Current: current,
		Closed: func() (*ledger.Ledger, bool, error) {
			l := s.closedLedger
			return l, l != nil, nil
		},
		Validated: func() (*ledger.Ledger, bool, error) {
			l := s.validatedLedger
			return l, l != nil, nil
		},
		BySequence: func(sequence uint32) (*ledger.Ledger, bool, error) {
			if l := q.history.ledgerBySequence(sequence); l != nil {
				return l, true, nil
			}
			if current := s.currentOpenLedgerLocked(); current != nil && current.Sequence() == sequence {
				snapshot, err := current.Snapshot()
				return snapshot, err == nil, err
			}
			return nil, false, nil
		},
	})
	if err != nil {
		return nil, false, serviceLedgerSelectorError(selection, err)
	}
	return result.Value, result.Validated, nil
}

func (s *Service) GetLedgerRange(ctx context.Context, minSeq, maxSeq uint32) (*query.LedgerRangeResult, error) {
	query := s.queryFacade()
	return query.GetLedgerRange(ctx, minSeq, maxSeq)
}

func (s *Service) GetLedgerEntry(
	ctx context.Context,
	entryKey [32]byte,
	ledgerIndex string,
) (*query.LedgerEntryResult, error) {
	query := s.queryFacade()
	return query.GetLedgerEntry(ctx, entryKey, ledgerIndex)
}

func (s *Service) GetLedgerData(
	ctx context.Context,
	ledgerIndex string,
	limit uint32,
	marker string,
) (*query.LedgerDataResult, error) {
	query := s.queryFacade()
	return query.GetLedgerData(ctx, ledgerIndex, limit, marker)
}

func (s *Service) resolveLedgerForQuery(
	ctx context.Context,
	ledgerIndex string,
) (*ledger.Ledger, bool, error) {
	query := s.queryFacade()
	return query.resolveLedgerForQuery(ctx, ledgerIndex)
}

func (s *Service) queryFacade() queryFacade {
	return queryFacade{
		service:      s,
		history:      &s.historyComponent,
		relationalDB: s.relationalDB,
	}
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
