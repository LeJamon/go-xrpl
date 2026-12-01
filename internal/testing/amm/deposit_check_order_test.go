package amm_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	coreamm "github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/stretchr/testify/require"
)

func TestAMMDepositChecksEachAssetBeforeItsSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bobMPT   int64
		expected string
	}{
		{name: "mpt-unfunded/xrp-zero", expected: "tecUNFUNDED_AMM"},
		{name: "mpt-funded/xrp-zero", bobMPT: 1_000, expected: "temBAD_AMOUNT"},
		// Enough for the proportional MPT amount, not for the single-asset
		// re-pricing a dropped zero second amount would select.
		{name: "mpt-funded-proportionally/xrp-zero", bobMPT: 150, expected: "temBAD_AMOUNT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			env.EnableFeature("MPTokensV2")
			env.DisableFeature("fixAMMv1_3")
			for _, account := range []*jtx.Account{env.GW, env.Alice, env.Bob} {
				env.FundAmount(account, uint64(jtx.XRP(100_000)))
			}
			env.Close()

			token := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
			token.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer})
			token.Authorize(mpttest.AuthorizeOpts{Account: env.Alice})
			token.Authorize(mpttest.AuthorizeOpts{Account: env.Bob})
			token.Pay(env.GW, env.Alice, 1_000_000_000)
			if tc.bobMPT > 0 {
				token.Pay(env.GW, env.Bob, tc.bobMPT)
			}
			asset := tx.Asset{MPTIssuanceID: token.IssuanceID()}
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, token.MPTAmount(1_000_000_000), amm.XRPAmount(1)).Build()))
			env.Close()

			ammData := env.ReadAMMData(asset, amm.XRP())
			require.NotNil(t, ammData)
			require.Equal(t, asset, ammData.Asset)
			lpOut := state.NewIssuedAmountFromFloat64(
				ammData.LPTokenBalance.Float64()*1e-7, ammData.LPTokenBalance.Currency, ammData.LPTokenBalance.Issuer,
			)
			key := coreamm.ComputeAMMKeylet(asset, amm.XRP())
			poolBefore, err := env.LedgerEntry(key)
			require.NoError(t, err)
			ammAccount := env.ReadAMMAccount(asset, amm.XRP())
			require.NotNil(t, ammAccount)
			xrpPoolBefore := env.AMMPoolXRP(ammAccount)
			balanceBefore, sequenceBefore := env.Balance(env.Bob), env.Seq(env.Bob)

			result := env.Submit(amm.AMMDeposit(env.Bob, asset, amm.XRP()).LPTokenOut(lpOut).LPToken().Build())
			require.Equal(t, tc.expected, result.Code)
			if result.IsClaimed() {
				require.Equal(t, balanceBefore-env.BaseFee(), env.Balance(env.Bob))
				require.Equal(t, sequenceBefore+1, env.Seq(env.Bob))
			} else {
				require.Equal(t, balanceBefore, env.Balance(env.Bob))
				require.Equal(t, sequenceBefore, env.Seq(env.Bob))
			}
			poolAfter, err := env.LedgerEntry(key)
			require.NoError(t, err)
			require.Equal(t, poolBefore, poolAfter)
			require.Equal(t, xrpPoolBefore, env.AMMPoolXRP(ammAccount))
			token.RequireMPTokenAmount(env.Bob, tc.bobMPT)
		})
	}
}
