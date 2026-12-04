package service

import (
	"runtime"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

func TestCountsLocalTransactionsRequireTransactionTables(t *testing.T) {
	cfg := DefaultConfig()
	checkCount := func(want int) {
		t.Helper()
		svc, err := New(cfg)
		require.NoError(t, err)
		svc.localTxs.PushBack(1, openledger.PendingTx{Hash: [32]byte{1}})
		require.Equal(t, want, svc.Counts().LocalTxs)
	}
	checkCount(0)

	db, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cfg.RelationalDB = db
	checkCount(1)
}

func TestCountsIncludesLiveLedgerSnapshots(t *testing.T) {
	svc, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := svc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Stop()

	const n = 12
	snapshots := make([]*ledger.Ledger, n)
	for i := range snapshots {
		snapshots[i], err = svc.GetClosedLedger().Snapshot()
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := svc.Counts().ObjectCounts["xrpl::Ledger"]; got < n {
		t.Errorf("Ledger count = %d with %d distinct snapshots in use", got, n)
	}
	runtime.KeepAlive(snapshots)
}
