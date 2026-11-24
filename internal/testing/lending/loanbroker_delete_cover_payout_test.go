package lending_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	accounttest "github.com/LeJamon/go-xrpl/internal/testing/accountset"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	accounttx "github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
)

type byCleanup struct {
	both, only34, only35, neither string
}

var cleanupCombos = []struct {
	name         string
	fix34, fix35 bool
}{
	{"cleanup3_5_0 and cleanup3_4_0", true, true},
	{"cleanup3_4_0 only", true, false},
	{"cleanup3_5_0 only", false, true},
	{"neither cleanup", false, false},
}

func (e byCleanup) result(fix34, fix35 bool) string {
	switch {
	case fix34 && fix35:
		return e.both
	case fix34:
		return e.only34
	case fix35:
		return e.only35
	default:
		return e.neither
	}
}

func newCoverPayoutEnv(t *testing.T, fix34, fix35 bool) *jtx.TestEnv {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.EnableFeature("SingleAssetVault")
	env.EnableFeature("MPTokensV1")
	env.EnableFeature("LendingProtocol")
	env.DisableFeature("LendingProtocolV1_1")
	for name, on := range map[string]bool{"fixCleanup3_4_0": fix34, "fixCleanup3_5_0": fix35} {
		if on {
			env.EnableFeature(name)
		} else {
			env.DisableFeature(name)
		}
	}
	env.Close()
	return env
}

type coverPayout struct {
	env       *jtx.TestEnv
	issuer    *jtx.Account
	owner     *jtx.Account
	asset     tx.Asset
	amount    func(float64) tx.Amount
	holding   keylet.Keylet
	brokerSeq uint32
	token     *mpttest.MPTTester
}

func (c *coverPayout) brokerID() string { return brokerID(c.owner, c.brokerSeq) }

func (c *coverPayout) brokerKey() keylet.Keylet {
	return keylet.LoanBroker(c.owner.AccountID(), c.brokerSeq)
}

func (c *coverPayout) createBroker(t *testing.T) {
	t.Helper()
	vaultSeq := c.env.Seq(c.owner)
	create := vault.NewVaultCreate(c.owner.Address, c.asset)
	create.Common.Fee = reserveIncrement
	jtx.RequireTxSuccess(t, c.env.Submit(create))
	jtx.RequireTxSuccess(t, c.env.Submit(vault.NewVaultDeposit(c.owner.Address, vaultID(c.owner, vaultSeq), c.amount(10_000))))
	c.brokerSeq = c.env.Seq(c.owner)
	jtx.RequireTxSuccess(t, c.env.Submit(lending.NewLoanBrokerSet(c.owner.Address, vaultID(c.owner, vaultSeq))))
}

func (c *coverPayout) depositCover(t *testing.T) {
	t.Helper()
	jtx.RequireTxSuccess(t, c.env.Submit(lending.NewLoanBrokerCoverDeposit(c.owner.Address, c.brokerID(), c.amount(5_000))))
}

func (c *coverPayout) withdrawAllCover(t *testing.T) {
	t.Helper()
	jtx.RequireTxSuccess(t, c.env.Submit(lending.NewLoanBrokerCoverWithdraw(c.owner.Address, c.brokerID(), c.amount(5_000))))
	jtx.RequireTxSuccess(t, c.env.Submit(payment.NewPayment(c.owner.Address, c.issuer.Address, c.amount(5_000))))
}

func (c *coverPayout) balance(t *testing.T) float64 {
	t.Helper()
	if c.token == nil {
		return c.env.BalanceIOU(c.owner, "USD", c.issuer)
	}
	data, err := c.env.LedgerEntry(c.holding)
	if err != nil || len(data) == 0 {
		return 0
	}
	token, err := state.ParseMPToken(data)
	if err != nil {
		t.Fatalf("parse MPToken: %v", err)
	}
	return float64(token.MPTAmount)
}

func (c *coverPayout) leaveBelowReserve(t *testing.T, short uint64) {
	t.Helper()
	reserve := c.env.ReserveBase() + uint64(c.env.OwnerCount(c.owner))*c.env.ReserveIncrement()
	spend := c.env.Balance(c.owner) - reserve - c.env.BaseFee()
	jtx.RequireTxSuccess(t, c.env.Submit(payment.NewPayment(c.owner.Address, c.issuer.Address, tx.NewXRPAmount(int64(spend)))))
	if short > 0 {
		c.env.NoopWithFee(c.owner, short*c.env.ReserveIncrement())
	}
	c.env.Close()
}

func (c *coverPayout) deleteAndCheck(t *testing.T, want string) {
	t.Helper()
	brokerData, err := c.env.LedgerEntry(c.brokerKey())
	if err != nil || len(brokerData) == 0 {
		t.Fatal("LoanBroker missing before delete")
	}
	cover := lossNumber(t, decodeLendingEntry(t, c.env, c.brokerKey()), "CoverAvailable")
	paid := !cover.IsZero()
	balanceBefore := c.balance(t)
	ownerCountBefore := c.env.OwnerCount(c.owner)
	hadHolding := c.env.LedgerEntryExists(c.holding)

	result := c.env.Submit(lending.NewLoanBrokerDelete(c.owner.Address, c.brokerID()))
	c.env.Close()
	if result.Code != want {
		t.Fatalf("LoanBrokerDelete = %s, want %s", result.Code, want)
	}
	if want != "tesSUCCESS" {
		if !c.env.LedgerEntryExists(c.brokerKey()) {
			t.Fatal("failed LoanBrokerDelete removed the broker")
		}
		if got := c.balance(t); got != balanceBefore {
			t.Fatalf("owner balance = %v, want %v", got, balanceBefore)
		}
		if got := c.env.LedgerEntryExists(c.holding); got != hadHolding {
			t.Fatalf("owner holding exists = %t, want %t", got, hadHolding)
		}
		if got := c.env.OwnerCount(c.owner); got != ownerCountBefore {
			t.Fatalf("owner OwnerCount = %d, want %d", got, ownerCountBefore)
		}
		return
	}
	if c.env.LedgerEntryExists(c.brokerKey()) {
		t.Fatal("LoanBroker still exists after delete")
	}
	wantBalance := balanceBefore
	if paid {
		wantBalance += 5_000
	}
	if got := c.balance(t); got != wantBalance {
		t.Fatalf("owner balance = %v, want %v", got, wantBalance)
	}
	createsHolding := !hadHolding && paid
	if got := c.env.LedgerEntryExists(c.holding); got != (hadHolding || createsHolding) {
		t.Fatalf("owner holding exists = %t, want %t", got, hadHolding || createsHolding)
	}
	wantOwnerCount := ownerCountBefore - 2
	if createsHolding {
		wantOwnerCount++
	}
	if got := c.env.OwnerCount(c.owner); got != wantOwnerCount {
		t.Fatalf("owner OwnerCount = %d, want %d", got, wantOwnerCount)
	}
}

func TestLoanBrokerDeleteCoverPayoutIOU(t *testing.T) {
	type step func(t *testing.T, c *coverPayout)
	trustFlags := func(t *testing.T, c *coverPayout, holder string, flags uint32) {
		t.Helper()
		ts := trustset.NewTrustSet(c.issuer.Address, tx.NewIssuedAmountFromFloat64(0, "USD", holder))
		ts.SetFlags(flags)
		jtx.RequireTxSuccess(t, c.env.Submit(ts))
	}
	setIssuerDefaultRipple := func(t *testing.T, c *coverPayout, on bool) {
		t.Helper()
		b := accounttest.AccountSet(c.issuer)
		if on {
			b = b.SetFlag(accounttx.AccountSetFlagDefaultRipple)
		} else {
			b = b.ClearFlag(accounttx.AccountSetFlagDefaultRipple)
		}
		jtx.RequireTxSuccess(t, c.env.Submit(b.Build()))
	}
	requireAuth := func(t *testing.T, c *coverPayout) {
		c.env.EnableRequireAuth(c.issuer)
		c.env.AuthorizeTrustLine(c.issuer, c.owner, "USD")
	}
	deleteOwnerLine := func(t *testing.T, c *coverPayout) {
		t.Helper()
		c.env.Trust(c.owner, c.amount(0))
		c.env.Close()
		if c.env.LedgerEntryExists(c.holding) {
			t.Fatal("owner trust line not deleted")
		}
	}

	cases := []struct {
		name         string
		setupIssuer  step
		beforeCover  step
		beforeDelete step
		want         byCleanup
		afterDelete  func(t *testing.T, c *coverPayout, fix35 bool)
	}{
		{
			name: "non-rippling owner line",
			beforeCover: func(t *testing.T, c *coverPayout) {
				pseudo, err := state.EncodeAccountID(loanBrokerPseudoID(t, c.env, c.brokerKey()))
				if err != nil {
					t.Fatalf("encode broker pseudo-account: %v", err)
				}
				trustFlags(t, c, pseudo, trustset.TrustSetFlagSetNoRipple)
			},
			beforeDelete: func(t *testing.T, c *coverPayout) {
				trustFlags(t, c, c.owner.Address, trustset.TrustSetFlagSetNoRipple)
			},
			want: byCleanup{both: "terNO_RIPPLE", only34: "tesSUCCESS", only35: "terNO_RIPPLE", neither: "tesSUCCESS"},
		},
		{
			name: "owner line deleted",
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerLine(t, c)
				jtx.RequireTxSuccess(t, c.env.Submit(accounttest.AccountSet(c.owner).SetFlag(accounttx.AccountSetFlagDefaultRipple).Build()))
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
			afterDelete: func(t *testing.T, c *coverPayout, fix35 bool) {
				data, err := c.env.LedgerEntry(c.holding)
				if err != nil || len(data) == 0 {
					t.Fatal("owner trust line missing after delete")
				}
				line, err := state.ParseRippleState(data)
				if err != nil {
					t.Fatalf("parse RippleState: %v", err)
				}
				noRipple := state.LsfLowNoRipple
				ownerID, issuerID := c.owner.AccountID(), c.issuer.AccountID()
				if bytes.Compare(ownerID[:], issuerID[:]) > 0 {
					noRipple = state.LsfHighNoRipple
				}
				if got := line.Flags&noRipple != 0; got != fix35 {
					t.Fatalf("owner side NoRipple = %t, want %t", got, fix35)
				}
			},
		},
		{
			name: "owner line deleted, issuer clears DefaultRipple",
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerLine(t, c)
				setIssuerDefaultRipple(t, c, false)
			},
			want: byCleanup{both: "terNO_RIPPLE", only34: "tesSUCCESS", only35: "terNO_RIPPLE", neither: "tesSUCCESS"},
		},
		{
			name: "issuer clears DefaultRipple",
			beforeDelete: func(t *testing.T, c *coverPayout) {
				setIssuerDefaultRipple(t, c, false)
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
		},
		{
			name: "owner line deleted, owner at reserve",
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerLine(t, c)
				c.leaveBelowReserve(t, 0)
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
		},
		{
			name: "owner line deleted, owner below reserve",
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerLine(t, c)
				c.leaveBelowReserve(t, 2)
			},
			want: byCleanup{both: "tecNO_LINE_INSUF_RESERVE", only34: "tesSUCCESS", only35: "tecNO_LINE_INSUF_RESERVE", neither: "tesSUCCESS"},
		},
		{
			name:         "owner line deleted, issuer requires auth",
			setupIssuer:  requireAuth,
			beforeDelete: deleteOwnerLine,
			want:         byCleanup{both: "tecNO_LINE", only34: "tesSUCCESS", only35: "tecNO_LINE", neither: "tesSUCCESS"},
		},
		{
			name:        "owner line recreated unauthorized",
			setupIssuer: requireAuth,
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerLine(t, c)
				c.env.Trust(c.owner, c.amount(10_000))
				c.env.Close()
			},
			want: byCleanup{both: "tecNO_AUTH", only34: "tesSUCCESS", only35: "tecNO_AUTH", neither: "tesSUCCESS"},
		},
		{
			name: "zero cover, owner line deleted",
			beforeDelete: func(t *testing.T, c *coverPayout) {
				c.withdrawAllCover(t)
				deleteOwnerLine(t, c)
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
		},
	}

	for _, tc := range cases {
		for _, combo := range cleanupCombos {
			t.Run(tc.name+"/"+combo.name, func(t *testing.T) {
				env := newCoverPayoutEnv(t, combo.fix34, combo.fix35)
				issuer, owner := jtx.NewAccount("payout-issuer"), jtx.NewAccount("payout-owner")
				env.FundAmount(issuer, 100_000_000_000)
				env.FundAmount(owner, 100_000_000_000)
				c := &coverPayout{
					env:    env,
					issuer: issuer,
					owner:  owner,
					asset:  tx.Asset{Currency: "USD", Issuer: issuer.Address},
					amount: func(v float64) tx.Amount {
						return tx.NewIssuedAmountFromFloat64(v, "USD", issuer.Address)
					},
					holding: keylet.Line(owner.AccountID(), issuer.AccountID(), "USD"),
				}
				if tc.setupIssuer != nil {
					tc.setupIssuer(t, c)
				}
				env.Trust(owner, c.amount(15_000))
				env.PayIOU(issuer, owner, issuer, "USD", 15_000)
				c.createBroker(t)
				if tc.beforeCover != nil {
					tc.beforeCover(t, c)
				}
				c.depositCover(t)
				env.Close()
				if got := c.balance(t); got != 0 {
					t.Fatalf("owner balance before delete = %v, want 0", got)
				}
				tc.beforeDelete(t, c)
				c.deleteAndCheck(t, tc.want.result(combo.fix34, combo.fix35))
				if tc.afterDelete != nil {
					tc.afterDelete(t, c, combo.fix35)
				}
			})
		}
	}
}

func TestLoanBrokerDeleteCoverPayoutMPT(t *testing.T) {
	type step func(t *testing.T, c *coverPayout)
	unauthorizeOwner := func(t *testing.T, c *coverPayout) {
		c.token.Authorize(mpttest.AuthorizeOpts{Holder: c.owner, Flags: mpttest.TfMPTUnauthorize})
	}
	deleteOwnerMPToken := func(t *testing.T, c *coverPayout) {
		t.Helper()
		c.token.Authorize(mpttest.AuthorizeOpts{Account: c.owner, Flags: mpttest.TfMPTUnauthorize})
		if c.env.LedgerEntryExists(c.holding) {
			t.Fatal("owner MPToken not deleted")
		}
	}
	withdrawCoverAndDeleteMPToken := func(t *testing.T, c *coverPayout) {
		c.withdrawAllCover(t)
		deleteOwnerMPToken(t, c)
	}

	cases := []struct {
		name         string
		flags        uint32
		beforeDelete step
		want         byCleanup
	}{
		{
			name:         "owner unauthorized",
			flags:        mpttest.TfMPTRequireAuth | mpttest.TfMPTCanTransfer,
			beforeDelete: unauthorizeOwner,
			want:         byCleanup{both: "tecNO_AUTH", only34: "tecINVARIANT_FAILED", only35: "tecNO_AUTH", neither: "tesSUCCESS"},
		},
		{
			name:  "owner unauthorized, zero cover",
			flags: mpttest.TfMPTRequireAuth | mpttest.TfMPTCanTransfer | mpttest.TfMPTCanClawback,
			beforeDelete: func(t *testing.T, c *coverPayout) {
				unauthorizeOwner(t, c)
				claw := lending.NewLoanBrokerCoverClawback(c.issuer.Address)
				id, amount := c.brokerID(), c.amount(5_000)
				claw.LoanBrokerID, claw.Amount = &id, &amount
				jtx.RequireTxSuccess(t, c.env.Submit(claw))
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
		},
		{
			name:         "owner MPToken deleted",
			flags:        mpttest.TfMPTCanTransfer,
			beforeDelete: deleteOwnerMPToken,
			want:         byCleanup{both: "tesSUCCESS", only34: "tecNO_AUTH", only35: "tesSUCCESS", neither: "tecNO_AUTH"},
		},
		{
			name:  "owner MPToken deleted, owner at reserve",
			flags: mpttest.TfMPTCanTransfer,
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerMPToken(t, c)
				c.leaveBelowReserve(t, 0)
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tecNO_AUTH", only35: "tesSUCCESS", neither: "tecNO_AUTH"},
		},
		{
			name:  "owner MPToken deleted, owner below reserve",
			flags: mpttest.TfMPTCanTransfer,
			beforeDelete: func(t *testing.T, c *coverPayout) {
				deleteOwnerMPToken(t, c)
				c.leaveBelowReserve(t, 2)
			},
			want: byCleanup{both: "tecINSUFFICIENT_RESERVE", only34: "tecNO_AUTH", only35: "tecINSUFFICIENT_RESERVE", neither: "tecNO_AUTH"},
		},
		{
			name:         "zero cover, owner MPToken deleted",
			flags:        mpttest.TfMPTCanTransfer,
			beforeDelete: withdrawCoverAndDeleteMPToken,
			want:         byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
		},
		{
			name:  "zero cover, owner MPToken deleted, owner below reserve",
			flags: mpttest.TfMPTCanTransfer,
			beforeDelete: func(t *testing.T, c *coverPayout) {
				withdrawCoverAndDeleteMPToken(t, c)
				c.leaveBelowReserve(t, 2)
			},
			want: byCleanup{both: "tesSUCCESS", only34: "tesSUCCESS", only35: "tesSUCCESS", neither: "tesSUCCESS"},
		},
	}

	for _, tc := range cases {
		for _, combo := range cleanupCombos {
			t.Run(tc.name+"/"+combo.name, func(t *testing.T) {
				env := newCoverPayoutEnv(t, combo.fix34, combo.fix35)
				issuer, owner := jtx.NewAccount("payout-issuer"), jtx.NewAccount("payout-owner")
				env.FundAmount(issuer, 100_000_000_000)
				env.FundAmount(owner, 100_000_000_000)
				token := mpttest.NewMPTTester(t, env, issuer, mpttest.MPTInit{Holders: []*jtx.Account{owner}})
				token.Create(mpttest.CreateOpts{Flags: tc.flags})
				token.Authorize(mpttest.AuthorizeOpts{Account: owner})
				if tc.flags&mpttest.TfMPTRequireAuth != 0 {
					token.Authorize(mpttest.AuthorizeOpts{Holder: owner})
				}
				token.Pay(issuer, owner, 15_000)
				rawID, err := hex.DecodeString(token.IssuanceID())
				if err != nil || len(rawID) != 24 {
					t.Fatalf("decode MPT issuance ID %q: %v", token.IssuanceID(), err)
				}
				var id [24]byte
				copy(id[:], rawID)
				c := &coverPayout{
					env:    env,
					issuer: issuer,
					owner:  owner,
					asset:  tx.Asset{MPTIssuanceID: token.IssuanceID()},
					amount: func(v float64) tx.Amount {
						return token.MPTAmount(int64(v))
					},
					holding: keylet.MPTokenByID(id, owner.AccountID()),
					token:   token,
				}
				c.createBroker(t)
				c.depositCover(t)
				env.Close()
				tc.beforeDelete(t, c)
				c.deleteAndCheck(t, tc.want.result(combo.fix34, combo.fix35))
			})
		}
	}
}
