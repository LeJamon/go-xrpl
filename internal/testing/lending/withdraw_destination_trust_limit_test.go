package lending_test

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
)

type destinationTrustState int

const (
	destinationZeroLimit destinationTrustState = iota
	destinationReachedLimit
	destinationNearLimit
	destinationNoTrustLine
)

func (s destinationTrustState) String() string {
	return [...]string{"ZeroLimit", "ReachedLimit", "NearLimit", "NoTrustLine"}[s]
}

// destinationOrderedAgainst returns a deterministic account that sorts on the
// requested side of issuer, so both trust-line balance orientations are covered.
func destinationOrderedAgainst(t *testing.T, issuer *jtx.Account, wantLow bool) *jtx.Account {
	t.Helper()
	for i := range 64 {
		acc := jtx.NewAccount(fmt.Sprintf("destination-%d", i))
		if keylet.IsLowAccount(acc.AccountID(), issuer.AccountID()) == wantLow {
			return acc
		}
	}
	t.Fatalf("no destination account found with low=%t against issuer", wantLow)
	return nil
}

func setDestinationTrustState(t *testing.T, f *loanSetAssetFixture, dest *jtx.Account, s destinationTrustState) {
	t.Helper()
	limit := tx.NewIssuedAmountFromFloat64(1_000, "USD", f.issuer.Address)
	switch s {
	case destinationZeroLimit:
		trust := trustset.NewTrustSet(dest.Address, tx.NewIssuedAmountFromFloat64(0, "USD", f.issuer.Address))
		// A QualityIn keeps the zero-limit line from being auto-deleted.
		qualityIn := uint32(10_000_000)
		trust.QualityIn = &qualityIn
		jtx.RequireTxSuccess(t, f.env.Submit(trust))
	case destinationReachedLimit:
		f.env.Trust(dest, limit)
		f.env.PayIOU(f.issuer, dest, f.issuer, "USD", 1_000)
	case destinationNearLimit:
		f.env.Trust(dest, limit)
		f.env.PayIOU(f.issuer, dest, f.issuer, "USD", 950)
	case destinationNoTrustLine:
	}
	f.env.Close()
}

func TestWithdrawToDestinationEnforcesTrustLimit(t *testing.T) {
	states := []destinationTrustState{
		destinationZeroLimit,
		destinationReachedLimit,
		destinationNearLimit,
		destinationNoTrustLine,
	}
	for _, s := range states {
		for _, destIsLow := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/destination_low=%t", s, destIsLow), func(t *testing.T) {
				f := newLoanSetAssetFixture(t, "IOU")
				dest := destinationOrderedAgainst(t, f.issuer, destIsLow)
				f.env.FundAmount(dest, 1_000_000_000)
				setDestinationTrustState(t, f, dest, s)

				f.fundHolding(f.owner, 2_000)
				jtx.RequireTxSuccess(t, f.env.Submit(vault.NewVaultDeposit(f.owner.Address, f.vaultID, f.amount(1_000))))
				jtx.RequireTxSuccess(t, f.env.Submit(lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, f.amount(1_000))))
				f.env.Close()

				before := f.env.IOUBalance(dest, f.issuer, "USD").Value()

				withdraw := vault.NewVaultWithdraw(f.owner.Address, f.vaultID, f.amount(100))
				withdraw.Destination = dest.Address
				jtx.RequireTxClaimed(t, f.env.Submit(withdraw), jtx.TecNO_LINE)

				cover := lending.NewLoanBrokerCoverWithdraw(f.owner.Address, f.brokerID, f.amount(100))
				cover.Destination = dest.Address
				jtx.RequireTxClaimed(t, f.env.Submit(cover), jtx.TecNO_LINE)

				if got := f.env.IOUBalance(dest, f.issuer, "USD").Value(); got != before {
					t.Fatalf("destination balance = %s, want unchanged %s", got, before)
				}

				if s != destinationNearLimit {
					return
				}
				withdraw = vault.NewVaultWithdraw(f.owner.Address, f.vaultID, f.amount(25))
				withdraw.Destination = dest.Address
				jtx.RequireTxSuccess(t, f.env.Submit(withdraw))
				cover = lending.NewLoanBrokerCoverWithdraw(f.owner.Address, f.brokerID, f.amount(25))
				cover.Destination = dest.Address
				jtx.RequireTxSuccess(t, f.env.Submit(cover))
				if got := f.env.IOUBalance(dest, f.issuer, "USD").Value(); got != "1000" {
					t.Fatalf("destination balance = %s, want limit 1000", got)
				}
			})
		}
	}
}

func newGainedClosedVault(t *testing.T, cleanup bool, kind string) (*jtx.TestEnv, *jtx.Account, string, keylet.Keylet) {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.EnableFeature("SingleAssetVault")
	env.EnableFeature("MPTokensV1")
	env.EnableFeature("LendingProtocol")
	env.EnableFeature("LendingProtocolV1_1")
	if cleanup {
		env.EnableFeature("fixCleanup3_1_3")
	} else {
		env.DisableFeature("fixCleanup3_1_3")
	}
	env.Close()

	issuer := jtx.NewAccount("gain-issuer")
	owner := jtx.NewAccount("gain-owner")
	borrower := jtx.NewAccount("gain-borrower")
	lender := jtx.NewAccount("gain-lender")
	for _, account := range []*jtx.Account{issuer, owner, borrower, lender} {
		env.FundAmount(account, 100_000_000_000)
	}
	asset := tx.Asset{Currency: "XRP"}
	amount := func(value int64) tx.Amount { return tx.NewXRPAmount(value) }
	if kind == "MPT" {
		token := mpttest.NewMPTTester(t, env, issuer, mpttest.MPTInit{Holders: []*jtx.Account{owner, borrower, lender}})
		token.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanTransfer})
		for _, holder := range []*jtx.Account{owner, borrower, lender} {
			token.Authorize(mpttest.AuthorizeOpts{Account: holder})
			token.Pay(issuer, holder, 10_000_000)
		}
		asset = tx.Asset{MPTIssuanceID: token.IssuanceID()}
		amount = token.MPTAmount
	}
	env.Close()

	vaultSeq := env.Seq(owner)
	vaultKind := vault.VaultKindClosedEnded
	subscription := env.NowRipple() + 25
	redemption := subscription + 180
	create := vault.NewVaultCreate(owner.Address, asset)
	create.Common.Fee = reserveIncrement
	create.VaultKind = &vaultKind
	create.SubscriptionDate = &subscription
	create.RedemptionDate = &redemption
	jtx.RequireTxSuccess(t, env.Submit(create))
	vid := vaultID(owner, vaultSeq)
	jtx.RequireTxSuccess(t, env.Submit(vault.NewVaultDeposit(lender.Address, vid, amount(1_000_000))))
	brokerSeq := env.Seq(owner)
	set := lending.NewLoanBrokerSet(owner.Address, vid)
	set.Common.Fee = reserveIncrement
	jtx.RequireTxSuccess(t, env.Submit(set))
	bid := brokerID(owner, brokerSeq)
	brokerKey := keylet.LoanBroker(owner.AccountID(), brokerSeq)
	env.CloseToParentCloseTime(subscription + 1)

	loanSet := lending.NewLoanSet(borrower.Address, bid, "500000")
	interest := uint32(100_000)
	interval := uint32(60)
	payments := uint32(1)
	loanSet.InterestRate = &interest
	loanSet.PaymentInterval = &interval
	loanSet.GracePeriod = &interval
	loanSet.PaymentTotal = &payments
	loanSet.GetCommon().Fee = "30"
	jtx.RequireTxSuccess(t, submitCounterSignedLoanSet(t, env, borrower, owner, loanSet))
	env.Close()

	loanKey := keylet.Loan(brokerKey.Key, 1)
	loanID := strings.ToUpper(hex.EncodeToString(loanKey.Key[:]))
	outstanding := lossNumber(t, decodeLendingEntry(t, env, loanKey), "TotalValueOutstanding").ToInt64WithMode(state.RoundUpward)
	pay := lending.NewLoanPay(borrower.Address, loanID, amount(outstanding+10))
	pay.GetCommon().Fee = "100"
	jtx.RequireTxSuccess(t, env.Submit(pay))
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanDelete(borrower.Address, loanID)))
	env.CloseToParentCloseTime(redemption + 1)

	vaultKey := keylet.Vault(owner.AccountID(), vaultSeq)
	assertLendingField(t, "Vault", decodeLendingEntry(t, env, vaultKey), "AssetsTotal", "1000001")
	return env, lender, vid, vaultKey
}

func TestVaultWithdrawSharesOverflowIsPathDry(t *testing.T) {
	const maxInt64 = int64(9_223_372_036_854_775_807)
	cases := []struct {
		kind        string
		name        string
		shares      int64
		self        bool
		want        string
		wantCleanup string
	}{
		{"XRP", "MaxInt64/MissingDestination", maxInt64, false, "tecNO_DST", "tecPATH_DRY"},
		{"XRP", "MaxInt64/Self", maxInt64, true, "tecPATH_DRY", "tecPATH_DRY"},
		{"MPT", "MaxInt64/MissingDestination", maxInt64, false, "tecNO_DST", "tecPATH_DRY"},
		{"MPT", "MaxInt64/Self", maxInt64, true, "tecPATH_DRY", "tecPATH_DRY"},
		{"MPT", "AboveXRPMaximum/MissingDestination", 200_000_000_000_000_000, false, "tecNO_DST", "tecNO_DST"},
	}
	for _, cleanup := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("cleanup=%t/%s/%s", cleanup, tc.kind, tc.name), func(t *testing.T) {
				env, lender, vid, vaultKey := newGainedClosedVault(t, cleanup, tc.kind)
				info, err := vault.ReadVaultInfo(env.Ledger(), vaultKey)
				if err != nil || info == nil {
					t.Fatalf("read vault: info=%v err=%v", info, err)
				}
				before := loanSetLedgerState(t, env)
				beforeBalance := env.Balance(lender)
				beforeSequence := env.Seq(lender)
				beforeOwnerCount := env.OwnerCount(lender)

				withdraw := vault.NewVaultWithdraw(
					lender.Address,
					vid,
					state.NewMPTAmountWithIssuanceID(tc.shares, "", hex.EncodeToString(info.ShareMPTID[:])),
				)
				if !tc.self {
					withdraw.Destination = jtx.NewAccount("gain-missing").Address
				}
				result := env.Submit(withdraw)

				want := tc.want
				if cleanup {
					want = tc.wantCleanup
				}
				if result.Code != want {
					t.Fatalf("VaultWithdraw = %s, want %s: %s", result.Code, want, result.Message)
				}
				wantBalance, wantSequence := beforeBalance, beforeSequence
				if want == "tefEXCEPTION" {
					if result.Applied {
						t.Fatal("tefEXCEPTION was applied")
					}
				} else {
					if !result.Applied || result.Metadata == nil {
						t.Fatalf("applied=%t metadata=%v, want applied with metadata", result.Applied, result.Metadata)
					}
					if got := result.Metadata.TransactionResult.String(); got != want {
						t.Fatalf("metadata TransactionResult = %s, want %s", got, want)
					}
					if result.Fee != env.BaseFee() {
						t.Fatalf("fee = %d, want %d", result.Fee, env.BaseFee())
					}
					wantBalance -= env.BaseFee()
					wantSequence++
				}
				if got := env.Balance(lender); got != wantBalance {
					t.Fatalf("lender balance = %d, want %d", got, wantBalance)
				}
				if got := env.Seq(lender); got != wantSequence {
					t.Fatalf("lender sequence = %d, want %d", got, wantSequence)
				}
				if got := env.OwnerCount(lender); got != beforeOwnerCount {
					t.Fatalf("lender OwnerCount = %d, want %d", got, beforeOwnerCount)
				}
				after := loanSetLedgerState(t, env)
				delete(before, keylet.Account(lender.AccountID()).Key)
				delete(after, keylet.Account(lender.AccountID()).Key)
				assertLoanSetLedgerUnchanged(t, before, after, result.Code)
			})
		}
	}
}
