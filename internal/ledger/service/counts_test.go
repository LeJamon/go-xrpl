package service

import "testing"

func TestCountsSnapshotsOwnedLedgers(t *testing.T) {
	svc, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := svc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Stop()

	counts := svc.Counts()
	if got := counts.ObjectCounts["Ledger"]; got < 3 {
		t.Fatalf("Ledger object count = %d, want at least genesis, closed, and open ledgers", got)
	}
	if _, ok := counts.ObjectCounts["STObject"]; ok {
		t.Fatal("Counts unexpectedly reported an unsupported STObject count")
	}
}
