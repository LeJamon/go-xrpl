package payment_test

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	offertest "github.com/LeJamon/go-xrpl/internal/testing/offer"
	paytest "github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	paymenttx "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/stretchr/testify/require"
)

// Reference: rippled FlowMPT_test.cpp testStepInputSumOverflow
func TestBookStepInputSumOverflowFailsStrand(t *testing.T) {
	for _, features := range []struct{ v2, fixed bool }{
		{v2: true, fixed: true},
		{fixed: true},
		{},
	} {
		t.Run(fmt.Sprintf("MPTokensV2=%t/fixCleanup3_5_0=%t", features.v2, features.fixed), func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			for name, enabled := range map[string]bool{"MPTokensV2": features.v2, "fixCleanup3_5_0": features.fixed} {
				if enabled {
					env.EnableFeature(name)
				} else {
					env.DisableFeature(name)
				}
			}

			gw := jtx.NewAccount("gateway")
			eurGW := jtx.NewAccount("eur_gateway")
			maker1 := jtx.NewAccount("maker1")
			maker2 := jtx.NewAccount("maker2")
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			smallMakers := make([]*jtx.Account, 0, 8)
			for i := range 8 {
				smallMakers = append(smallMakers, jtx.NewAccount(fmt.Sprintf("small%d", i)))
			}
			for _, account := range append([]*jtx.Account{gw, eurGW, maker1, maker2, alice, bob}, smallMakers...) {
				env.FundAmount(account, uint64(jtx.XRP(10_000)))
			}
			env.Close()

			usdMax := jtx.IssuedCurrencyFromMantissa(gw, "USD", 9999999999999999, 80)
			usdBig := jtx.IssuedCurrencyFromMantissa(gw, "USD", 6, 95)
			usdSmall := jtx.IssuedCurrencyFromMantissa(gw, "USD", 3, 94)
			eur := func(amount float64) tx.Amount { return jtx.EUR(eurGW, amount) }

			for _, account := range []*jtx.Account{maker1, maker2, alice} {
				env.Trust(account, usdMax)
			}
			for _, account := range []*jtx.Account{maker1, maker2, bob} {
				env.Trust(account, eur(1_000))
			}
			for _, maker := range smallMakers {
				env.Trust(maker, usdMax)
				env.Trust(maker, eur(1_000))
			}
			env.Close()

			jtx.RequireTxSuccess(t, env.Submit(paytest.PayIssued(gw, alice, usdMax).Build()))
			jtx.RequireTxSuccess(t, env.Submit(paytest.PayIssued(eurGW, maker1, eur(100)).Build()))
			jtx.RequireTxSuccess(t, env.Submit(paytest.PayIssued(eurGW, maker2, eur(100)).Build()))
			jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(maker1, usdBig, eur(100)).Build()))
			jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(maker2, usdBig, eur(100)).Build()))
			for _, maker := range smallMakers {
				jtx.RequireTxSuccess(t, env.Submit(paytest.PayIssued(eurGW, maker, eur(5)).Build()))
				jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(maker, usdSmall, eur(5)).Build()))
			}
			env.Close()

			aliceXRP := env.Balance(alice)
			aliceSeq := env.Seq(alice)
			result := env.Submit(paytest.PayIssued(alice, bob, eur(1_000)).
				Paths([][]paymenttx.PathStep{{{Currency: "EUR", Issuer: eurGW.Address}}}).
				SendMax(usdMax).
				PartialPayment().
				Build())
			expected := jtx.TecINTERNAL
			if features.fixed {
				expected = jtx.TecPATH_DRY
			}
			jtx.RequireTxClaimed(t, result, expected)
			require.Equal(t, env.BaseFee(), result.Fee)
			jtx.RequireBalance(t, env, alice, aliceXRP-env.BaseFee())
			jtx.RequireSequence(t, env, alice, aliceSeq+1)
			env.Close()

			jtx.RequireIOUBalance(t, env, bob, eurGW, "EUR", 0)
			require.Zero(t, env.IOUBalance(alice, gw, "USD").Compare(usdMax))
			jtx.RequireIOUBalance(t, env, maker1, eurGW, "EUR", 100)
			jtx.RequireIOUBalance(t, env, maker2, eurGW, "EUR", 100)
			offertest.RequireIsOffer(t, env, maker1, usdBig, eur(100))
			offertest.RequireIsOffer(t, env, maker2, usdBig, eur(100))
			for _, maker := range smallMakers {
				jtx.RequireIOUBalance(t, env, maker, eurGW, "EUR", 5)
				offertest.RequireIsOffer(t, env, maker, usdSmall, eur(5))
			}
		})
	}
}
