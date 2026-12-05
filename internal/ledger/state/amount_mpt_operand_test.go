package state

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	legacyContext     = NewNumberContext(MantissaScaleSmall, true)
	fixCleanupContext = NewNumberContext(MantissaScaleLarge330, true).WithFixCleanup3_5_0(true)
	mptokensV2Context = NewNumberContext(MantissaScaleLarge330, true).WithMPTokensV2(true)
)

const operandMPTID = "00000001AE123A8556F3CF91154711376AFB0F894F832B3D"

func operandMPT(value int64) Amount {
	return NewMPTAmountWithIssuanceID(value, "rIssuer", operandMPTID)
}

func operandUSD(mantissa int64, exponent int) Amount {
	return NewIssuedAmountFromValue(mantissa, exponent, "USD", "rIssuer")
}

func noIssue(mantissa int64, exponent int) Amount {
	return NewIssuedAmountFromValue(mantissa, exponent, "", "")
}

func requireUSD(t *testing.T, want, got Amount) {
	t.Helper()
	require.Equal(t, want.Mantissa(), got.Mantissa(), "mantissa of %s", got.Value())
	require.Equal(t, want.Exponent(), got.Exponent(), "exponent of %s", got.Value())
}

func TestMPTOperandIOUResultDoesNotWrapNegative(t *testing.T) {
	funds := operandMPT(480_000_000_000_000_000)
	rate := noIssue(2_000_000_000_000_000, -30)
	invRate := noIssue(5_000_000_000_000_000, -1)
	expected := operandUSD(960, 0)

	require.Negative(t, MulRoundStrictWithNumberContext(funds, rate, "USD", "rIssuer", legacyContext, false).Signum())
	require.Negative(t, MulRoundWithNumberContext(funds, rate, "USD", "rIssuer", legacyContext, false).Signum())
	require.Negative(t, DivRoundStrictWithNumberContext(funds, invRate, "USD", "rIssuer", legacyContext, false).Signum())

	for _, roundUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("roundUp=%v", roundUp), func(t *testing.T) {
			requireUSD(t, expected, MulRoundStrictWithNumberContext(funds, rate, "USD", "rIssuer", mptokensV2Context, roundUp))
			requireUSD(t, expected, MulRoundWithNumberContext(funds, rate, "USD", "rIssuer", mptokensV2Context, roundUp))
			requireUSD(t, expected, DivRoundStrictWithNumberContext(funds, invRate, "USD", "rIssuer", mptokensV2Context, roundUp))
			requireUSD(t, expected, DivRoundWithNumberContext(funds, invRate, "USD", "rIssuer", mptokensV2Context, roundUp))
		})
	}
}

func TestMPTOperandNonMPTResultRounding(t *testing.T) {
	bigMPT := operandMPT(5_000_000_000_000_000_000)
	milli := noIssue(1_000_000_000_000_000, -18)
	kilo := noIssue(1_000_000_000_000_000, -12)
	tenMicro := noIssue(1_000_000_000_000_000, -20)
	usdResult := operandUSD(5_000_000_000_000_000, 0)

	require.Panics(t, func() { MulRoundWithNumberContext(bigMPT, milli, "USD", "rIssuer", legacyContext, true) })
	require.Panics(t, func() { MulRoundNativeWithNumberContext(bigMPT, tenMicro, legacyContext, true) })
	require.Panics(t, func() { DivRoundWithNumberContext(bigMPT, kilo, "USD", "rIssuer", legacyContext, true) })
	require.Panics(t, func() { DivRoundStrictWithNumberContext(bigMPT, kilo, "USD", "rIssuer", legacyContext, false) })

	require.Panics(t, func() { MulRoundWithNumberContext(bigMPT, milli, "USD", "rIssuer", fixCleanupContext, true) })
	require.Panics(t, func() { MulRoundNativeWithNumberContext(bigMPT, tenMicro, fixCleanupContext, true) })
	requireUSD(t, usdResult, DivRoundWithNumberContext(bigMPT, kilo, "USD", "rIssuer", fixCleanupContext, true))
	requireUSD(t, usdResult, DivRoundStrictWithNumberContext(bigMPT, kilo, "USD", "rIssuer", fixCleanupContext, false))

	requireUSD(t, usdResult, MulRoundWithNumberContext(bigMPT, milli, "USD", "rIssuer", mptokensV2Context, true))
	requireUSD(t, usdResult, MulRoundWithNumberContext(bigMPT, milli, "USD", "rIssuer", mptokensV2Context, false))
	require.Equal(t, int64(50_000_000_000_000), MulRoundNativeWithNumberContext(bigMPT, tenMicro, mptokensV2Context, true))
	requireUSD(t, usdResult, DivRoundWithNumberContext(bigMPT, kilo, "USD", "rIssuer", mptokensV2Context, true))
	requireUSD(t, usdResult, DivRoundStrictWithNumberContext(bigMPT, kilo, "USD", "rIssuer", mptokensV2Context, false))
}

func TestMPTGetRateWithLargeIntegralNumerator(t *testing.T) {
	dust := operandUSD(1_000_000_000_000_000, -22)
	largeMPT := operandMPT(184_467_440_737_095_516)
	one := operandUSD(1_000_000_000_000_000, -15)
	hugeMPT := operandMPT(5_000_000_000_000_000_000)
	tiny := operandUSD(MinMantissa, MinExponent)
	hugeXRP := NewXRPAmountFromInt(95_000_000_000_000_000)
	e18MPT := operandMPT(1_000_000_000_000_000_000)

	type rate struct {
		mantissa uint64
		exponent int
	}
	decode := func(quality uint64) rate {
		return rate{mantissa: quality & (1<<56 - 1), exponent: int(quality>>56) - 100}
	}

	require.Equal(t, rate{1_100_000_000_000_000, -9}, decode(GetRateWithNumberContext(dust, largeMPT, legacyContext)))
	require.Zero(t, GetRateWithNumberContext(one, hugeMPT, legacyContext))
	require.Zero(t, GetRateWithNumberContext(tiny, hugeMPT, legacyContext))
	legacyXRP := GetRateWithNumberContext(one, hugeXRP, legacyContext)
	require.NotZero(t, legacyXRP)
	require.NotEqual(t, rate{9_500_000_000_000_000, 1}, decode(legacyXRP))
	require.Zero(t, GetRateWithNumberContext(one, hugeMPT, fixCleanupContext))
	require.Equal(t, legacyXRP, GetRateWithNumberContext(one, hugeXRP, fixCleanupContext))

	require.Equal(t, rate{1_844_674_407_370_955, 9}, decode(GetRateWithNumberContext(dust, largeMPT, mptokensV2Context)))
	require.Equal(t, rate{5_000_000_000_000_000, 3}, decode(GetRateWithNumberContext(one, hugeMPT, mptokensV2Context)))
	require.Zero(t, GetRateWithNumberContext(tiny, hugeMPT, mptokensV2Context))
	require.Equal(t, rate{9_500_000_000_000_000, 1}, decode(GetRateWithNumberContext(one, hugeXRP, mptokensV2Context)))

	require.False(t, DivideNoIssueWithNumberContext(largeMPT, dust, mptokensV2Context).IsNegative())
	quotient := DivideNoIssueWithNumberContext(operandUSD(9_000_000_000_000_000, 0), e18MPT, mptokensV2Context)
	require.Equal(t, int64(9_000_000_000_000_000), quotient.Mantissa())
	require.Equal(t, -18, quotient.Exponent())
}

func TestMPTOperandRoundUpBelowSmallestIOU(t *testing.T) {
	oneMPT := operandMPT(1)
	huge := noIssue(MinMantissa, MaxExponent)
	smallest := operandUSD(MinMantissa, MinExponent)

	requireUSD(t, smallest, DivRoundWithNumberContext(oneMPT, huge, "USD", "rIssuer", legacyContext, true))
	requireUSD(t, smallest, DivRoundWithNumberContext(oneMPT, huge, "USD", "rIssuer", mptokensV2Context, true))
	requireUSD(t, smallest, DivRoundStrictWithNumberContext(oneMPT, huge, "USD", "rIssuer", mptokensV2Context, true))
}
