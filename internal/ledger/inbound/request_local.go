package inbound

import (
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/shamap"
)

// LocalLookup returns a verified closed ledger or seeds the acquisition
// with the header and trees that were available locally.
type LocalLookup func(*Ledger) (*ledger.Ledger, error)

// RequestLocal lets only the creator probe local storage and start peer I/O.
// The active entry reserves the hash while the registry lock is released.
func (t *Tracker) RequestLocal(
	hash [32]byte, seq uint32, factory func() *Ledger, start func(*Ledger), local LocalLookup,
) (*ledger.Ledger, map[string]any, error) {
	if t == nil {
		return nil, nil, nil
	}
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return nil, nil, nil
	}
	if t.terminal[hash].snap.Failed && t.active[hash] == nil {
		snap := t.terminal[hash].snap
		t.mu.Unlock()
		return nil, LedgerRequestJSON(snap), nil
	}
	l, created := t.getOrCreateLocked(hash, seq, factory)
	if created && local != nil {
		l.mu.Lock()
		l.checkingLocal = true
		l.mu.Unlock()
	}
	t.mu.Unlock()
	if l == nil {
		return nil, nil, nil
	}
	if created && local != nil {
		found, err := local(l)
		if errors.Is(err, ErrHeaderRejected) {
			snap := Snapshot{Hash: hash, Seq: l.Seq(), Failed: true}
			if !t.RemoveExpectedWithSnapshot(l, snap, false) {
				return nil, nil, nil
			}
			return nil, LedgerRequestJSON(snap), nil
		}
		if err != nil {
			if t.DiscardExpected(l) {
				l.ReleaseAcquisitionMemory()
			}
			return nil, nil, err
		}
		if found != nil {
			snap := Snapshot{
				Hash: hash, Seq: found.Sequence(), HaveHeader: true,
				HaveState: true, HaveTransactions: true, Complete: true,
			}
			if !t.RemoveExpectedWithSnapshot(l, snap, true) {
				return nil, nil, nil
			}
			return found, nil, nil
		}
		if t.Find(hash) != l {
			return nil, nil, nil
		}
		l.mu.Lock()
		l.checkingLocal = false
		l.lastTimer = l.clock.Now()
		l.mu.Unlock()
	}
	if created && start != nil {
		start(l)
	}
	return nil, LedgerRequestJSON(l.Snapshot()), nil
}

// SeedLocal installs detached trees with their verified missing-node frontiers.
// A nil tree with a nonzero root is waiting for its root node.
func (l *Ledger) SeedLocal(h header.LedgerHeader, state, tx *shamap.SHAMap, missingState, missingTx []shamap.MissingNode) {
	l.workMu.Lock()
	defer l.finishWork()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.retired.Load() || l.state != StateWantBase || l.header != nil {
		return
	}
	l.header = &h
	l.seq = h.LedgerIndex
	l.stateMap, l.txMap = state, tx
	l.haveState = state != nil && len(missingState) == 0
	l.haveTx = h.TxHash == ([32]byte{}) || tx != nil && len(missingTx) == 0
	for _, tree := range []*shamap.SHAMap{state, tx} {
		if tree == nil {
			continue
		}
		tree.ReleaseAcquisitionBudget()
		if l.family != nil {
			tree.SetFamily(l.family)
		}
		tree.SetAcquisitionBudget(l.memory)
	}
	if state == nil {
		l.initialState = [][32]byte{h.AccountHash}
	} else if !l.haveState {
		l.cacheMissingLocked(false, missingState)
	}
	if tx == nil && !l.haveTx {
		l.initialTx = [][32]byte{h.TxHash}
	} else if !l.haveTx {
		l.cacheMissingLocked(true, missingTx)
	}
	if state != nil && (l.haveTx || tx != nil) {
		l.state = StateWantState
	}
	l.recomputeComplete()
}
