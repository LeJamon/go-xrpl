package service

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestResolveLedgerSelectors(t *testing.T) {
	svc, open, closed, validated := ledgerSelectorService(t)

	tests := []struct {
		name          string
		selection     string
		want          *ledger.Ledger
		wantSnapshot  bool
		wantValidated bool
	}{
		{name: "empty defaults open", selection: "", want: open, wantSnapshot: true},
		{name: "current", selection: "current", want: open, wantSnapshot: true},
		{name: "closed", selection: "closed", want: closed},
		{name: "validated", selection: "validated", want: validated, wantValidated: true},
		{name: "numeric history", selection: strconv.FormatUint(uint64(closed.Sequence()), 10), want: closed},
		{name: "numeric open after history miss", selection: strconv.FormatUint(uint64(open.Sequence()), 10), want: open, wantSnapshot: true},
		{name: "leading plus numeric open", selection: "+" + strconv.FormatUint(uint64(open.Sequence()), 10), want: open, wantSnapshot: true},
		{name: "hash", selection: protocol.Hash256Hex(closed.Hash()), want: closed},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, gotValidated, err := svc.ResolveLedger(t.Context(), test.selection)
			if err != nil {
				t.Fatalf("ResolveLedger(%q) returned error: %v", test.selection, err)
			}
			if test.wantSnapshot {
				if got == test.want {
					t.Fatalf("ResolveLedger(%q) returned the mutable open ledger", test.selection)
				}
				if got.Sequence() != test.want.Sequence() ||
					got.Hash() != test.want.Hash() ||
					got.IsOpen() != test.want.IsOpen() ||
					got.IsClosed() != test.want.IsClosed() ||
					got.IsValidated() != test.want.IsValidated() {
					t.Fatalf("ResolveLedger(%q) snapshot does not match the selected open ledger", test.selection)
				}
			} else if got != test.want {
				t.Fatalf("ResolveLedger(%q) returned ledger %v, want %d", test.selection, got, test.want.Sequence())
			}
			if gotValidated != test.wantValidated {
				t.Errorf("ResolveLedger(%q) validated = %t, want %t", test.selection, gotValidated, test.wantValidated)
			}
			if gotValidated != got.IsValidated() {
				t.Errorf("ResolveLedger(%q) validated = %t, ledger reports %t", test.selection, gotValidated, got.IsValidated())
			}
		})
	}
}

func TestResolveLedgerInvalidSelectors(t *testing.T) {
	svc, _, _, _ := ledgerSelectorService(t)
	tests := []struct {
		name      string
		selection string
		want      error
	}{
		{name: "malformed hash", selection: strings.Repeat("z", 64), want: svcerr.ErrInvalidLedgerHash},
		{name: "malformed index", selection: "bogus", want: svcerr.ErrInvalidLedgerIndex},
		{name: "sign without index", selection: "+", want: svcerr.ErrInvalidLedgerIndex},
		{name: "short hash-shaped index", selection: strings.Repeat("a", 63), want: svcerr.ErrInvalidLedgerIndex},
		{name: "uint32 overflow", selection: "4294967296", want: svcerr.ErrInvalidLedgerIndex},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, validated, err := svc.ResolveLedger(t.Context(), test.selection)
			if !errors.Is(err, test.want) {
				t.Fatalf("ResolveLedger(%q) error = %v, want %v", test.selection, err, test.want)
			}
			if got != nil || validated {
				t.Fatalf("ResolveLedger(%q) = (%v, %t), want zero result", test.selection, got, validated)
			}
		})
	}
}

func TestResolveLedgerCanceledContext(t *testing.T) {
	svc, _, _, _ := ledgerSelectorService(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := svc.ResolveLedger(ctx, "current"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveLedger error = %v, want context.Canceled", err)
	}
}

func TestResolveLedgerMissingTargets(t *testing.T) {
	svc := &Service{
		historyComponent: historyComponent{
			ledgerHistory: make(map[uint32]*ledger.Ledger),
			ledgerByHash:  make(map[[32]byte]uint32),
		},
	}
	missingHash := [32]byte{0xff}
	tests := []struct {
		name      string
		selection string
		want      error
	}{
		{name: "empty", selection: "", want: svcerr.ErrNoOpenLedger},
		{name: "current", selection: "current", want: svcerr.ErrNoOpenLedger},
		{name: "closed", selection: "closed", want: svcerr.ErrNoOpenLedger},
		{name: "validated", selection: "validated", want: svcerr.ErrNoOpenLedger},
		{name: "sequence", selection: "99", want: svcerr.ErrLedgerNotFound},
		{name: "hash", selection: protocol.Hash256Hex(missingHash), want: svcerr.ErrLedgerNotFound},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, validated, err := svc.ResolveLedger(t.Context(), test.selection)
			if !errors.Is(err, test.want) {
				t.Fatalf("ResolveLedger(%q) error = %v, want %v", test.selection, err, test.want)
			}
			if got != nil || validated {
				t.Fatalf("ResolveLedger(%q) = (%v, %t), want zero result", test.selection, got, validated)
			}
		})
	}
}

func TestResolveLedgerUsesLedgerValidatedState(t *testing.T) {
	svc, _, closed, validated := ledgerSelectorService(t)
	svc.mu.Lock()
	svc.openLedger = validated
	svc.validatedLedger = closed
	svc.mu.Unlock()

	tests := []struct {
		selection string
		want      bool
	}{
		{selection: "current", want: true},
		{selection: "closed", want: false},
		{selection: "validated", want: false},
	}
	for _, test := range tests {
		t.Run(test.selection, func(t *testing.T) {
			l, got, err := svc.ResolveLedger(t.Context(), test.selection)
			if err != nil {
				t.Fatalf("ResolveLedger(%q) returned error: %v", test.selection, err)
			}
			if got != test.want || got != l.IsValidated() {
				t.Fatalf("ResolveLedger(%q) validated = %t, ledger reports %t, want %t", test.selection, got, l.IsValidated(), test.want)
			}
		})
	}
}

func TestClosedSelectorRecognizesValidatedAncestor(t *testing.T) {
	svc := newConsensusParentGuardService(t)
	closed := closeLedgersForTest(t, svc, 10*time.Second, nil)[0]
	tip, err := ledger.NewOpen(closed, closed.CloseTime().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := tip.Close(tip.CloseTime(), 0); err != nil {
		t.Fatal(err)
	}
	promoteStoredForTest(t, svc, tip)

	got, validated, err := svc.ResolveLedger(t.Context(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	if !validated || !got.IsValidated() || got.Hash() != closed.Hash() {
		t.Fatal("closed selector did not return the validated ancestor")
	}
	if svc.GetClosedLedger() != closed || closed.IsValidated() {
		t.Fatal("read changed the local consensus candidate")
	}
}

func ledgerSelectorService(t *testing.T) (*Service, *ledger.Ledger, *ledger.Ledger, *ledger.Ledger) {
	t.Helper()
	svc := newOfferTestService(t)
	// Selector unit cases install their own ledger frontiers without submission.
	svc.openLedgerView = nil
	validated := svc.GetValidatedLedger()
	if validated == nil {
		t.Fatal("service has no validated ledger")
	}

	closed, err := ledger.NewOpen(validated, time.Unix(1_700_000_010, 0).UTC())
	if err != nil {
		t.Fatalf("create closed ledger: %v", err)
	}
	if err := closed.Close(time.Unix(1_700_000_010, 0).UTC(), 0); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	open, err := ledger.NewOpen(closed, time.Unix(1_700_000_020, 0).UTC())
	if err != nil {
		t.Fatalf("create open ledger: %v", err)
	}

	svc.mu.Lock()
	svc.validatedLedger = validated
	svc.closedLedger = closed
	svc.openLedger = open
	svc.putHistoryLocked(closed)
	svc.mu.Unlock()
	return svc, open, closed, validated
}
