package amm_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	ammtest "github.com/LeJamon/go-xrpl/internal/testing/amm"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func setupBidFloorPool(t *testing.T, cleanup, mpt bool) (*ammtest.AMMTestEnv, tx.Asset) {
	t.Helper()
	features := []string{}
	if mpt {
		features = append(features, "MPTokensV2")
	}
	env := newLPAuthEnv(t, cleanup, features...)
	env.FundAmount(env.GW, uint64(jtx.XRP(2_000)))
	env.FundAmount(env.Alice, uint64(jtx.XRP(2_000)))
	env.Close()

	asset2 := env.USD
	amount2 := lpAuthAmount(env.USD, 1_000)
	if mpt {
		btc := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
		btc.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer})
		btc.Authorize(mpttest.AuthorizeOpts{Account: env.Alice})
		btc.Pay(env.GW, env.Alice, 2_000)
		asset2 = tx.Asset{MPTIssuanceID: btc.IssuanceID()}
		amount2 = btc.MPTAmount(1_000)
	} else {
		env.Trust(env.Alice, env.GW, "USD", 4_000)
		env.Close()
		env.PayIOU(env.GW, env.Alice, "USD", 2_000)
	}
	env.Close()

	jtx.RequireTxSuccess(t, env.Submit(ammtest.AMMCreate(env.GW, ammtest.XRPAmount(1_000), amount2).TradingFee(1_000).Build()))
	env.Close()
	return env, asset2
}

// A bid that burns all but one LPToken succeeds without fixCleanup3_5_0 and
// fails with tecAMM_FAILED with it, for an IOU and an MPT pool.
// Reference: rippled AMM_test.cpp and AMMMPT_test.cpp testInvalidBid
// ("fixCleanup3_5_0 keeps the LPToken balance above a floor").
func TestAMMBidLPTokenFloor(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		for _, mpt := range []bool{false, true} {
			t.Run(fmt.Sprintf("mpt=%t", mpt), func(t *testing.T) {
				env, asset2 := setupBidFloorPool(t, cleanup, mpt)
				lptIssue := env.LPTokenAmountFromLedger(ammtest.XRP(), asset2, 0)
				bid := func(bidMin string) jtx.TxResult {
					amount, err := state.NewIssuedAmountFromDecimalString(bidMin, lptIssue.Currency, lptIssue.Issuer)
					require.NoError(t, err)
					return env.Submit(ammtest.AMMBid(env.GW, ammtest.XRP(), asset2).BidMin(amount).Build())
				}
				lptBalance := func() string { return env.ReadAMMData(ammtest.XRP(), asset2).LPTokenBalance.Value() }
				require.Equal(t, "1000000", lptBalance())

				result := bid("999999")
				env.Close()
				if cleanup {
					jtx.RequireTxClaimed(t, result, ter.TecAMM_FAILED.String())
					require.Equal(t, "1000000", lptBalance())
					env.ExpectLPTokens(env.GW, ammtest.XRP(), asset2, 1_000_000)

					result = bid("999901")
					env.Close()
					jtx.RequireTxClaimed(t, result, ter.TecAMM_FAILED.String())
					require.Equal(t, "1000000", lptBalance())

					jtx.RequireTxSuccess(t, bid("999900"))
					env.Close()
					require.Equal(t, "100", lptBalance())
					env.ExpectLPTokens(env.GW, ammtest.XRP(), asset2, 100)
					return
				}

				jtx.RequireTxSuccess(t, result)
				slot := env.ReadAMMData(ammtest.XRP(), asset2).AuctionSlot
				require.Equal(t, env.GW.ID, slot.Account)
				require.Equal(t, "999999", slot.Price.Value())
				require.Equal(t, "1", lptBalance())
				env.ExpectLPTokens(env.GW, ammtest.XRP(), asset2, 1)

				jtx.RequireTxClaimed(t, bid("1"), ter.TecAMM_INVALID_TOKENS.String())
			})
		}
	})
}
