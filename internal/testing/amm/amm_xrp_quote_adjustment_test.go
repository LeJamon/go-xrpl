package amm_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	coreamm "github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type singleAssetXRPQuote struct {
	name      string
	request   int64
	withdraw  bool
	disable   string
	code      ter.Result
	poolDelta int64
	supply    string
}

func TestAMMSingleAssetXRPQuoteAdjustment(t *testing.T) {
	const (
		half     = 10_000_000_000_000_006
		nearFull = 19_999_999_999_999_995
	)
	for _, tc := range []singleAssetXRPQuote{
		{"deposit below", half - 1, false, "", ter.TesSUCCESS, half - 1, "38729833462074.16"},
		{"deposit", half, false, "", ter.TesSUCCESS, half, "38729833462074.16"},
		{"deposit above", half + 1, false, "", ter.TesSUCCESS, half + 1, "38729833462074.16"},
		{"deposit near full", nearFull, false, "", ter.TesSUCCESS, 19_999_999_999_999_940, "44721359549995.77"},
		{"deposit one drop more", nearFull + 1, false, "", ter.TesSUCCESS, 19_999_999_999_999_940, "44721359549995.77"},
		{"withdraw below", half - 1, true, "", ter.TesSUCCESS, -9_999_999_999_999_996, "22360679774997.90"},
		{"withdraw", half, true, "", ter.TesSUCCESS, -9_999_999_999_999_996, "22360679774997.90"},
		{"withdraw above", half + 1, true, "", ter.TesSUCCESS, -9_999_999_999_999_996, "22360679774997.90"},
		{"withdraw near full", nearFull, true, "", ter.TecPRECISION_LOSS, 0, "31622776601683.79"},
		{"withdraw one drop more", nearFull + 1, true, "", ter.TecPRECISION_LOSS, 0, "31622776601683.79"},
		{"withdraw before cleanup", nearFull, true, "fixCleanup3_3_0", ter.TecINVARIANT_FAILED, 0, "31622776601683.79"},
		{"deposit before adjustment", half, false, "fixAMMv1_3", ter.TesSUCCESS, 10_000_000_000_000_020, "38729833462074.19"},
		{"withdraw before adjustment", nearFull, true, "fixAMMv1_3", ter.TecAMM_BALANCE, 0, "31622776601683.80"},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.check(t, "") })
	}
	for _, feature := range []string{"SingleAssetVault", "LendingProtocol", "MPTokensV2"} {
		for _, tc := range []singleAssetXRPQuote{
			{"deposit", half, false, "", ter.TesSUCCESS, 9_999_999_999_999_993, "38729833462074.16"},
			{"withdraw", nearFull, true, "", ter.TesSUCCESS, -nearFull, "500000"},
		} {
			t.Run(feature+"/"+tc.name, func(t *testing.T) { tc.check(t, feature) })
		}
	}
}

func (tc singleAssetXRPQuote) check(t *testing.T, enable string) {
	t.Helper()
	env := amm.NewAMMTestEnv(t)
	for _, feature := range []string{"SingleAssetVault", "LendingProtocol", "MPTokensV2"} {
		if feature == enable {
			env.EnableFeature(feature)
		} else {
			env.DisableFeature(feature)
		}
	}
	if tc.disable != "" {
		env.DisableFeature(tc.disable)
	}
	provider, bank := jtx.NewAccount("harbor"), jtx.NewAccount("dock")
	env.FundAmount(provider, 45_000_000_000_000_000)
	env.FundAmount(bank, 5_000_000_000)
	env.CloseToParentCloseTime(831000000)
	env.EnableOpenLedgerReplay()
	setup := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
		env.Close()
	}
	usd := func(n int64, exponent int) tx.Amount {
		return state.NewIssuedAmountFromValue(n, exponent, "USD", bank.Address)
	}
	const poolDrops = 20_000_000_000_000_000
	issued := usd(5_000_000_000_000_001, -5)
	setup(trustset.TrustSet(provider, usd(1, 13)).Build())
	setup(payment.PayIssued(bank, provider, usd(1, 12)).Build())
	setup(amm.AMMCreate(provider, tx.NewXRPAmount(poolDrops), issued).Fee("50000000").Build())

	xrp, dollar := amm.XRP(), tx.Asset{Currency: "USD", Issuer: bank.Address}
	pool := amm.AMMAccount(t, env, xrp, dollar)
	lp := env.ReadAMMData(xrp, dollar).LPTokenBalance
	lpLine := keylet.Line(provider.ID, pool.ID, lp.Currency)
	before := snapshotLedgerState(t, env.TestEnv, []keylet.Keylet{
		coreamm.ComputeAMMKeylet(xrp, dollar), keylet.Account(pool.ID), lpLine, keylet.Line(bank.ID, pool.ID, "USD"),
	})
	balance, seq := env.Balance(provider), env.Seq(provider)
	amount := tx.NewXRPAmount(tc.request)
	var txn tx.Transaction
	if tc.withdraw {
		txn = amm.AMMWithdraw(provider, xrp, dollar).Amount(amount).SingleAsset().Build()
	} else {
		txn = amm.AMMDeposit(provider, xrp, dollar).Amount(amount).SingleAsset().Build()
	}
	result := env.SubmitSignedBinary(txn)
	require.Equal(t, tc.code.String(), result.Code)
	require.True(t, result.Applied)
	require.Equal(t, uint64(10), result.Fee)
	require.NotNil(t, result.Metadata)
	require.Equal(t, tc.code, result.Metadata.TransactionResult)
	if tc.code != ter.TesSUCCESS {
		requireClaimedSupplyFailure(t, env.TestEnv, provider, result, tc.code.String(), before, seq, balance)
	} else {
		entries := make([]string, 0, len(result.Metadata.AffectedNodes))
		for _, node := range result.Metadata.AffectedNodes {
			require.Equal(t, "ModifiedNode", node.NodeType)
			entries = append(entries, node.LedgerEntryType)
		}
		require.ElementsMatch(t, []string{"AMM", "RippleState", "AccountRoot", "AccountRoot"}, entries)
	}
	env.Close()
	require.Equal(t, seq+1, env.Seq(provider))
	require.Equal(t, int64(balance)-10-tc.poolDelta, int64(env.Balance(provider)))
	require.Equal(t, poolDrops+tc.poolDelta, int64(env.AMMPoolXRP(pool)))
	require.Equal(t, issued, env.AMMPoolIOUPrecise(pool, bank, "USD"))
	requireAMMAmount(t, env.ReadAMMData(xrp, dollar).LPTokenBalance, tc.supply)
	line := readBidLPLine(t, env, lpLine)
	requireAMMAmount(t, bidLPHolding(line, provider.ID, pool.ID), tc.supply)
}
