package service

import (
	"context"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/shamap"
)

// AcquireLocalLedger verifies both trees even for a cached ledger. The
// acquisition keeps any usable roots if peer data is still needed.
func (s *Service) AcquireLocalLedger(ctx context.Context, target *inbound.Ledger) (*ledger.Ledger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hash := target.Hash()
	cached, _ := s.HeldLedgerByHash(hash)
	if cached == nil {
		if closed := s.GetClosedLedger(); closed != nil && closed.Hash() == hash {
			cached = closed
		}
	}
	var h header.LedgerHeader
	var state, tx *shamap.SHAMap
	if cached != nil {
		h = cached.Header()
		if !cached.IsClosed() || h.Hash != hash || header.CalculateHash(h) != hash {
			return nil, nil
		}
	} else {
		stored, err := s.acquisitionHeader(ctx, hash)
		if err != nil || stored == nil {
			return nil, err
		}
		h = *stored
	}
	seq := target.Seq()
	if (seq != 0 && seq != h.LedgerIndex) || h.AccountHash == ([32]byte{}) || h.ValidateCloseTimeResolution() != nil {
		return nil, inbound.ErrHeaderRejected
	}
	if cached != nil {
		var err error
		state, err = cached.StateMapSnapshotContext(ctx)
		if err != nil {
			return nil, err
		}
		tx, err = cached.TxMapSnapshotContext(ctx)
		if err != nil {
			return nil, err
		}
		if root, err := state.Hash(); err != nil || root != h.AccountHash {
			return nil, err
		}
		if root, err := tx.Hash(); err != nil || root != h.TxHash {
			return nil, err
		}
		if verified, err := s.verifyReplayProof(ctx, h, state, tx); err != nil {
			return nil, err
		} else if verified {
			return cached, nil
		}
	}
	pin, pinned, err := s.acquireReplaySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	if pinned {
		defer pin.Release()
	}
	state, missingState, err := s.acquisitionTree(ctx, state, shamap.TypeState, h.AccountHash, h.LedgerIndex)
	if err != nil {
		return nil, err
	}
	tx, missingTx, err := s.acquisitionTree(ctx, tx, shamap.TypeTransaction, h.TxHash, h.LedgerIndex)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if state == nil || tx == nil || len(missingState) != 0 || len(missingTx) != 0 {
		target.SeedLocal(h, state, tx, missingState, missingTx)
		return nil, nil
	}
	if cached != nil {
		return cached, nil
	}
	h.Accepted = true
	l, err := ledger.NewClosedFromHeaderContext(ctx, h, state, tx, s.configuredFees)
	if err != nil {
		return nil, err
	}
	s.historyComponent.mu.Lock()
	s.cachePersistedLedgerLocked(l)
	s.historyComponent.mu.Unlock()
	return l, nil
}

func (s *Service) acquisitionHeader(ctx context.Context, hash [32]byte) (*header.LedgerHeader, error) {
	stored, err := s.fetchLedgerRecord(ctx, hash)
	if err != nil || stored == nil {
		return nil, err
	}
	h, err := decodeStoredLedgerHeader(stored, hash)
	if err == nil {
		return h, nil
	}
	// A matching non-ledger preimage is conclusive. A corrupt record
	// says nothing about the requested hash, so peers can still supply it.
	if sha512half.Sum(stored.Data) == hash {
		return nil, inbound.ErrHeaderRejected
	}
	return nil, nil
}

func (s *Service) acquisitionTree(
	ctx context.Context, tree *shamap.SHAMap, kind shamap.Type, root [32]byte, seq uint32,
) (*shamap.SHAMap, []shamap.MissingNode, error) {
	if root == ([32]byte{}) {
		return shamap.New(kind), nil, nil
	}
	if tree == nil || (tree.IsBacked() && !tree.HasResidentOnlyLeaves()) {
		family := s.shamapFamily
		if family == nil {
			return nil, nil, nil
		}
		if s.hasDurableFamily() {
			family = s.durableAdmissionFamily()
		}
		var err error
		tree, err = shamap.NewFromRootHashContext(ctx, kind, root, family)
		if isUnavailableSHAMapNode(err) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
	}
	tree.SetLedgerSeq(seq)
	if err := tree.StartSync(); err != nil {
		return nil, nil, err
	}
	missing, err := tree.GetMissingNodesContext(ctx, 16, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(missing) == 0 {
		if err := tree.FinishSyncContext(ctx); err != nil {
			return nil, nil, err
		}
	}
	return tree, missing, nil
}
