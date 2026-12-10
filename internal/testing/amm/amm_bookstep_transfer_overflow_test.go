package amm_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// With fixCleanup3_5_0 or MPTokensV2 an AMM offer whose grossed-up input overflows is stepped over.
func TestAMMOfferTransferFeeOverflow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fixed bool
		mptV2 bool
		want  ter.Result
	}{
		{name: "fixOff", fixed: false, want: ter.TecINTERNAL},
		{name: "fixOn", fixed: true, want: ter.TecPATH_PARTIAL},
		{name: "mptV2Only", fixed: false, mptV2: true, want: ter.TecPATH_PARTIAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			if tc.fixed {
				env.EnableFeature("fixCleanup3_5_0")
			} else {
				env.DisableFeature("fixCleanup3_5_0")
			}
			if tc.mptV2 {
				env.EnableFeature("MPTokensV2")
			}
			gw, lp, taker, dst := env.GW, env.Alice, env.Bob, env.Carol
			for _, a := range []*jtx.Account{gw, lp, taker, dst} {
				env.FundAmount(a, uint64(jtx.XRP(100_000)))
			}
			env.Close()
			usdMax := jtx.IssuedCurrencyFromMantissa(gw, "USD", 9999999999999999, 80)
			env.TestEnv.Trust(lp, usdMax)
			env.TestEnv.Trust(taker, usdMax)
			env.Close()
			pool := jtx.IssuedCurrencyFromMantissa(gw, "USD", 6, 93)
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, lp, pool).Build()))
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, taker, amm.IOUAmount(gw, "USD", 1000)).Build()))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(lp, amm.XRPAmount(10_000), pool).TradingFee(1000).Build()))
			env.Close()
			env.SetTransferRate(gw, 2_000_000_000)
			env.Close()

			result := env.Submit(payment.Pay(taker, dst, uint64(jtx.XRP(100))).
				SendMax(amm.IOUAmount(gw, "USD", 1000)).Build())
			jtx.RequireTxClaimed(t, result, tc.want.String())
		})
	}
}
