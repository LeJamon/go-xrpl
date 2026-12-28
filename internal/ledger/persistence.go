package ledger

import (
	"context"
	"reflect"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/shamap"
)

// ResidentStateRoot returns live state only for the same backing family.
func (l *Ledger) ResidentStateRoot(family shamap.Family) *shamap.ResidentNode {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.residentRoot == nil || family == nil || !reflect.ValueOf(family).Comparable() || l.residentFamily != family {
		return nil
	}
	return l.residentRoot
}

// PrepareCleanResidencyRelease captures the maps before persistence. Invoke the
// returned function only after both node and header writes have been synced.
// A nil function means the family cannot be compared with the map binding.
func (l *Ledger) PrepareCleanResidencyRelease(family shamap.Family) func() {
	if !reflect.ValueOf(family).Comparable() {
		return nil
	}
	l.mu.RLock()
	stateMap, txMap := l.stateMap, l.txMap
	stateToken := stateMap.PrepareCleanResidencyRelease()
	txToken := txMap.PrepareCleanResidencyRelease()
	l.mu.RUnlock()
	return func() {
		if stateToken != nil && stateToken.Family() == family {
			stateMap.AcknowledgeCleanResidencyRelease(stateToken)
		}
		if txToken != nil && txToken.Family() == family {
			txMap.AcknowledgeCleanResidencyRelease(txToken)
		}
	}
}

// StoreDirtyBatched bounds temporary copies while persisting both ledger trees.
func (l *Ledger) StoreDirtyBatched(ctx context.Context, budget shamap.DirtyMemoryBudget, stateStore, txStore func([]shamap.FlushEntry) error) error {
	l.mu.RLock()
	stateMap, txMap := l.stateMap, l.txMap
	if l.state != StateOpen {
		l.mu.RUnlock()
	} else {
		defer l.mu.RUnlock()
	}
	if stateMap != nil {
		if err := stateMap.StoreDirtyBatched(ctx, budget, stateStore); err != nil {
			return err
		}
	}
	if txMap != nil {
		return txMap.StoreDirtyBatched(ctx, budget, txStore)
	}
	return nil
}

// StateMapSnapshot returns a mutable snapshot of the state map (e.g. for chaining
// one block's output into the next during continuous replay).
func (l *Ledger) StateMapSnapshot() (*shamap.SHAMap, error) {
	return l.StateMapSnapshotContext(context.Background())
}

// StateMapSnapshotContext propagates cancellation through dirty-node persistence.
func (l *Ledger) StateMapSnapshotContext(ctx context.Context) (*shamap.SHAMap, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()

	return l.stateMap.SnapshotMutableContext(ctx)
}

// TxMapSnapshot returns a mutable snapshot of the transaction map.
func (l *Ledger) TxMapSnapshot() (*shamap.SHAMap, error) {
	return l.TxMapSnapshotContext(context.Background())
}

// TxMapSnapshotContext propagates cancellation through dirty-node persistence.
func (l *Ledger) TxMapSnapshotContext(ctx context.Context) (*shamap.SHAMap, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()

	return l.txMap.SnapshotMutableContext(ctx)
}

// Mutable ledgers may have temporary SHAMap forks in flight, so retain the
// ledger read lock through persistence to keep fork ownership serialized.
// Closed and validated ledgers own immutable maps; their map pointers remain
// valid after the ledger lock is released for storage I/O.
func (l *Ledger) StoreStateDirty(store func([]shamap.FlushEntry) error) error {
	l.mu.RLock()
	stateMap := l.stateMap
	if stateMap == nil {
		l.mu.RUnlock()
		return nil
	}
	if l.state != StateOpen {
		l.mu.RUnlock()
	} else {
		defer l.mu.RUnlock()
	}
	return stateMap.StoreDirty(store)
}

func (l *Ledger) StoreTransactionDirty(store func([]shamap.FlushEntry) error) error {
	l.mu.RLock()
	txMap := l.txMap
	if txMap == nil {
		l.mu.RUnlock()
		return nil
	}
	if l.state != StateOpen {
		l.mu.RUnlock()
	} else {
		defer l.mu.RUnlock()
	}
	return txMap.StoreDirty(store)
}

// SetSHAMapFamily backs both ledger maps with the same node family.
func (l *Ledger) SetSHAMapFamily(family shamap.Family) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setStateMapFamilyLocked(family)
	if l.txMap != nil {
		l.txMap.SetFamily(family)
	}
}

func (l *Ledger) SetStateMapFamily(family shamap.Family) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setStateMapFamilyLocked(family)
}

func (l *Ledger) setStateMapFamilyLocked(family shamap.Family) {
	if l.stateMap != nil {
		l.stateMap.SetFamily(family)
		if l.residentRoot != nil {
			l.residentRoot, l.residentFamily = l.stateMap.ResidentStateRoot()
		}
	}
}

func (l *Ledger) SerializeHeader() []byte {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return header.AddRaw(l.header, true)
}
