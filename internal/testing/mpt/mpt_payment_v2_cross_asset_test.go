package mpt_test

import (
	"math"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	offertest "github.com/LeJamon/go-xrpl/internal/testing/offer"
	paybuilder "github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	paymenttx "github.com/LeJamon/go-xrpl/internal/tx/payment"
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

func TestMPTOfferRemainderAboveFeeLimit(t *testing.T) {
	fee := uint16(10_000)
	f := newMPTPaymentFixture(t, true, mpt.TfMPTCanTransfer|mpt.TfMPTCanTrade, &fee)
	bid := func(amount int64) jtx.TxResult {
		return f.env.CreateOffer(f.other, tx.NewXRPAmount(100), f.token.MPTAmount(amount))
	}

	jtx.RequireTxClaimed(t, bid(math.MaxInt64), jtx.TecKILLED)
	offertest.RequireOfferCount(t, f.env, f.other, 0)

	const lot = 100_000_000_000_000_000
	f.token.Pay(f.issuer, f.holder, 2*lot)
	jtx.RequireTxSuccess(t, f.env.CreateOffer(f.holder, f.token.MPTAmount(lot), tx.NewXRPAmount(1)))
	f.env.Close()

	jtx.RequireTxSuccess(t, bid(math.MaxInt64))
	f.token.RequireMPTokenAmount(f.other, lot)
	offertest.RequireOfferCount(t, f.env, f.holder, 0)
	offertest.RequireOfferCount(t, f.env, f.other, 0)

	const largerLot = 10 * lot
	f.token.Pay(f.issuer, f.holder, 2*largerLot)
	jtx.RequireTxSuccess(t, f.env.CreateOffer(f.holder, f.token.MPTAmount(largerLot), tx.NewXRPAmount(10)))
	f.env.Close()
	jtx.RequireTxSuccess(t, bid(math.MaxInt64))
	f.token.RequireMPTokenAmount(f.other, lot+largerLot)
	offertest.RequireOfferCount(t, f.env, f.holder, 0)
	offertest.RequireOfferCount(t, f.env, f.other, 1)

	const largestBid = 8_384_883_669_867_978_006 // floor(MaxInt64 / 1.1)
	jtx.RequireTxClaimed(t, bid(largestBid+1), jtx.TecKILLED)
	jtx.RequireTxSuccess(t, bid(largestBid))
	offertest.RequireOfferCount(t, f.env, f.other, 2)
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
