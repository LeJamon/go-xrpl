package offer

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	paymentPkg "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/stretchr/testify/require"
)

// Transfer fee overflow on offers. rippled has no test for these cases; they
// follow the overflow handling in rippled BookStep.cpp (strand ranking around
// line 293, offer removal at 1034-1043) and OfferCreate.cpp (the fee-adjusted
// crossing threshold at 453-498).

type transferFeeOverflowConfig struct{ v2, fixed bool }

func (c transferFeeOverflowConfig) String() string {
	return fmt.Sprintf("MPTokensV2=%t/fixCleanup3_5_0=%t", c.v2, c.fixed)
}

var transferFeeOverflowConfigs = []transferFeeOverflowConfig{
	{v2: true, fixed: true},
	{fixed: true},
	{},
}

type transferFeeOverflowFixture struct {
	env           *jtx.TestEnv
	gw, eurGW     *jtx.Account
	maker, taker  *jtx.Account
	bob           *jtx.Account
	usdMax        tx.Amount
	eur           func(float64) tx.Amount
	usd           func(mantissa int64, exponent int) tx.Amount
	makerOfferSeq uint32
}

func newTransferFeeOverflowFixture(t *testing.T, c transferFeeOverflowConfig) *transferFeeOverflowFixture {
	t.Helper()
	env := jtx.NewTestEnv(t)
	for name, enabled := range map[string]bool{"MPTokensV2": c.v2, "fixCleanup3_5_0": c.fixed} {
		if enabled {
			env.EnableFeature(name)
		} else {
			env.DisableFeature(name)
		}
	}
	f := &transferFeeOverflowFixture{
		env:   env,
		gw:    jtx.NewAccount("gateway"),
		eurGW: jtx.NewAccount("eur_gateway"),
		maker: jtx.NewAccount("maker"),
		taker: jtx.NewAccount("taker"),
		bob:   jtx.NewAccount("bob"),
	}
	for _, account := range []*jtx.Account{f.gw, f.eurGW, f.maker, f.taker, f.bob} {
		env.FundAmount(account, uint64(jtx.XRP(10_000)))
	}
	env.Close()
	env.SetTransferRate(f.gw, 1_250_000_000)
	f.usdMax = jtx.IssuedCurrencyFromMantissa(f.gw, "USD", 9999999999999999, 80)
	f.usd = func(mantissa int64, exponent int) tx.Amount {
		return jtx.IssuedCurrencyFromMantissa(f.gw, "USD", mantissa, exponent)
	}
	f.eur = func(amount float64) tx.Amount { return jtx.EUR(f.eurGW, amount) }
	for _, account := range []*jtx.Account{f.maker, f.taker} {
		env.Trust(account, f.usdMax)
	}
	for _, account := range []*jtx.Account{f.maker, f.taker, f.bob} {
		env.Trust(account, f.eur(1_000))
	}
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(f.eurGW, f.maker, f.eur(100)).Build()))
	env.Close()
	return f
}

func (f *transferFeeOverflowFixture) makerOffer(t *testing.T, takerPays, takerGets tx.Amount) {
	t.Helper()
	f.makerOfferSeq = f.env.Seq(f.maker)
	jtx.RequireTxSuccess(t, f.env.Submit(OfferCreate(f.maker, takerPays, takerGets).Build()))
	f.env.Close()
}

func (f *transferFeeOverflowFixture) fundTaker(t *testing.T, amount tx.Amount) {
	t.Helper()
	jtx.RequireTxSuccess(t, f.env.Submit(payment.PayIssued(f.gw, f.taker, amount).Build()))
	f.env.Close()
}

func (f *transferFeeOverflowFixture) requireClaimed(t *testing.T, result jtx.TxResult, code string, xrpBefore uint64, seqBefore uint32) {
	t.Helper()
	jtx.RequireTxClaimed(t, result, code)
	require.Equal(t, f.env.BaseFee(), result.Fee)
	jtx.RequireBalance(t, f.env, f.taker, xrpBefore-f.env.BaseFee())
	jtx.RequireSequence(t, f.env, f.taker, seqBefore+1)
}

// The taker's grossed-up input and its fee-adjusted price both overflow, so
// the threshold is the taker's own price. The maker's offer at that price
// overflows when the transfer fee is applied to it and is removed.
func TestOfferCrossTransferFeeOverflowAtOwnPrice(t *testing.T) {
	for _, c := range transferFeeOverflowConfigs {
		t.Run(c.String(), func(t *testing.T) {
			f := newTransferFeeOverflowFixture(t, c)
			f.makerOffer(t, f.usdMax, f.eur(1))
			f.fundTaker(t, f.usd(1, 2))

			xrpBefore, seqBefore := f.env.Balance(f.taker), f.env.Seq(f.taker)
			result := f.env.Submit(OfferCreate(f.taker, f.eur(1), f.usdMax).Build())
			f.env.Close()

			if !c.fixed {
				f.requireClaimed(t, result, jtx.TecINTERNAL, xrpBefore, seqBefore)
				RequireOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
				RequireOfferCount(t, f.env, f.taker, 0)
				return
			}
			RequireNoOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
			RequireOfferCount(t, f.env, f.maker, 0)
			if c.v2 {
				f.requireClaimed(t, result, jtx.TecKILLED, xrpBefore, seqBefore)
				RequireOfferCount(t, f.env, f.taker, 0)
			} else {
				jtx.RequireTxSuccess(t, result)
				RequireIsOffer(t, f.env, f.taker, f.eur(1), f.usdMax)
			}
			jtx.RequireIOUBalance(t, f.env, f.taker, f.eurGW, "EUR", 0)
			jtx.RequireIOUBalance(t, f.env, f.maker, f.eurGW, "EUR", 100)
			jtx.RequireIOUBalance(t, f.env, f.taker, f.gw, "USD", 100)
		})
	}
}

// The taker's grossed-up input overflows but its fee-adjusted price fits, so
// it crosses an offer worse than its own price and within the fee.
func TestOfferCrossTransferFeeOverflowFeeAdjustedThreshold(t *testing.T) {
	for _, c := range transferFeeOverflowConfigs {
		t.Run(c.String(), func(t *testing.T) {
			f := newTransferFeeOverflowFixture(t, c)
			f.makerOffer(t, f.usd(1, 95), f.eur(1))
			f.fundTaker(t, f.usd(2, 95))

			xrpBefore, seqBefore := f.env.Balance(f.taker), f.env.Seq(f.taker)
			result := f.env.Submit(OfferCreate(f.taker, f.eur(10), f.usdMax).Build())
			f.env.Close()

			if !c.fixed {
				f.requireClaimed(t, result, jtx.TecINTERNAL, xrpBefore, seqBefore)
				RequireOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
				jtx.RequireIOUBalance(t, f.env, f.taker, f.eurGW, "EUR", 0)
				require.Zero(t, f.env.IOUBalance(f.taker, f.gw, "USD").Compare(f.usd(2, 95)))
				return
			}
			jtx.RequireTxSuccess(t, result)
			RequireNoOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
			jtx.RequireIOUBalance(t, f.env, f.taker, f.eurGW, "EUR", 1)
			jtx.RequireIOUBalance(t, f.env, f.maker, f.eurGW, "EUR", 99)
			require.Zero(t, f.env.IOUBalance(f.maker, f.gw, "USD").Compare(f.usd(1, 95)))
			require.Zero(t, f.env.IOUBalance(f.taker, f.gw, "USD").Compare(f.usd(75, 93)))
			if c.v2 {
				RequireOfferCount(t, f.env, f.taker, 0)
			} else {
				RequireOfferCount(t, f.env, f.taker, 1)
			}
		})
	}
}

// A passive offer whose price is not representable has a zero threshold,
// which admits no offer; incrementing it would admit every offer.
func TestOfferCrossPassiveUnrepresentablePrice(t *testing.T) {
	for _, c := range transferFeeOverflowConfigs {
		t.Run(c.String(), func(t *testing.T) {
			f := newTransferFeeOverflowFixture(t, c)
			f.makerOffer(t, f.usd(1, 0), f.eur(1))
			f.fundTaker(t, f.usd(1, 2))

			tinyEUR := jtx.IssuedCurrencyFromMantissa(f.eurGW, "EUR", 1, -20)
			result := f.env.Submit(OfferCreate(f.taker, tinyEUR, f.usd(1, 90)).Passive().Build())
			f.env.Close()

			if c.fixed {
				if c.v2 {
					jtx.RequireTxClaimed(t, result, jtx.TecKILLED)
					RequireOfferCount(t, f.env, f.taker, 0)
				} else {
					jtx.RequireTxSuccess(t, result)
					RequireOfferCount(t, f.env, f.taker, 1)
				}
				RequireOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
				jtx.RequireIOUBalance(t, f.env, f.taker, f.eurGW, "EUR", 0)
			} else {
				jtx.RequireTxSuccess(t, result)
				RequireOfferCount(t, f.env, f.taker, 0)
				require.Zero(t, f.env.IOUBalance(f.taker, f.eurGW, "EUR").Compare(tinyEUR))
			}
		})
	}
}

// A payment through a book whose input issuer charges a transfer fee walks
// into an offer whose grossed-up input overflows.
func TestPaymentTransferFeeOverflowSingleStrand(t *testing.T) {
	for _, c := range transferFeeOverflowConfigs {
		t.Run(c.String(), func(t *testing.T) {
			f := newTransferFeeOverflowFixture(t, c)
			f.makerOffer(t, f.usdMax, f.eur(1))
			f.fundTaker(t, f.usd(1, 2))

			xrpBefore, seqBefore := f.env.Balance(f.taker), f.env.Seq(f.taker)
			result := f.env.Submit(payment.PayIssued(f.taker, f.bob, f.eur(1)).
				Paths([][]paymentPkg.PathStep{{{Currency: "EUR", Issuer: f.eurGW.Address}}}).
				SendMax(f.usd(1, 2)).
				PartialPayment().
				Build())
			f.env.Close()

			expected := jtx.TecINTERNAL
			if c.fixed {
				expected = jtx.TecPATH_DRY
			}
			f.requireClaimed(t, result, expected, xrpBefore, seqBefore)
			RequireOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
			jtx.RequireIOUBalance(t, f.env, f.bob, f.eurGW, "EUR", 0)
			jtx.RequireIOUBalance(t, f.env, f.taker, f.gw, "USD", 100)
		})
	}
}

// With two strands, the one whose book tip overflows once the transfer fee is
// composed in is left out of the ranking and the other one delivers.
func TestPaymentTransferFeeOverflowUnrankedStrand(t *testing.T) {
	for _, c := range transferFeeOverflowConfigs {
		t.Run(c.String(), func(t *testing.T) {
			f := newTransferFeeOverflowFixture(t, c)
			f.makerOffer(t, f.usdMax, f.eur(1))
			f.fundTaker(t, f.usd(1, 2))
			bridge := jtx.NewAccount("bridge")
			f.env.FundAmount(bridge, uint64(jtx.XRP(10_000)))
			f.env.Close()
			f.env.Trust(bridge, f.usd(1, 3))
			f.env.Trust(bridge, f.eur(1_000))
			f.env.Close()
			jtx.RequireTxSuccess(t, f.env.Submit(payment.PayIssued(f.eurGW, bridge, f.eur(10)).Build()))
			jtx.RequireTxSuccess(t, f.env.Submit(OfferCreate(bridge, f.usd(1, 1), tx.NewXRPAmount(jtx.XRP(10))).Build()))
			jtx.RequireTxSuccess(t, f.env.Submit(OfferCreate(bridge, tx.NewXRPAmount(jtx.XRP(10)), f.eur(1)).Build()))
			f.env.Close()

			xrpBefore, seqBefore := f.env.Balance(f.taker), f.env.Seq(f.taker)
			result := f.env.Submit(payment.PayIssued(f.taker, f.bob, f.eur(1)).
				Paths([][]paymentPkg.PathStep{
					{{Currency: "EUR", Issuer: f.eurGW.Address}},
					{{Currency: "XRP"}, {Currency: "EUR", Issuer: f.eurGW.Address}},
				}).
				SendMax(f.usd(1, 2)).
				PartialPayment().
				Build())
			f.env.Close()

			RequireOfferInLedger(t, f.env, f.maker, f.makerOfferSeq)
			if !c.fixed {
				f.requireClaimed(t, result, jtx.TecINTERNAL, xrpBefore, seqBefore)
				jtx.RequireIOUBalance(t, f.env, f.bob, f.eurGW, "EUR", 0)
				return
			}
			jtx.RequireTxSuccess(t, result)
			jtx.RequireIOUBalance(t, f.env, f.bob, f.eurGW, "EUR", 1)
			jtx.RequireIOUBalance(t, f.env, f.taker, f.gw, "USD", 87.5)
		})
	}
}
