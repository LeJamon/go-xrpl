package mpt_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	offertest "github.com/LeJamon/go-xrpl/internal/testing/offer"
	paybuilder "github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	paymenttx "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/stretchr/testify/require"
)

func newMPTCrossAssetFixture(t *testing.T) mptPaymentFixture {
	return newMPTPaymentFixture(
		t,
		true,
		mpt.TfMPTCanTransfer|mpt.TfMPTCanTrade,
		nil,
	)
}

func mptPath(id string) [][]paymenttx.PathStep {
	return [][]paymenttx.PathStep{{{MPTIssuanceID: id}}}
}

func TestMPTPathFindRanksPathsWithinSendMax(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("MPTokensV1")
	env.EnableFeature("MPTokensV2")
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	gateway := jtx.NewAccount("gateway")
	markets := []struct {
		maker    *jtx.Account
		currency string
		xrp      int64
		tokens   int64
	}{
		{jtx.NewAccount("charlie"), "AUD", 1_000, 500},
		{jtx.NewAccount("dave"), "EUR", 1_000, 500},
		{jtx.NewAccount("eve"), "GBP", 1_000, 500},
		{jtx.NewAccount("frank"), "JPY", 50, 75},
	}
	holders := make([]*jtx.Account, 1+len(markets))
	holders[0] = bob
	for i, market := range markets {
		holders[i+1] = market.maker
	}
	env.FundAmount(alice, uint64(jtx.XRP(10_000)))
	token := mpt.NewMPTTester(t, env, gateway, mpt.MPTInit{Holders: holders})
	env.Close()
	token.Create(mpt.CreateOpts{Flags: mpt.TfMPTCanTrade | mpt.TfMPTCanTransfer})
	for _, holder := range holders {
		token.Authorize(mpt.AuthorizeOpts{Account: holder})
	}
	for _, market := range markets {
		token.Pay(gateway, market.maker, market.tokens)
	}
	env.Close()
	for _, market := range markets {
		xrp := tx.NewXRPAmount(jtx.XRP(market.xrp))
		iou := tx.NewIssuedAmount(market.xrp, 0, market.currency, market.maker.Address)
		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(market.maker, xrp, iou).Build()))
		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(market.maker, iou, token.MPTAmount(market.tokens)).Build()))
	}
	env.Close()

	budget := tx.NewXRPAmount(jtx.XRP(100))
	request := pathfinder.NewPathRequest(alice.ID, bob.ID, token.MPTAmount(-1), &budget, nil, true)
	request.SetSearchLevel(7)
	alternatives := request.Execute(env.Ledger()).Alternatives
	require.Len(t, alternatives, 1)
	require.Equal(t, budget.Drops(), alternatives[0].SourceAmount.Drops())
	require.Equal(t, token.IssuanceID(), alternatives[0].DestinationAmount.MPTIssuanceID())
	require.Equal(t, "100", alternatives[0].DestinationAmount.Value())
}

func TestMPTPaymentV2CrossAssetSuccess(t *testing.T) {
	t.Run("XRP to MPT", func(t *testing.T) {
		fixture := newMPTCrossAssetFixture(t)
		mptAmount := fixture.token.MPTAmount(100)
		xrpAmount := tx.NewXRPAmount(jtx.XRP(100))
		fixture.token.Pay(fixture.issuer, fixture.holder, 100)
		jtx.RequireTxSuccess(t, fixture.env.CreatePassiveOffer(fixture.holder, mptAmount, xrpAmount))
		holderXRP := fixture.env.Balance(fixture.holder)

		result := fixture.env.Submit(
			paybuilder.PayIssued(fixture.issuer, fixture.other, mptAmount).
				SendMax(xrpAmount).
				Paths(mptPath(fixture.token.IssuanceID())).
				NoDirectRipple().
				Build(),
		)

		jtx.RequireTxSuccess(t, result)
		fixture.token.RequireMPTokenAmount(fixture.holder, 0)
		fixture.token.RequireMPTokenAmount(fixture.other, 100)
		jtx.RequireBalance(t, fixture.env, fixture.holder, holderXRP+uint64(jtx.XRP(100)))
		offertest.RequireOfferCount(t, fixture.env, fixture.holder, 0)
	})

	t.Run("MPT to XRP", func(t *testing.T) {
		fixture := newMPTCrossAssetFixture(t)
		recipient := jtx.NewAccount("recipient")
		fixture.env.Fund(recipient)
		mptAmount := fixture.token.MPTAmount(100)
		xrpAmount := tx.NewXRPAmount(jtx.XRP(100))
		fixture.token.Pay(fixture.issuer, fixture.other, 100)
		jtx.RequireTxSuccess(t, fixture.env.CreatePassiveOffer(fixture.holder, xrpAmount, mptAmount))
		recipientXRP := fixture.env.Balance(recipient)

		result := fixture.env.Submit(
			paybuilder.Pay(fixture.other, recipient, uint64(jtx.XRP(100))).
				SendMax(mptAmount).
				PathsXRP().
				NoDirectRipple().
				Build(),
		)

		jtx.RequireTxSuccess(t, result)
		fixture.token.RequireMPTokenAmount(fixture.other, 0)
		fixture.token.RequireMPTokenAmount(fixture.holder, 100)
		jtx.RequireBalance(t, fixture.env, recipient, recipientXRP+uint64(jtx.XRP(100)))
		offertest.RequireOfferCount(t, fixture.env, fixture.holder, 0)
	})

	t.Run("IOU to MPT", func(t *testing.T) {
		fixture := newMPTCrossAssetFixture(t)
		mptAmount := fixture.token.MPTAmount(100)
		usdAmount := tx.NewIssuedAmountFromFloat64(100, "USD", fixture.issuer.Address)
		fixture.env.Trust(
			fixture.holder,
			tx.NewIssuedAmountFromFloat64(1_000, "USD", fixture.issuer.Address),
		)
		fixture.token.Pay(fixture.issuer, fixture.holder, 100)
		jtx.RequireTxSuccess(t, fixture.env.CreatePassiveOffer(fixture.holder, mptAmount, usdAmount))

		result := fixture.env.Submit(
			paybuilder.PayIssued(fixture.issuer, fixture.other, mptAmount).
				SendMax(usdAmount).
				Paths(mptPath(fixture.token.IssuanceID())).
				NoDirectRipple().
				Build(),
		)

		jtx.RequireTxSuccess(t, result)
		fixture.token.RequireMPTokenAmount(fixture.holder, 0)
		fixture.token.RequireMPTokenAmount(fixture.other, 100)
		jtx.RequireIOUBalance(t, fixture.env, fixture.holder, fixture.issuer, "USD", 100)
		offertest.RequireOfferCount(t, fixture.env, fixture.holder, 0)
	})

	t.Run("MPT to IOU", func(t *testing.T) {
		fixture := newMPTCrossAssetFixture(t)
		recipient := jtx.NewAccount("recipient")
		fixture.env.Fund(recipient)
		mptAmount := fixture.token.MPTAmount(100)
		usdAmount := tx.NewIssuedAmountFromFloat64(100, "USD", fixture.issuer.Address)
		usdLimit := tx.NewIssuedAmountFromFloat64(1_000, "USD", fixture.issuer.Address)
		fixture.env.Trust(fixture.holder, usdLimit)
		fixture.env.Trust(recipient, usdLimit)
		fixture.env.PayIOU(fixture.issuer, fixture.holder, fixture.issuer, "USD", 100)
		fixture.token.Pay(fixture.issuer, fixture.other, 100)
		jtx.RequireTxSuccess(t, fixture.env.CreatePassiveOffer(fixture.holder, usdAmount, mptAmount))

		result := fixture.env.Submit(
			paybuilder.PayIssued(fixture.other, recipient, usdAmount).
				SendMax(mptAmount).
				PathsCurrency("USD", fixture.issuer).
				NoDirectRipple().
				Build(),
		)

		jtx.RequireTxSuccess(t, result)
		fixture.token.RequireMPTokenAmount(fixture.other, 0)
		fixture.token.RequireMPTokenAmount(fixture.holder, 100)
		jtx.RequireIOUBalance(t, fixture.env, fixture.holder, fixture.issuer, "USD", 0)
		jtx.RequireIOUBalance(t, fixture.env, recipient, fixture.issuer, "USD", 100)
		offertest.RequireOfferCount(t, fixture.env, fixture.holder, 0)
	})

	t.Run("MPT to different MPT", func(t *testing.T) {
		fixture := newMPTCrossAssetFixture(t)
		recipient := jtx.NewAccount("recipient")
		fixture.env.Fund(recipient)
		otherToken := mpt.NewMPTTester(t, fixture.env, fixture.issuer, mpt.MPTInit{
			Holders: []*jtx.Account{fixture.holder, recipient},
		})
		otherToken.Create(mpt.CreateOpts{
			Flags: mpt.TfMPTCanTransfer | mpt.TfMPTCanTrade,
		})
		otherToken.Authorize(mpt.AuthorizeOpts{Account: fixture.holder})
		otherToken.Authorize(mpt.AuthorizeOpts{Account: recipient})

		input := fixture.token.MPTAmount(100)
		output := otherToken.MPTAmount(100)
		fixture.token.Pay(fixture.issuer, fixture.other, 100)
		otherToken.Pay(fixture.issuer, fixture.holder, 100)
		jtx.RequireTxSuccess(t, fixture.env.CreatePassiveOffer(fixture.holder, output, input))

		result := fixture.env.Submit(
			paybuilder.PayIssued(fixture.other, recipient, output).
				SendMax(input).
				Paths(mptPath(otherToken.IssuanceID())).
				NoDirectRipple().
				Build(),
		)

		jtx.RequireTxSuccess(t, result)
		fixture.token.RequireMPTokenAmount(fixture.other, 0)
		fixture.token.RequireMPTokenAmount(fixture.holder, 100)
		otherToken.RequireMPTokenAmount(fixture.holder, 0)
		otherToken.RequireMPTokenAmount(recipient, 100)
		offertest.RequireOfferCount(t, fixture.env, fixture.holder, 0)
	})
}
