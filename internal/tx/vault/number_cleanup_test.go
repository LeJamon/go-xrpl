package vault

import (
	"encoding/hex"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// TestRoundToVaultScale pins the fixCleanup3_2_0 deposit quantization: an IOU
// deposit is rounded down to the vault's post-deposit AssetsTotal scale, so a
// sub-ULP tail cannot be absorbed by one accounting rail and not the other.
// Integral assets are whole units and pass through untouched.
func TestRoundToVaultScale(t *testing.T) {
	// Integral: any amount is returned unchanged.
	amt := state.NewXRPLNumber(123456789, 0)
	if got := roundToVaultScale(amt, state.NewXRPLNumber(1000, 0), true); !got.Equal(amt) {
		t.Fatalf("integral roundToVaultScale changed the amount: %s", numberToString(got))
	}

	// IOU with a coarse vault total: a deposit carrying digits below the vault
	// scale is truncated down; a clean amount already at scale is unchanged.
	total := state.NewXRPLNumber(1000000, 0) // 1e6, scale -9
	clean := state.NewXRPLNumber(25, -1)     // 2.5, representable at scale -9
	if got := roundToVaultScale(clean, total, false); !got.Equal(clean) {
		t.Fatalf("clean IOU deposit changed: got %s want %s", numberToString(got), numberToString(clean))
	}

	// A dust amount far below the vault scale rounds to zero.
	dust := state.NewXRPLNumber(5, -12)
	if got := roundToVaultScale(dust, total, false); !got.IsZero() {
		t.Fatalf("sub-scale dust did not round to zero: %s", numberToString(got))
	}
}

func TestClampToAssetsTotalScale(t *testing.T) {
	total := state.NewXRPLNumber(1_000_000, 0)
	delta := state.NewXRPLNumber(15, -10)
	want := state.NewXRPLNumber(1, -9)

	if got, result := clampToAssetsTotalScale(total, delta, false); result != ter.TesSUCCESS || !got.Equal(want) {
		t.Fatalf("deposit clamp = (%s, %v), want (%s, tesSUCCESS)", got, result, want)
	}
	if got, result := clampToAssetsTotalScale(total, delta.Negate(), false); result != ter.TesSUCCESS || !got.Equal(delta) {
		t.Fatalf("withdrawal clamp = (%s, %v), want (%s, tesSUCCESS)", got, result, delta)
	}
	if _, result := clampToAssetsTotalScale(total, state.NewXRPLNumber(1, -10), false); result != ter.TecPRECISION_LOSS {
		t.Fatalf("sub-ULP clamp = %v, want tecPRECISION_LOSS", result)
	}
	if got, result := clampToAssetsTotalScale(state.NewXRPLNumber(100, 0), state.NewXRPLNumber(-3, 0), true); result != ter.TesSUCCESS || !got.Equal(state.NewXRPLNumber(3, 0)) {
		t.Fatalf("integral clamp = (%s, %v), want (3, tesSUCCESS)", got, result)
	}
}

func TestClampToAssetsTotalScaleBoundaryGrid(t *testing.T) {
	cases := []struct {
		name, total, delta, want string
	}{
		{name: "debit crosses decade", total: "1000000", delta: "-73e-11", want: "7e-10"},
		{name: "debit finer scale", total: "1", delta: "-73e-17", want: "7e-16"},
		{name: "credit crosses scale", total: "9999999999999999e-15", delta: "5", want: "4999999999999991e-15"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			total, err := vaultNumber(test.total)
			if err != nil {
				t.Fatal(err)
			}
			delta, err := vaultNumber(test.delta)
			if err != nil {
				t.Fatal(err)
			}
			want, err := vaultNumber(test.want)
			if err != nil {
				t.Fatal(err)
			}
			got, result := clampToAssetsTotalScale(total, delta, false)
			if result != ter.TesSUCCESS || got.Cmp(want) != 0 {
				t.Fatalf("clamp = (%s, %v), want (%s, tesSUCCESS)", got, result, want)
			}
		})
	}
	if _, result := clampToAssetsTotalScale(
		state.NewXRPLNumber(1_000_000, 0),
		state.NewXRPLNumber(9_999_999_999_999_999, -25),
		false,
	); result != ter.TecPRECISION_LOSS {
		t.Fatalf("credit rounding leak = %v, want tecPRECISION_LOSS", result)
	}
	if _, result := clampToAssetsTotalScale(
		state.NewXRPLNumber(1_000_000, 0),
		state.NewXRPLNumber(4, -10),
		false,
	); result != ter.TecPRECISION_LOSS {
		t.Fatalf("sub-ULP credit = %v, want tecPRECISION_LOSS", result)
	}
}

func TestDebitIsNonZeroDust(t *testing.T) {
	total := state.NewXRPLNumber(1_000_000, 0)
	asset := tx.Asset{Currency: "USD"}
	if !debitIsNonZeroDust(total, state.NewXRPLNumber(1, -10), asset) {
		t.Fatal("sub-ULP IOU debit should be dust")
	}
	if debitIsNonZeroDust(total, state.NewXRPLNumber(1, -9), asset) {
		t.Fatal("one-ULP IOU debit should change the stored total")
	}
	if debitIsNonZeroDust(total, state.NewXRPLNumber(0, 0), asset) {
		t.Fatal("zero debit should not be dust")
	}
	xrpLimit := state.NewXRPLNumberScaled(int64(state.MaxNativeDrops), 0, state.MantissaScaleLarge, state.RoundToNearest)
	credit := state.NewXRPLNumberScaled(-1, 0, state.MantissaScaleLarge, state.RoundToNearest)
	require.PanicsWithValue(t, "Native currency amount out of range", func() {
		debitIsNonZeroDust(xrpLimit, credit, tx.Asset{Currency: "XRP"})
	})
	require.False(t, debitIsNonZeroDust(xrpLimit, credit, tx.Asset{MPTIssuanceID: "010000000000000000000000000000000000000000000000"}))
}

func TestAssetsToSharesWithdrawLossExhaustion(t *testing.T) {
	shareTotal := state.NewXRPLNumber(100, 0)
	if got := assetsToSharesWithdraw(
		state.NewXRPLNumber(100, 0),
		state.NewXRPLNumber(100, 0),
		shareTotal,
		state.NewXRPLNumber(1, 0),
		true,
	); !got.IsZero() {
		t.Fatalf("loss-exhausted withdrawal shares = %s, want zero", got)
	}
}

func TestAssetWithdrawalAmountsTruncatesShares(t *testing.T) {
	total := state.NewXRPLNumber(3, 0)
	shares := state.NewXRPLNumber(2, 0)
	assets := state.NewXRPLNumber(1, 0)
	nearest, _, result := assetWithdrawalAmounts(total, state.NewXRPLNumber(0, 0), shares, assets, true, false)
	require.Equal(t, ter.TesSUCCESS, result)
	require.Equal(t, uint64(1), nearest)
	truncated, payout, result := assetWithdrawalAmounts(total, state.NewXRPLNumber(0, 0), shares, assets, true, true)
	require.Equal(t, ter.TecPRECISION_LOSS, result)
	require.Zero(t, truncated)
	require.True(t, payout.IsZero())
}

func TestAssetWithdrawalAmountsNeverOverpays(t *testing.T) {
	cases := []struct {
		name, total, shares, assets string
		result                      ter.Result
	}{
		{name: "fractional", total: "66665e-1", shares: "5e9", assets: "1000", result: ter.TesSUCCESS},
		{name: "precision boundary", total: "9999999999999999", shares: "1000000000000000", assets: "2", result: ter.TecPRECISION_LOSS},
		{name: "tiny", total: "1000000", shares: "2e15", assets: "16e-10", result: ter.TesSUCCESS},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			total, err := vaultNumber(test.total)
			if err != nil {
				t.Fatal(err)
			}
			shareTotal, err := vaultNumber(test.shares)
			if err != nil {
				t.Fatal(err)
			}
			assets, err := vaultNumber(test.assets)
			if err != nil {
				t.Fatal(err)
			}
			_, payout, result := assetWithdrawalAmounts(total, state.NewXRPLNumber(0, 0), shareTotal, assets, false, true)
			require.Equal(t, test.result, result)
			if payout.Cmp(assets) > 0 {
				t.Fatalf("payout %s exceeds requested %s", payout, assets)
			}
		})
	}
}

func TestVaultNumberOverflowRecovery(t *testing.T) {
	runtimePanic := func() (value any) {
		defer func() { value = recover() }()
		var entries map[string]int
		entries["x"] = 1
		return nil
	}()
	for _, tc := range []struct {
		name      string
		value     any
		expected  ter.Result
		propagate bool
	}{
		{"number overflow", "XRPLNumber::normalize overflow", ter.TecPATH_DRY, false},
		{"number divide by zero", "XRPLNumber: divide by zero", ter.TecPATH_DRY, false},
		{"amount divide by zero", "division by zero", ter.TesSUCCESS, true},
		{"runtime panic", runtimePanic, ter.TesSUCCESS, true},
		{"unexpected panic", "unexpected ledger failure", ter.TesSUCCESS, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := ter.TesSUCCESS
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				func() { defer recoverVaultNumberOverflow(&result); panic(tc.value) }()
			}()
			if result != tc.expected {
				t.Fatalf("result = %v, want %v", result, tc.expected)
			}
			if tc.propagate && recovered != tc.value {
				t.Fatalf("panic = %v, want %v", recovered, tc.value)
			}
			if !tc.propagate && recovered != nil {
				t.Fatalf("unexpected panic: %v", recovered)
			}
		})
	}
}

type panicOnReadView struct {
	tx.LedgerView
	key   [32]byte
	value any
}

func (v panicOnReadView) Read(k keylet.Keylet) ([]byte, error) {
	if k.Key == v.key {
		panic(v.value)
	}
	return v.LedgerView.Read(k)
}

func TestVaultAmountConversionsRecoverOnlyNumberOverflow(t *testing.T) {
	const unrelated = "unexpected ledger failure"
	const overflow = "XRPLNumber::normalize overflow"
	account := [20]byte{1}
	issuer := [20]byte{2}
	shareID := keylet.MakeMPTID(1, issuer)
	withdrawFixture := func(t *testing.T, assetsTotal string) (*mptArmsView, *vaultData, *VaultWithdraw, tx.EngineConfig) {
		view := newMPTArmsView()
		issuance, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
			Issuer:            issuer,
			Sequence:          1,
			OutstandingAmount: 1,
		})
		require.NoError(t, err)
		require.NoError(t, view.Insert(keylet.MPTIssuance(shareID), issuance))
		config := tx.EngineConfig{Rules: rulesWithFix(true)}
		buildArmsCtx(t, view, account, config.Rules)
		vd := &vaultData{
			ShareMPTID:      shareID,
			Asset:           tx.Asset{Currency: "USD", Issuer: state.EncodeAccountIDSafe(issuer)},
			AssetsTotal:     assetsTotal,
			AssetsAvailable: assetsTotal,
		}
		withdraw := NewVaultWithdraw(
			state.EncodeAccountIDSafe(account),
			makeValidVaultID(),
			state.NewMPTAmountWithIssuanceID(math.MaxInt64, "", hex.EncodeToString(shareID[:])),
		)
		return view, vd, withdraw, config
	}

	t.Run("withdraw preclaim/overflow", func(t *testing.T) {
		view, vd, withdraw, config := withdrawFixture(t, "9e90")
		require.Equal(t, ter.TecPATH_DRY, withdraw.canWithdrawShares(view, vd, account, account, config))
	})
	t.Run("withdraw preclaim/unrelated panic", func(t *testing.T) {
		view, vd, withdraw, config := withdrawFixture(t, "10")
		panicking := panicOnReadView{LedgerView: view, key: keylet.Account(account).Key, value: unrelated}
		require.PanicsWithValue(t, unrelated, func() {
			withdraw.canWithdrawShares(panicking, vd, account, account, config)
		})
	})
	t.Run("withdraw apply/sole shareholder before conversion", func(t *testing.T) {
		view, vd, withdraw, config := withdrawFixture(t, "10")
		ctx := buildArmsCtx(t, view, account, config.Rules)
		ctx.View = panicOnReadView{LedgerView: view, key: keylet.MPTokenByID(shareID, account).Key, value: overflow}
		require.PanicsWithValue(t, overflow, func() {
			withdraw.withdrawalAmounts(ctx, vd, &state.MPTokenIssuanceData{OutstandingAmount: 1}, tx.TransferRateParity)
		})
	})
	t.Run("withdraw apply/unrelated panic", func(t *testing.T) {
		view, vd, withdraw, config := withdrawFixture(t, "10")
		ctx := buildArmsCtx(t, view, account, config.Rules)
		ctx.View = panicOnReadView{LedgerView: view, key: keylet.MPTokenByID(shareID, account).Key, value: unrelated}
		require.PanicsWithValue(t, unrelated, func() {
			withdraw.withdrawalAmounts(ctx, vd, &state.MPTokenIssuanceData{OutstandingAmount: 1}, tx.TransferRateParity)
		})
	})
	t.Run("deposit/unrelated panic", func(t *testing.T) {
		f := newVaultDepositIOUFixture(t)
		f.ctx.View = panicOnReadView{LedgerView: f.view, key: keylet.Line(f.depositorID, f.issuerID, "USD").Key, value: unrelated}
		require.PanicsWithValue(t, unrelated, func() {
			f.deposit.Apply(f.ctx)
		})
	})
	t.Run("deposit/overflow checking depositor dust", func(t *testing.T) {
		f := newVaultDepositIOUFixture(t)
		f.ctx.View = panicOnReadView{LedgerView: f.view, key: keylet.Line(f.depositorID, f.issuerID, "USD").Key, value: overflow}
		require.Equal(t, ter.TecPATH_DRY, f.deposit.Apply(f.ctx))
	})
	t.Run("deposit/overflow before conversion", func(t *testing.T) {
		f := newVaultDepositIOUFixture(t)
		f.ctx.View = panicOnReadView{LedgerView: f.view, key: keylet.VaultByID(f.vaultID).Key, value: overflow}
		require.PanicsWithValue(t, overflow, func() { f.deposit.Apply(f.ctx) })
	})
	t.Run("clawback/unrelated panic", func(t *testing.T) {
		f := newVaultClawbackFixture(t, 2)
		vd, err := readVault(f.view, f.vaultKey)
		require.NoError(t, err)
		issuance := clawbackTestIssuance(t, f.view, f.shareMPTID)
		f.ctx.View = panicOnReadView{LedgerView: f.view, key: keylet.MPTokenByID(f.shareMPTID, f.holderID).Key, value: unrelated}
		require.PanicsWithValue(t, unrelated, func() {
			f.txn.clawbackAmounts(f.ctx, vd, issuance, f.assetIssuerID, f.holderID)
		})
	})
	t.Run("clawback/legacy conversion outside recovery", func(t *testing.T) {
		f := newVaultClawbackFixture(t, 2)
		f.ctx.Config.Rules = rulesWithFix(false)
		f.ctx.View = panicOnReadView{LedgerView: f.view, key: keylet.MPTokenByID(f.shareMPTID, f.holderID).Key, value: overflow}
		require.PanicsWithValue(t, overflow, func() { f.txn.Apply(f.ctx) })
	})
}
