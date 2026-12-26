package state

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRoundToAsset_Integral(t *testing.T) {
	t.Parallel()
	// A fractional drops value rounds to the nearest whole unit.
	require.Equal(t,
		NewXRPLNumberScaled(8, 0, MantissaScaleLarge, RoundToNearest),
		NewXRPLNumberScaled(75, -1, MantissaScaleLarge, RoundToNearest).RoundToAsset(true)) // 7.5 -> 8 (ties to even)
	require.Equal(t,
		NewXRPLNumberScaled(2, 0, MantissaScaleLarge, RoundToNearest),
		NewXRPLNumberScaled(25, -1, MantissaScaleLarge, RoundToNearest).RoundToAsset(true)) // 2.5 -> 2 (ties to even)

	// A large int64 value is preserved exactly at the large scale.
	maxUnits := NewXRPLNumberScaled(math.MaxInt64, 0, MantissaScaleLarge, RoundToNearest)
	require.Equal(t, int64(math.MaxInt64), maxUnits.RoundToAsset(true).ToInt64WithMode(RoundToNearest))

	// A sub-unit value rounds to zero (would drop a soeDEFAULT field).
	require.True(t, NewXRPLNumberScaled(4, -1, MantissaScaleLarge, RoundToNearest).RoundToAsset(true).IsZero()) // 0.4 -> 0
}

func TestRoundToAsset_IOU(t *testing.T) {
	t.Parallel()
	// An IOU value keeps its magnitude, reduced to 16 significant digits. The
	// result is re-expressed at the Number's (large) scale, so compare by value.
	v := NewXRPLNumberScaled(12345678901234567, -3, MantissaScaleLarge, RoundToNearest) // 17 sig digits
	got := v.RoundToAsset(false)
	want := NewXRPLNumberScaled(1234567890123457, -2, MantissaScaleLarge, RoundToNearest) // 16 sig digits, rounded
	require.True(t, got.Equal(want), "got %s want %s", got, want)
	require.False(t, got.Equal(v), "precision should have been reduced")

	// Zero stays zero.
	require.True(t, NewXRPLNumberScaled(0, 0, MantissaScaleLarge, RoundToNearest).RoundToAsset(false).IsZero())

	// Values outside the IOU exponent range follow STAmount canonicalization.
	require.True(t, NewXRPLNumberScaled(1, -82, MantissaScaleLarge, RoundToNearest).RoundToAsset(false).IsZero())
	require.Panics(t, func() {
		NewXRPLNumberScaled(1, 96, MantissaScaleLarge, RoundToNearest).RoundToAsset(false)
	})
}

func TestRoundToDrops(t *testing.T) {
	t.Parallel()
	drops := func(mantissa int64, exponent int) XRPLNumber {
		return NewXRPLNumberScaled(mantissa, exponent, MantissaScaleLarge, RoundToNearest)
	}
	maximum := int64(MaxNativeDrops)
	for _, mode := range []RoundingMode{RoundToNearest, RoundTowardsZero, RoundDownward, RoundUpward} {
		for _, value := range []XRPLNumber{
			drops(0, 0), drops(4, -1), drops(25, -1), drops(75, -1), drops(1234567, -3), drops(maximum, 0), drops(maximum*10-15, -1),
		} {
			want := value.RoundToAssetScale(true, 0, mode)
			require.Equal(t, want, value.RoundToDrops(mode), "%s under mode %v", value, mode)
			require.Equal(t, want.Negate(), value.Negate().RoundToDrops(mode), "-%s under mode %v", value, mode)
		}
		for _, n := range []XRPLNumber{drops(maximum+1, 0), drops(maximum+1, 0).Negate()} {
			require.PanicsWithValue(t, "Native currency amount out of range", func() { n.RoundToDrops(mode) })
		}
	}
	require.Equal(t, drops(-3, 0), drops(-25, -1).RoundToDrops(RoundUpward))
	require.Equal(t, drops(-2, 0), drops(-25, -1).RoundToDrops(RoundDownward))
	for _, sign := range []int64{1, -1} {
		above := drops(sign*(maximum*10+4), -1)
		require.Equal(t, drops(sign*maximum, 0), above.RoundToDrops(RoundToNearest))
		require.Equal(t, drops(sign*maximum, 0), above.RoundToDrops(RoundDownward))
		require.PanicsWithValue(t, "Native currency amount out of range", func() { above.RoundToDrops(RoundUpward) })
	}
}

func TestAssetExponent_Zero(t *testing.T) {
	t.Parallel()
	zero := NewXRPLNumberScaled(0, 0, MantissaScaleLarge, RoundToNearest)
	require.Equal(t, 0, zero.AssetExponent(true, RoundToNearest))
	require.Equal(t, zeroExponent, zero.AssetExponent(false, RoundToNearest))
	require.Equal(t, -15, NewXRPLNumberScaled(25, -1, MantissaScaleLarge, RoundToNearest).AssetExponent(false, RoundToNearest))
}

func TestAssociateAssetField_Removal(t *testing.T) {
	t.Parallel()
	// Integral asset, sub-unit value, soeDEFAULT field -> removed.
	_, remove := AssociateAssetField(NewXRPLNumberScaled(4, -1, MantissaScaleLarge, RoundToNearest), true, true)
	require.True(t, remove)

	// Same value but the field is not soeDEFAULT -> kept.
	_, remove = AssociateAssetField(NewXRPLNumberScaled(4, -1, MantissaScaleLarge, RoundToNearest), true, false)
	require.False(t, remove)

	// Non-zero rounded value -> kept even when soeDEFAULT.
	rounded, remove := AssociateAssetField(NewXRPLNumberScaled(15, -1, MantissaScaleLarge, RoundToNearest), true, true)
	require.False(t, remove)
	require.Equal(t, int64(2), rounded.ToInt64WithMode(RoundToNearest)) // 1.5 -> 2
}

func TestNormalizeToRange_IOUBounds(t *testing.T) {
	t.Parallel()
	// Snapping an over-precise value into the IOU mantissa range rounds to
	// nearest and adjusts the exponent.
	n := NewXRPLNumberScaled(99999999999999999, 0, MantissaScaleLarge, RoundToNearest) // 17 nines
	m, e := n.NormalizeToRange(uint64(MinMantissa), uint64(MaxMantissa))
	require.Equal(t, int64(1000000000000000), m)
	require.Equal(t, 2, e)

	// A value already within range is unchanged.
	m, e = NewXRPLNumberScaled(1234567890123456, -6, MantissaScaleLarge, RoundToNearest).NormalizeToRange(uint64(MinMantissa), uint64(MaxMantissa))
	require.Equal(t, int64(1234567890123456), m)
	require.Equal(t, -6, e)
}

// TestToInt64_OverflowPanics mirrors rippled's Number::operator rep() throwing
// on int64 overflow — the error surfaced as a TER by the tx engine's recover.
func TestToInt64_OverflowPanics(t *testing.T) {
	t.Parallel()
	// 10^19 exceeds int64; scaling the mantissa up must panic.
	require.Panics(t, func() {
		NewXRPLNumberScaled(1, 19, MantissaScaleLarge, RoundToNearest).ToInt64WithMode(RoundToNearest)
	})
}
