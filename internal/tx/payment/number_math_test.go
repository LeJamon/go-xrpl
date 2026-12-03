package payment

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
)

func TestPaymentNumberMathUsesRulesScale(t *testing.T) {
	legacyRules := amendment.NewRules([][32]byte{amendment.FeatureSingleAssetVault})
	fixedRules := amendment.NewRules([][32]byte{
		amendment.FeatureSingleAssetVault,
		amendment.FeatureFixCleanup3_2_0,
	})

	require.Equal(t, state.MantissaScaleLargeLegacy, numberMathForRules(legacyRules).ctx.Scale())
	require.Equal(t, state.MantissaScaleLarge320, numberMathForRules(fixedRules).ctx.Scale())
	require.Equal(t, state.MantissaScaleSmall, numberMathForRules(amendment.EmptyRules()).ctx.Scale())
}

func TestSolveQuadraticEqRetainsRulesScale(t *testing.T) {
	small := legacyNumberMath()
	large := numberMath{ctx: state.NewNumberContext(state.MantissaScaleLarge, true)}

	coefficients := func(m numberMath) (state.XRPLNumber, state.XRPLNumber, state.XRPLNumber) {
		three := m.int(3)
		return m.int(2).Div(three), m.int(1).Div(three), m.int(-1).Div(three)
	}

	a, b, c := coefficients(small)
	smallRoot := solveQuadraticEq(small, a, b, c)
	a, b, c = coefficients(large)
	largeRoot := solveQuadraticEq(large, a, b, c)

	require.Equal(t, state.MantissaScaleSmall, smallRoot.MantissaScale())
	require.Equal(t, state.MantissaScaleLarge, largeRoot.MantissaScale())
	require.Equal(t, "0.5000000000000002", smallRoot.String())
	require.Equal(t, "0.5000000000000000002", largeRoot.String())
	require.False(t, smallRoot.Equal(largeRoot))
}

func TestAMMQualityFunctionKeepsNumberContext(t *testing.T) {
	m := numberMath{ctx: state.NewNumberContext(state.MantissaScaleLarge, true)}
	poolGets := state.NewXRPAmountFromInt(10_000_000)
	poolPays := tx.NewIssuedAmount(10_000_000_000_000_00, -11, "USD", "issuer")

	qf := newAMMQualityFunction(m, poolGets, poolPays, 0)
	require.NotNil(t, qf)
	require.Equal(t, state.MantissaScaleLarge, qf.math.ctx.Scale())
	require.Equal(t, state.MantissaScaleLarge, qf.m.MantissaScale())
	require.Equal(t, state.MantissaScaleLarge, qf.b.MantissaScale())
}

func TestSwapAssetOutHoldsIOUPoolDifferenceAtAmountPrecision(t *testing.T) {
	poolIn := tx.NewIssuedAmount(1_880_051_756_854_046, -11, "EUR", "issuer")
	poolOut := tx.NewIssuedAmount(1_998_385_446_589_576, -11, "USD", "issuer")

	tests := []struct {
		name         string
		scale        state.MantissaScale
		preFix       bool
		outMantissa  int64
		wantMantissa int64
	}{
		{name: "Small", scale: state.MantissaScaleSmall, outMantissa: 7_887_908_752_435_770, wantMantissa: 7_431_116_083_612_777},
		{name: "Large", scale: state.MantissaScaleLarge, outMantissa: 7_887_908_752_435_770, wantMantissa: 7_431_116_083_607_692},
		{name: "Large/DifferenceRoundedDown", scale: state.MantissaScaleLarge, outMantissa: 7_887_908_752_431_770, wantMantissa: 7_431_116_083_607_692},
		{name: "PreFixAMMv1_1/Small", scale: state.MantissaScaleSmall, preFix: true, outMantissa: 7_887_908_752_435_770, wantMantissa: 7_431_116_083_612_777},
		{name: "PreFixAMMv1_1/Small/DifferenceRoundedUp", scale: state.MantissaScaleSmall, preFix: true, outMantissa: 7_887_908_752_431_770, wantMantissa: 7_431_116_083_602_767},
		{name: "PreFixAMMv1_1/Large", scale: state.MantissaScaleLarge, preFix: true, outMantissa: 7_887_908_752_435_770, wantMantissa: 7_431_116_083_607_682},
		{name: "PreFixAMMv1_1/Large/DifferenceRoundedUp", scale: state.MantissaScaleLarge, preFix: true, outMantissa: 7_887_908_752_431_770, wantMantissa: 7_431_116_083_598_262},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := numberMath{ctx: state.NewNumberContext(test.scale, true)}
			assetOut := tx.NewIssuedAmount(test.outMantissa, -15, "USD", "issuer")

			got := swapAssetOut(m, poolIn, poolOut, assetOut, 99, !test.preFix)
			require.Equal(t, tx.NewIssuedAmount(test.wantMantissa, -15, "EUR", "issuer").Value(), got.Value())
			require.Equal(t, "EUR", got.Currency)
			if test.scale == state.MantissaScaleSmall {
				require.Equal(t, got, SwapAssetOut(poolIn, poolOut, assetOut, 99, !test.preFix))
			}
		})
	}
}

func TestReduceOfferConvertsAmountTowardsZero(t *testing.T) {
	tests := []struct {
		name      string
		scale     state.MantissaScale
		wantDrops int64
	}{
		{name: "Small", scale: state.MantissaScaleSmall, wantDrops: 12_344_444_333_344_430},
		{name: "Large", scale: state.MantissaScaleLarge, wantDrops: 12_344_444_333_344_443},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := numberMath{ctx: state.NewNumberContext(test.scale, true)}
			got := reduceOffer(m, state.NewXRPAmountFromInt(12_345_678_901_234_567))
			require.Equal(t, test.wantDrops, got.Drops())
		})
	}
}

func TestAMMMaxOfferKeepsWideXRPInputUntilLimited(t *testing.T) {
	poolIn := tx.NewXRPAmount(2_000_000_000_000_000)
	poolOut := tx.NewIssuedAmount(100, 0, "USD", "issuer")
	for _, fixed := range []bool{false, true} {
		liq := &AMMLiquidity{
			ammContext: NewAMMContext([20]byte{}, false, numberMathForRules(amendment.EmptyRules()).ctx),
			fixAMMv1_1: fixed,
		}
		offer := liq.safeMaxOffer(poolIn, poolOut)
		require.NotNil(t, offer)
		require.Equal(t, int64(198_000_000_000_000_000), offer.AmountIn().Drops())
		require.Equal(t, "99", offer.AmountOut().Value())
	}
}

func TestAMMSwapDenominatorBoundaries(t *testing.T) {
	m := numberMathForRules(amendment.EmptyRules())
	xrp := tx.NewXRPAmount(100)
	usd := tx.NewIssuedAmount(100, 0, "USD", "issuer")
	more := tx.NewIssuedAmount(101, 0, "USD", "issuer")
	for _, out := range []tx.Amount{usd, more} {
		require.Equal(t, int64(state.MaxNativeDrops), swapAssetOut(m, xrp, usd, out, 0, true).Drops())
	}
	require.PanicsWithValue(t, "XRPLNumber: divide by zero", func() {
		swapAssetOut(m, xrp, usd, usd, 0, false)
	})
	require.Equal(t, int64(-10_100), swapAssetOut(m, xrp, usd, more, 0, false).Drops())

	zero := tx.NewXRPAmount(0)
	require.True(t, swapAssetIn(m, zero, usd, zero, 0, true).IsZero())
	require.PanicsWithValue(t, "XRPLNumber: divide by zero", func() {
		swapAssetIn(m, zero, usd, zero, 0, false)
	})

	minIOU := tx.NewIssuedAmount(1_000_000_000_000_000, -96, "USD", "issuer")
	poolOut := tx.NewIssuedAmount(1_000_000_000_000_001, -96, "USD", "issuer")
	require.Equal(t, int64(state.MaxNativeDrops), swapAssetOut(m, xrp, poolOut, minIOU, 0, true).Drops())
	require.PanicsWithValue(t, "XRPLNumber: divide by zero", func() {
		swapAssetOut(m, xrp, poolOut, minIOU, 0, false)
	})
}

func TestAMMSwapsWithWideIntegralInput(t *testing.T) {
	const units = int64(10_000_000_000_000_009)
	poolOut := tx.NewIssuedAmount(1_000_000_000_000_000, 0, "USD", "issuer")
	half := tx.NewIssuedAmount(500_000_000_000_000, 0, "USD", "issuer")
	for _, test := range []struct {
		name        string
		scale       state.MantissaScale
		fixed       bool
		wantOut     tx.Amount
		wantInUnits int64
	}{
		{"Small", state.MantissaScaleSmall, true, tx.NewIssuedAmount(4_999_999_999_999_995, -1, "USD", "issuer"), units + 1},
		{"Small/PreFix", state.MantissaScaleSmall, false, half, units + 1},
		{"Large", state.MantissaScaleLarge, true, half, units},
		{"Large/PreFix", state.MantissaScaleLarge, false, half, units},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := numberMath{ctx: state.NewNumberContext(test.scale, true)}
			for _, poolIn := range []tx.Amount{
				tx.NewXRPAmount(units),
				state.NewMPTAmountWithIssuanceID(units, "issuer", ammMPTID),
			} {
				out := swapAssetIn(m, poolIn, poolOut, poolIn, 0, test.fixed)
				require.Equal(t, test.wantOut, out)
				in := swapAssetOut(m, poolIn, poolOut, half, 0, test.fixed)
				require.Equal(t, strconv.FormatInt(test.wantInUnits, 10), in.Value())
				require.Equal(t, poolIn.IsNative(), in.IsNative())
				require.Equal(t, poolIn.MPTIssuanceID(), in.MPTIssuanceID())
			}
		})
	}
}
