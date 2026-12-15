package ledger

import (
	"context"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/shamap"
)

type canceledSnapshotFamily struct {
	storeCalls int
}

func (f *canceledSnapshotFamily) Fetch(context.Context, [32]byte) ([]byte, error) {
	return nil, nil
}

func (f *canceledSnapshotFamily) StoreBatch(ctx context.Context, _ []shamap.FlushEntry) error {
	f.storeCalls++
	return ctx.Err()
}

type cancelOnSnapshotFamily struct {
	storeCalls int
	cancel     context.CancelFunc
}

func (f *cancelOnSnapshotFamily) Fetch(context.Context, [32]byte) ([]byte, error) {
	return nil, nil
}

func (f *cancelOnSnapshotFamily) StoreBatch(ctx context.Context, _ []shamap.FlushEntry) error {
	f.storeCalls++
	f.cancel()
	return ctx.Err()
}

func TestSnapshotContextPropagatesCancellationAcrossMapCopies(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	family := &cancelOnSnapshotFamily{cancel: cancel}
	stateMap, err := shamap.NewBacked(shamap.TypeState, family)
	if err != nil {
		t.Fatalf("NewBacked state: %v", err)
	}
	txMap, err := shamap.NewBacked(shamap.TypeTransaction, family)
	if err != nil {
		t.Fatalf("NewBacked transaction: %v", err)
	}
	l, err := NewOpenWithHeader(header.LedgerHeader{LedgerIndex: 88}, stateMap, txMap, drops.Fees{})
	if err != nil {
		t.Fatalf("NewOpenWithHeader: %v", err)
	}
	if err := l.Insert(mutAcct(0x81), mutData(0x11)); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if err := l.AddTransaction([32]byte{0x82}, []byte("transaction data")); err != nil {
		t.Fatalf("AddTransaction: %v", err)
	}

	if _, err := l.SnapshotContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("SnapshotContext error = %v, want context.Canceled", err)
	}
	if family.storeCalls != 1 {
		t.Fatalf("StoreBatch calls = %d, want 1", family.storeCalls)
	}
}

func TestIterateStateFromImmutableDoesNotFlush(t *testing.T) {
	l, want := newPersistenceLedger(t, shamap.TypeState, StateClosed, false, 0x71)
	family := &canceledSnapshotFamily{}
	l.SetStateMapFamily(family)
	var visited int
	err := l.IterateStateFrom(t.Context(), [32]byte{}, func(key [32]byte, _ []byte) bool {
		if key != want {
			t.Fatalf("visited %x, want %x", key, want)
		}
		visited++
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if visited != 1 || family.storeCalls != 0 {
		t.Fatalf("visited %d entries with %d writes, want one entry and no writes", visited, family.storeCalls)
	}
}

func TestIterateStateFromMutableUsesSnapshot(t *testing.T) {
	l, first := newPersistenceLedger(t, shamap.TypeState, StateOpen, true, 0x01)
	later := mutAcct(0x91)
	if err := l.Insert(later, mutData(0x31)); err != nil {
		t.Fatal(err)
	}
	var visited [][32]byte
	err := l.IterateStateFrom(t.Context(), [32]byte{}, func(key [32]byte, _ []byte) bool {
		visited = append(visited, key)
		if key == first {
			if err := l.Erase(later); err != nil {
				t.Fatal(err)
			}
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(visited) != 2 || visited[0] != first || visited[1] != later.Key {
		t.Fatalf("walk did not preserve the original snapshot, visited %x", visited)
	}
}

func TestContextIterationCancelsDirtySnapshotBeforeTraversal(t *testing.T) {
	family := &canceledSnapshotFamily{}
	stateMap, err := shamap.NewBacked(shamap.TypeState, family)
	if err != nil {
		t.Fatalf("NewBacked state: %v", err)
	}
	txMap, err := shamap.NewBacked(shamap.TypeTransaction, family)
	if err != nil {
		t.Fatalf("NewBacked transaction: %v", err)
	}
	l, err := NewOpenWithHeader(header.LedgerHeader{LedgerIndex: 88}, stateMap, txMap, drops.Fees{})
	if err != nil {
		t.Fatalf("NewOpenWithHeader: %v", err)
	}
	if err := l.Insert(mutAcct(0x81), mutData(0x11)); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if err := l.AddTransaction([32]byte{0x82}, []byte("transaction data")); err != nil {
		t.Fatalf("AddTransaction: %v", err)
	}

	tests := map[string]func(context.Context, func() bool) error{
		"state snapshot": func(ctx context.Context, _ func() bool) error {
			_, err := l.StateMapSnapshotContext(ctx)
			return err
		},
		"transaction snapshot": func(ctx context.Context, _ func() bool) error {
			_, err := l.TxMapSnapshotContext(ctx)
			return err
		},
		"state foreach": func(ctx context.Context, traversed func() bool) error {
			return l.ForEachContext(ctx, func([32]byte, []byte) bool { return traversed() })
		},
		"state iterate": func(ctx context.Context, traversed func() bool) error {
			return l.IterateStateFrom(ctx, [32]byte{}, func([32]byte, []byte) bool { return traversed() })
		},
		"transaction foreach": func(ctx context.Context, traversed func() bool) error {
			return l.ForEachTransactionContext(ctx, func([32]byte, []byte) bool { return traversed() })
		},
	}

	for name, iterate := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			traversed := false
			callsBefore := family.storeCalls
			err := iterate(ctx, func() bool {
				traversed = true
				return true
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iteration error = %v, want context.Canceled", err)
			}
			if traversed {
				t.Fatal("iteration traversed after canceled snapshot persistence")
			}
			if family.storeCalls != callsBefore {
				t.Fatalf("pre-canceled operation called StoreBatch: calls = %d, want %d", family.storeCalls, callsBefore)
			}
		})
	}
}
