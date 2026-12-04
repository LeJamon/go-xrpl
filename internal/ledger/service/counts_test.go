package service

import (
	"runtime"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger"
)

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
