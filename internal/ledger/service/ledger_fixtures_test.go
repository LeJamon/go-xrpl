package service

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
)

// addressFromBytes produces a deterministic test classic-address from a seed byte.
func addressFromBytes(t *testing.T, seed byte) (string, [20]byte) {
	t.Helper()
	var id [20]byte
	for i := range id {
		id[i] = seed + byte(i)
	}
	addr, err := addresscodec.EncodeAccountIDToClassicAddress(id[:])
	if err != nil {
		t.Fatalf("encode address: %v", err)
	}
	return addr, id
}

func insertAccountRoot(t *testing.T, svc *Service, addr string, balanceDrops uint64, transferRate uint32) [20]byte {
	t.Helper()
	_, idBytes, err := addresscodec.DecodeClassicAddressToAccountID(addr)
	if err != nil {
		t.Fatalf("decode address: %v", err)
	}
	var id [20]byte
	copy(id[:], idBytes)
	data, err := state.SerializeAccountRoot(&state.AccountRoot{
		Account:      addr,
		Balance:      balanceDrops,
		Sequence:     1,
		TransferRate: transferRate,
	})
	if err != nil {
		t.Fatalf("serialize account root: %v", err)
	}
	if err := svc.openLedger.Insert(keylet.Account(id), data); err != nil {
		t.Fatalf("insert account root: %v", err)
	}
	return id
}

// insertTrustLine creates a RippleState entry between owner and issuer for the
// given currency, with `ownerBalance` available to the owner. The sign convention
// follows rippled: Balance is positive when the LOW account holds the IOU.
func insertTrustLine(t *testing.T, svc *Service, ownerAddr, issuerAddr, currency, ownerBalance string) {
	t.Helper()
	_, ownerBytes, err := addresscodec.DecodeClassicAddressToAccountID(ownerAddr)
	if err != nil {
		t.Fatalf("decode owner: %v", err)
	}
	_, issuerBytes, err := addresscodec.DecodeClassicAddressToAccountID(issuerAddr)
	if err != nil {
		t.Fatalf("decode issuer: %v", err)
	}
	var ownerID, issuerID [20]byte
	copy(ownerID[:], ownerBytes)
	copy(issuerID[:], issuerBytes)

	ownerIsLow := state.CompareAccountIDs(ownerID, issuerID) < 0
	lowAddr, highAddr, balanceValue := ownerAddr, issuerAddr, ownerBalance
	if !ownerIsLow {
		lowAddr, highAddr, balanceValue = issuerAddr, ownerAddr, "-"+ownerBalance
	}
	balanceAmt, _ := state.NewIssuedAmountFromDecimalString(balanceValue, currency, state.AccountOneAddress)
	lowLimitAmt, _ := state.NewIssuedAmountFromDecimalString("0", currency, lowAddr)
	highLimitAmt, _ := state.NewIssuedAmountFromDecimalString("1000000000", currency, highAddr)
	data, err := state.SerializeRippleState(&state.RippleState{
		Balance:   balanceAmt,
		LowLimit:  lowLimitAmt,
		HighLimit: highLimitAmt,
	})
	if err != nil {
		t.Fatalf("serialize ripple state: %v", err)
	}
	if err := svc.openLedger.Insert(keylet.Line(ownerID, issuerID, currency), data); err != nil {
		t.Fatalf("insert trust line: %v", err)
	}
}

// accountInfo and ledgerEntry run a query against the ledger ResolveLedger
// selects, as the RPC adapter does.
func accountInfo(ctx context.Context, svc *Service, account, ledgerIndex string) (*query.AccountInfoResult, error) {
	l, validated, err := svc.ResolveLedger(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}
	return query.AccountInfo(ctx, l, validated, account)
}

func ledgerEntry(ctx context.Context, svc *Service, key [32]byte, ledgerIndex string) (*query.LedgerEntryResult, error) {
	l, validated, err := svc.ResolveLedger(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}
	return query.LedgerEntry(ctx, l, validated, key)
}

func newOfferTestService(t *testing.T) *Service {
	t.Helper()
	svc, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	if err := svc.Start(); err != nil {
		t.Fatalf("start service: %v", err)
	}
	t.Cleanup(svc.Stop)
	// Fixtures inject SLEs into the published candidate.
	svc.openLedger = svc.openLedgerView.Current()
	return svc
}
