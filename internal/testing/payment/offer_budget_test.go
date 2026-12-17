package payment

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestPaymentOfferBudgetCountsUnfundedOffersOnStepRerun(t *testing.T) {
	env := jtx.NewTestEnv(t)
	gw := jtx.NewAccount("gw")
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	unfunded := jtx.NewAccount("unfunded")
	funded := jtx.NewAccount("funded")
	env.FundAmount(gw, uint64(jtx.XRP(10_000)))
	env.FundAmount(alice, uint64(jtx.XRP(100_000)))
	env.FundAmount(bob, uint64(jtx.XRP(10_000)))
	env.FundAmount(unfunded, uint64(jtx.XRP(100_000)))
	env.FundAmount(funded, uint64(jtx.XRP(100_000)))
	env.Close()
	usd := func(mantissa int64, exponent int) tx.Amount {
		return tx.NewIssuedAmount(mantissa, exponent, "USD", gw.Address)
	}
	for _, account := range []*jtx.Account{bob, unfunded, funded} {
		jtx.RequireTxSuccess(t, env.Submit(trustset.TrustLine(account, "USD", gw, "100000").Build()))
	}
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(PayIssued(gw, unfunded, usd(1000, 0)).Build()))
	jtx.RequireTxSuccess(t, env.Submit(PayIssued(gw, funded, usd(1000, 0)).Build()))
	env.Close()
	for i := range 700 {
		jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreate(unfunded, tx.NewXRPAmount(1_000_000), usd(1, 0)).Build()))
		if i%200 == 199 {
			env.Close()
		}
	}
	for i := range 800 {
		jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreate(funded, tx.NewXRPAmount(int64(1_000_000+i*1_000)), usd(1, 0)).Build()))
		if i%200 == 199 {
			env.Close()
		}
	}
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(PayIssued(unfunded, gw, usd(1000, 0)).Build()))
	env.Close()

	aliceXRP, aliceSeq := env.Balance(alice), env.Seq(alice)
	result := env.Submit(PayIssued(alice, bob, usd(1000, 0)).
		SendMax(tx.NewXRPAmount(jtx.XRP(5_000))).
		PartialPayment().
		Build())
	jtx.RequireTxSuccess(t, result)
	require.Equal(t, ter.TesSUCCESS, result.Metadata.TransactionResult)
	require.Equal(t, env.BaseFee(), result.Fee)
	env.Close()

	require.Zero(t, env.IOUBalance(bob, gw, "USD").Compare(usd(400, 0)))
	require.Zero(t, env.IOUBalance(funded, gw, "USD").Compare(usd(600, 0)))
	require.Equal(t, aliceXRP-479_800_000-env.BaseFee(), env.Balance(alice))
	require.Equal(t, aliceSeq+1, env.Seq(alice))
	jtx.RequireOffers(t, env, unfunded, 0)
	jtx.RequireOffers(t, env, funded, 400)
}
