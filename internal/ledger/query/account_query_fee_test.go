package query

import (
	"context"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
)

func newNoRippleFeeLedger(t *testing.T, seq uint32, account string, accountID [20]byte, baseFee drops.XRPAmount) *ledger.Ledger {
	t.Helper()
	genesisLedger := newGenesisLedger(t)
	stateMap, err := genesisLedger.StateMapSnapshot()
	if err != nil {
		t.Fatalf("StateMapSnapshot: %v", err)
	}
	txMap, err := genesisLedger.TxMapSnapshot()
	if err != nil {
		t.Fatalf("TxMapSnapshot: %v", err)
	}

	var h header.LedgerHeader
	h.LedgerIndex = seq
	hist, err := ledger.NewOpenWithHeader(h, stateMap, txMap, drops.Fees{
		Base:      baseFee,
		Reserve:   drops.DefaultReserveBase,
		Increment: drops.DefaultReserveIncrement,
	})
	if err != nil {
		t.Fatalf("NewOpenWithHeader: %v", err)
	}

	data, err := state.SerializeAccountRoot(&state.AccountRoot{
		Account:  account,
		Balance:  1_000_000_000,
		Sequence: 1,
	})
	if err != nil {
		t.Fatalf("serialize account root: %v", err)
	}
	if err := hist.Insert(keylet.Account(accountID), data); err != nil {
		t.Fatalf("insert account root into history: %v", err)
	}
	feeData, err := state.SerializeFeeSettings(&state.FeeSettings{
		BaseFeeDrops:          baseFee,
		ReserveBaseDrops:      drops.DefaultReserveBase,
		ReserveIncrementDrops: drops.DefaultReserveIncrement,
		XRPFeesMode:           true,
	})
	if err != nil {
		t.Fatalf("serialize fee settings: %v", err)
	}
	if err := hist.Update(keylet.Fees(), feeData); err != nil {
		t.Fatalf("update fee settings in history: %v", err)
	}

	return hist
}

func TestGetNoRippleCheck_SuggestedFeesFollowLoad(t *testing.T) {
	l := newTestLedger(t)
	gwAddr, _ := addressFromBytes(t, 0x10)
	peerAddr, _ := addressFromBytes(t, 0x40)
	insertAccountRoot(t, l, gwAddr, 1_000_000_000, 0)
	insertLineRaw(t, l, gwAddr, peerAddr, "USD", "0", "100", "100", state.LsfLowNoRipple)
	ft := feetrack.New()

	for _, tc := range []struct {
		name      string
		remoteFee uint32
		wantFee   string
	}{
		{name: "normal load", remoteFee: 256, wantFee: "10"},
		{name: "loaded", remoteFee: 512, wantFee: "20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft.SetRemoteFee(tc.remoteFee)
			result, err := NoRippleCheck(context.Background(), l, false, ft, gwAddr, "gateway", 0, "", true)
			if err != nil {
				t.Fatalf("GetNoRippleCheck: %v", err)
			}
			if len(result.Transactions) != 2 {
				t.Fatalf("transactions = %d, want 2: %+v", len(result.Transactions), result.Transactions)
			}
			for _, suggested := range result.Transactions {
				if suggested.Fee != tc.wantFee {
					t.Errorf("%s fee = %s, want %s", suggested.TransactionType, suggested.Fee, tc.wantFee)
				}
			}
		})
	}
}

func TestNoRippleCheckProblemsWithoutSuggestionsSkipFeeSettings(t *testing.T) {
	l := newTestLedger(t)
	account, _ := addressFromBytes(t, 0x10)
	peer, _ := addressFromBytes(t, 0x40)
	insertAccountRoot(t, l, account, 1_000_000_000, 0)
	insertLineRaw(t, l, account, peer, "USD", "0", "100", "100", 0)
	if err := l.Update(keylet.Fees(), make([]byte, 12)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.FeesContext(t.Context()); err == nil {
		t.Fatal("expected unreadable FeeSettings")
	}
	result, err := NoRippleCheck(t.Context(), l, false, feetrack.New(), account, "user", 0, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Problems) != 1 || len(result.Transactions) != 0 {
		t.Fatalf("got %d problems and %d transactions", len(result.Problems), len(result.Transactions))
	}
}

func TestGetNoRippleCheck_UsesSelectedLedgerFee(t *testing.T) {
	account, accountID := addressFromBytes(t, 0x10)
	l := newNoRippleFeeLedger(t, 2, account, accountID, 42)

	result, err := NoRippleCheck(context.Background(), l, false, feetrack.New(), account, "gateway", 0, "", true)
	if err != nil {
		t.Fatalf("GetNoRippleCheck: %v", err)
	}
	if len(result.Transactions) != 1 {
		t.Fatalf("transactions = %d, want 1: %+v", len(result.Transactions), result.Transactions)
	}
	if got := result.Transactions[0].Fee; got != "42" {
		t.Errorf("historical fee = %s, want 42", got)
	}
}

func TestGetNoRippleCheck_ClipsSuggestedFeeToJSONInteger(t *testing.T) {
	account, accountID := addressFromBytes(t, 0x20)
	l := newNoRippleFeeLedger(t, 3, account, accountID, drops.XRPAmount(1<<31))

	result, err := NoRippleCheck(context.Background(), l, false, feetrack.New(), account, "gateway", 0, "", true)
	if err != nil {
		t.Fatalf("GetNoRippleCheck: %v", err)
	}
	if len(result.Transactions) != 1 {
		t.Fatalf("transactions = %d, want 1: %+v", len(result.Transactions), result.Transactions)
	}
	if got := result.Transactions[0].Fee; got != "2147483647" {
		t.Errorf("clipped fee = %s, want 2147483647", got)
	}
}

func TestGetNoRippleCheck_FeeOverflowPropagatesOnlyWhenNeeded(t *testing.T) {
	account, accountID := addressFromBytes(t, 0x30)
	l := newNoRippleFeeLedger(t, 4, account, accountID, drops.MaxDrops)
	ft := feetrack.New()
	ft.SetRemoteFee(256_000_000)

	if _, err := NoRippleCheck(context.Background(), l, false, ft, account, "gateway", 0, "", false); err != nil {
		t.Fatalf("transactions=false should not load AccountSet fee: %v", err)
	}
	_, err := NoRippleCheck(context.Background(), l, false, ft, account, "gateway", 0, "", true)
	if !errors.Is(err, feetrack.ErrOverflow) {
		t.Fatalf("transactions=true error = %v, want feetrack.ErrOverflow", err)
	}
}
