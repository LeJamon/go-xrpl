package tx

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestSyncSenderSponsorCountsPreservesPendingOwnerChanges(t *testing.T) {
	var accountID [20]byte
	accountID[0] = 3
	accountAddress, err := state.EncodeAccountID(accountID)
	if err != nil {
		t.Fatalf("EncodeAccountID: %v", err)
	}
	viewAccount := &state.AccountRoot{
		Account:                accountAddress,
		OwnerCount:             5,
		SponsoredOwnerCount:    2,
		SponsoringOwnerCount:   3,
		SponsoringAccountCount: 1,
	}
	data, err := state.SerializeAccountRoot(viewAccount)
	if err != nil {
		t.Fatalf("SerializeAccountRoot: %v", err)
	}
	view := newMockBaseView()
	view.data[keylet.Account(accountID).Key] = data
	ctx := &ApplyContext{
		View:      view,
		AccountID: accountID,
		Account: &state.AccountRoot{
			Account:                accountAddress,
			OwnerCount:             7,
			SponsoredOwnerCount:    4,
			SponsoringOwnerCount:   6,
			SponsoringAccountCount: 2,
		},
	}

	ctx.SyncSenderSponsorCounts(accountAddress)

	if ctx.Account.OwnerCount != 7 || ctx.Account.SponsoredOwnerCount != 4 ||
		ctx.Account.SponsoringAccountCount != 2 {
		t.Fatalf("pending counters were overwritten: %+v", ctx.Account)
	}
	if ctx.Account.SponsoringOwnerCount != 3 {
		t.Fatalf("SponsoringOwnerCount = %d, want 3", ctx.Account.SponsoringOwnerCount)
	}
}

func TestReserveSponsorPresentEmptyUsesZeroAccount(t *testing.T) {
	var accountID [20]byte
	accountID[0] = 4
	accountAddress := state.EncodeAccountIDSafe(accountID)
	zeroID := [20]byte{}
	zeroAccount := &state.AccountRoot{
		Account: state.EncodeAccountIDSafe(zeroID),
		Balance: 1_000_000,
	}
	zeroData, err := state.SerializeAccountRoot(zeroAccount)
	if err != nil {
		t.Fatalf("SerializeAccountRoot: %v", err)
	}
	view := newMockBaseView()
	if err := view.Insert(keylet.Account(zeroID), zeroData); err != nil {
		t.Fatalf("Insert zero account: %v", err)
	}
	flags := SpfSponsorReserve
	ctx := &ApplyContext{
		View:      view,
		AccountID: accountID,
		Account: &state.AccountRoot{
			Account: accountAddress,
		},
		Common: &Common{
			Account:       accountAddress,
			SponsorFlags:  &flags,
			PresentFields: map[string]bool{"Sponsor": true},
		},
		Config: EngineConfig{
			Rules: amendment.NewRules([][32]byte{amendment.FeatureSponsor}),
		},
	}

	address, result := IncreaseOwnerCount(ctx, accountID, ctx.Account, 1)
	if result != ter.TesSUCCESS {
		t.Fatalf("IncreaseOwnerCount result = %s, want tesSUCCESS", result)
	}
	if address != zeroAccount.Account {
		t.Fatalf("IncreaseOwnerCount sponsor = %q, want zero-account address", address)
	}
	updatedSponsor, err := ReadAccountRoot(view, zeroID)
	if err != nil || updatedSponsor == nil {
		t.Fatalf("read updated zero account: account=%v, err=%v", updatedSponsor, err)
	}
	if ctx.Account.SponsoredOwnerCount != 1 || updatedSponsor.SponsoringOwnerCount != 1 {
		t.Fatalf("sponsored counts = (%d, %d), want (1, 1)", ctx.Account.SponsoredOwnerCount, updatedSponsor.SponsoringOwnerCount)
	}
}

func TestSourcePaysFeeUsesPresentEmptyIdentity(t *testing.T) {
	var accountID [20]byte
	accountID[0] = 5
	accountAddress := state.EncodeAccountIDSafe(accountID)
	feeFlags := SpfSponsorFee

	common := &Common{
		Account:       accountAddress,
		PresentFields: map[string]bool{"Delegate": true},
	}
	if (&ApplyContext{Common: common}).SourcePaysFee() {
		t.Fatal("present-empty Delegate incorrectly treated as source fee payer")
	}

	common = &Common{
		Account:       accountAddress,
		SponsorFlags:  &feeFlags,
		PresentFields: map[string]bool{"Sponsor": true},
	}
	if (&ApplyContext{Common: common}).SourcePaysFee() {
		t.Fatal("present-empty Sponsor incorrectly treated as source fee payer")
	}
}
