package payment

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txpayment "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestStrandShape_XRPToXRPBook(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD")
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(gw,
		tx.NewXRPAmount(jtx.XRP(100)),
		tx.NewIssuedAmountFromFloat64(100, "USD", gw.Address),
	))
	env.Close()

	paths := [][]txpayment.PathStep{{currencyPath("XRP"), issuePath("USD", gw)}}
	result := env.Submit(PayIssued(alice, bob, tx.NewIssuedAmountFromFloat64(1, "USD", gw.Address)).
		SendMax(tx.NewXRPAmount(jtx.XRP(2))).
		Paths(paths).
		Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH)
	require.False(t, result.Applied)
}

func TestStrandShape_SenderAsPathElement(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD")
	paths := [][]txpayment.PathStep{{accountPath(alice)}}
	amount := tx.NewIssuedAmountFromFloat64(1, "USD", gw.Address)

	result := env.Submit(PayIssued(alice, bob, amount).Paths(paths).Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH)
	require.False(t, result.Applied)

	result = env.Submit(PayIssued(alice, bob, amount).Paths(paths).NoDirectRipple().Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH)
	require.False(t, result.Applied)
}

// The strand alice→gw→alice→bob revisits its own source.
func TestStrandShape_LoopBackThroughSender(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD")
	jtx.RequireTxSuccess(t, env.Submit(trust(bob, alice, "USD", 1_000)))
	env.Close()
	paths := [][]txpayment.PathStep{{accountPath(gw), accountPath(alice)}}

	result := env.Submit(PayIssued(alice, bob, tx.NewIssuedAmountFromFloat64(1, "USD", bob.Address)).
		Paths(paths).
		Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH_LOOP)
	require.False(t, result.Applied)
}

// NoRipple is checked before loop detection, so the looping strand is dropped
// with terNO_RIPPLE and the default path delivers.
func TestStrandShape_NoRippleBeforeLoop(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD")
	carol := jtx.NewAccount("carol")
	env.FundAmount(carol, uint64(jtx.XRP(10_000)))
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustLine(carol, "USD", gw, "1000").NoRipple().Build()))
	env.Close()

	paths := [][]txpayment.PathStep{{accountPath(gw), accountPath(carol)}}
	result := env.Submit(PayIssued(alice, bob, tx.NewIssuedAmountFromFloat64(10, "USD", gw.Address)).
		Paths(paths).
		Build())
	jtx.RequireTxSuccess(t, result)
	require.True(t, result.Applied)
	env.Close()

	jtx.RequireIOUBalance(t, env, alice, gw, "USD", 90)
	jtx.RequireIOUBalance(t, env, bob, gw, "USD", 10)
}

func TestStrandShape_ImpliedStepAfterBookDoesNotCapDestinationQualityIn(t *testing.T) {
	tests := []struct {
		name       string
		explicit   bool
		aliceDrops uint64
	}{
		{name: "book then destination", explicit: true, aliceDrops: 8_333_334},
		{name: "book then issuer", explicit: false, aliceDrops: 10_000_000},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			gw := jtx.NewAccount("gw")
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			mm := jtx.NewAccount("mm")
			for _, account := range []*jtx.Account{gw, alice, bob, mm} {
				env.FundAmount(account, uint64(jtx.XRP(10_000)))
			}
			env.Close()
			usd := func(mantissa int64, exponent int) tx.Amount {
				return tx.NewIssuedAmount(mantissa, exponent, "USD", gw.Address)
			}
			jtx.RequireTxSuccess(t, env.Submit(trustset.TrustLine(bob, "USD", gw, "1000").QualityIn(1_200_000_000).Build()))
			jtx.RequireTxSuccess(t, env.Submit(trustset.TrustLine(mm, "USD", gw, "1000").Build()))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(PayIssued(gw, mm, usd(500, 0)).Build()))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreate(mm, tx.NewXRPAmount(jtx.XRP(100)), usd(100, 0)).Build()))
			env.Close()

			builder := PayIssued(alice, bob, usd(10, 0)).SendMax(tx.NewXRPAmount(jtx.XRP(20)))
			if test.explicit {
				builder = PayIssued(alice, bob, tx.NewIssuedAmount(10, 0, "USD", bob.Address)).
					SendMax(tx.NewXRPAmount(jtx.XRP(20))).
					Paths([][]txpayment.PathStep{{issuePath("USD", gw)}}).
					NoDirectRipple()
			}
			aliceXRP, aliceSeq := env.Balance(alice), env.Seq(alice)
			result := env.Submit(builder.Build())
			jtx.RequireTxSuccess(t, result)
			require.Equal(t, ter.TesSUCCESS, result.Metadata.TransactionResult)
			require.Equal(t, env.BaseFee(), result.Fee)
			env.Close()

			bobUSD, mmUSD := usd(10, 0), usd(490, 0)
			if test.explicit {
				bobUSD, mmUSD = usd(8_333_333_333_333_334, -15), usd(4_916_666_666_666_667, -13)
			}
			require.Zero(t, env.IOUBalance(bob, gw, "USD").Compare(bobUSD))
			require.Zero(t, env.IOUBalance(mm, gw, "USD").Compare(mmUSD))
			require.Equal(t, aliceXRP-test.aliceDrops-env.BaseFee(), env.Balance(alice))
			require.Equal(t, aliceSeq+1, env.Seq(alice))
		})
	}
}
