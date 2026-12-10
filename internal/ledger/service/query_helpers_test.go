package service

import (
	"context"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
)

func TestGetLedgerEntryType(t *testing.T) {
	codes := map[uint16]string{
		55: "NFTokenOffer", 67: "Check", 73: "DID", 78: "NegativeUNL",
		80: "NFTokenPage", 83: "SignerList", 84: "Ticket", 97: "AccountRoot",
		100: "DirectoryNode", 102: "Amendments", 104: "LedgerHashes", 105: "Bridge",
		111: "Offer", 112: "DepositPreauth", 113: "XChainOwnedClaimID", 114: "RippleState",
		115: "FeeSettings", 117: "Escrow", 120: "PayChannel", 121: "AMM",
		126: "MPTokenIssuance", 127: "MPToken", 128: "Oracle", 129: "Credential",
		130: "PermissionedDomain", 131: "Delegate", 132: "Vault",
	}
	for code, want := range codes {
		data := []byte{0x11, byte(code >> 8), byte(code & 0xff)}
		if got := state.EntryType(data); got != want {
			t.Errorf("state.EntryType(code=%d) = %q, want %q", code, got, want)
		}
	}

	// No 0x11 header → empty type.
	if got := state.EntryType([]byte{0x11}); got != "" {
		t.Errorf("short data must yield empty type, got %q", got)
	}
	if got := state.EntryType([]byte{0x22, 0x00, 0x61}); got != "" {
		t.Errorf("wrong field header must yield empty type, got %q", got)
	}
	// Present-but-unknown code is named "Unknown(...)" by the shared mapping.
	if got := state.EntryType([]byte{0x11, 0x00, 0x01}); got == "" || got[:7] != "Unknown" {
		t.Errorf("unknown type code must yield an Unknown(...) name, got %q", got)
	}
}

func TestFormatRange(t *testing.T) {
	if r := formatRange(3, 9); r != "3-9" {
		t.Errorf("formatRange = %q, want 3-9", r)
	}
}

func TestGetLedgerRange(t *testing.T) {
	svc := newOfferTestService(t)
	res, err := svc.GetLedgerRange(context.Background(), 1, 3)
	if err != nil {
		t.Fatalf("GetLedgerRange: %v", err)
	}
	if res.LedgerFirst != 1 || res.LedgerLast != 3 {
		t.Errorf("range = %d..%d, want 1..3", res.LedgerFirst, res.LedgerLast)
	}
	if res.Hashes == nil {
		t.Errorf("Hashes map must be initialized")
	}
}

func TestGetAutofillSequence(t *testing.T) {
	svc := newOfferTestService(t)
	addr, _ := addressFromBytes(t, 0x10)
	insertAccountRoot(t, svc, addr, 1_000_000_000, 0) // Sequence = 1

	t.Run("existing account", func(t *testing.T) {
		seq, err := svc.GetAutofillSequence(addr, false)
		if err != nil {
			t.Fatalf("GetAutofillSequence: %v", err)
		}
		if seq != 1 {
			t.Errorf("sequence = %d, want 1", seq)
		}
	})

	t.Run("malformed address", func(t *testing.T) {
		_, err := svc.GetAutofillSequence("bad", false)
		if !errors.Is(err, svcerr.ErrAccountMalformed) {
			t.Fatalf("want ErrAccountMalformed, got %v", err)
		}
	})

	t.Run("missing account without ticket", func(t *testing.T) {
		stranger, _ := addressFromBytes(t, 0x99)
		_, err := svc.GetAutofillSequence(stranger, false)
		if !errors.Is(err, svcerr.ErrAccountNotFound) {
			t.Fatalf("want ErrAccountNotFound, got %v", err)
		}
	})

	t.Run("missing account with ticket → zero", func(t *testing.T) {
		stranger, _ := addressFromBytes(t, 0x99)
		seq, err := svc.GetAutofillSequence(stranger, true)
		if err != nil {
			t.Fatalf("ticket path must not error: %v", err)
		}
		if seq != 0 {
			t.Errorf("ticket sequence must be 0, got %d", seq)
		}
	})
}

func TestGetTransaction_NotFound(t *testing.T) {
	svc := newOfferTestService(t)
	var hash [32]byte
	hash[0] = 0xAA
	_, err := svc.GetTransaction(hash)
	if err == nil {
		t.Fatalf("unknown transaction must error")
	}
}

func TestGetCurrentFees_Defaults(t *testing.T) {
	svc := newOfferTestService(t)
	baseFee, reserveBase, reserveInc := svc.GetCurrentFees()
	if baseFee == 0 || reserveBase == 0 || reserveInc == 0 {
		t.Errorf("fees must be non-zero, got base=%d reserveBase=%d reserveInc=%d",
			baseFee, reserveBase, reserveInc)
	}
}
