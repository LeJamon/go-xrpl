package amm_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	ammtest "github.com/LeJamon/go-xrpl/internal/testing/amm"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestAMMClawbackMPTResidualSupply(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		delta                          int64
		both, capped, withdraw         bool
		noLending, fixV13, fixRounding bool
		result                         ter.Result
	}{
		{name: "last provider", result: ter.TecAMM_BALANCE},
		{name: "lower mantissa", delta: -1, result: ter.TecAMM_BALANCE},
		{name: "higher mantissa", delta: 1, result: ter.TecAMM_BALANCE},
		{name: "return both assets", both: true, result: ter.TecAMM_BALANCE},
		{name: "above provider share", capped: true, result: ter.TecAMM_BALANCE},
		{name: "without vault or lending", noLending: true, result: ter.TecAMM_BALANCE},
		{name: "ordinary withdrawal", withdraw: true, result: ter.TesSUCCESS},
		{name: "adjusted supply", fixRounding: true, result: ter.TesSUCCESS},
		{name: "both fixes", fixV13: true, fixRounding: true, result: ter.TesSUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := ammtest.NewAMMTestEnv(t)
			env.EnableFeature("MPTokensV2")
			if !tc.fixV13 {
				env.DisableFeature("fixAMMv1_3")
			}
			if !tc.fixRounding {
				env.DisableFeature("fixAMMClawbackRounding")
			}
			if tc.noLending {
				env.DisableFeature("SingleAssetVault")
				env.DisableFeature("LendingProtocol")
			}
			env.SetVerifySignatures(true)
			for _, acc := range []*jtx.Account{env.GW, env.Alice, env.Bob} {
				env.FundAmount(acc, uint64(jtx.XRP(100_000)))
			}
			env.Close()
			env.EnableOpenLedgerReplay()
			issue := func() (*mpttest.MPTTester, tx.Asset) {
				t.Helper()
				token := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
				token.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanClawback | mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer})
				for _, provider := range []*jtx.Account{env.Alice, env.Bob} {
					token.Authorize(mpttest.AuthorizeOpts{Account: provider})
					token.Pay(env.GW, provider, 40_000_000_000)
				}
				return token, tx.Asset{MPTIssuanceID: token.IssuanceID()}
			}
			x, a := issue()
			y, b := issue()
			env.Close()
			submit := func(tr tx.Transaction) {
				t.Helper()
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
				env.Close()
			}
			submit(ammtest.AMMCreate(env.Alice, x.MPTAmount(2), y.MPTAmount(1)).Build())
			lp := env.LPTokenAmountFromLedger(a, b, 1000)
			fraction := state.NewIssuedAmountFromValue(1_576_123_487_565_916+tc.delta, -15, lp.Currency, lp.Issuer)
			submit(ammtest.AMMDeposit(env.Alice, a, b).LPToken().LPTokenOut(fraction).Build())
			submit(ammtest.AMMDeposit(env.Bob, a, b).LPToken().LPTokenOut(lp).Build())
			submit(ammtest.AMMWithdraw(env.Alice, a, b).LPToken().LPTokenIn(fraction).Build())
			submit(ammtest.AMMWithdraw(env.Bob, a, b).WithdrawAll().Build())
			pool := env.ReadAMMData(a, b)
			require.NotNil(t, pool)
			account := ammtest.AMMAccount(t, env, a, b)
			share := env.IOUBalance(env.Alice, account, lp.Currency)
			require.NotNil(t, share)
			require.Negative(t, share.Compare(pool.LPTokenBalance))
			if tc.withdraw {
				submit(ammtest.AMMWithdraw(env.Alice, a, b).WithdrawAll().Build())
				return
			}
			claw := ammtest.AMMClawback(env.GW, env.Alice.Address, a, b)
			if tc.both {
				claw.ClawTwoAssets()
			}
			if tc.capped {
				claw.Amount(x.MPTAmount(1000))
			}
			tr := claw.Build()
			balance, seq := env.Balance(env.GW), env.Seq(env.GW)
			res := env.SubmitSignedBinary(tr)
			require.Equal(t, tc.result.String(), res.Code)
			require.True(t, res.Applied)
			env.Close()
			require.Equal(t, balance-env.BaseFee(), env.Balance(env.GW))
			require.Equal(t, seq+1, env.Seq(env.GW))
			if tc.result == ter.TesSUCCESS {
				require.Nil(t, env.ReadAMMData(a, b))
				return
			}
			require.Equal(t, pool, env.ReadAMMData(a, b))
			require.Equal(t, share, env.IOUBalance(env.Alice, account, lp.Currency))
			require.Equal(t, uint32(3), env.OwnerCount(env.Alice))
			require.EqualValues(t, 2, readAMMClawbackMPToken(t, env, x.IssuanceID(), account).MPTAmount)
			require.EqualValues(t, 1, readAMMClawbackMPToken(t, env, y.IssuanceID(), account).MPTAmount)
			id, err := tx.ComputeTransactionHash(tr)
			require.NoError(t, err)
			blob, found, err := env.LastClosedLedger().GetTransaction(id)
			require.NoError(t, err)
			require.True(t, found)
			_, meta, err := tx.SplitTxWithMetaBlobStrict(blob)
			require.NoError(t, err)
			require.Equal(t, 151, len(meta))
		})
	}
}
