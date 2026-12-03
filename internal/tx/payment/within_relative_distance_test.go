package payment

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
)

func TestWithinRelativeDistanceMeasuresAgainstWorseQuality(t *testing.T) {
	quality := func(mantissa uint64, exponent int) Quality {
		return Quality{Value: uint64(exponent+100)<<56 | mantissa}
	}
	tests := []struct {
		name   string
		q1, q2 Quality
		want   bool
	}{
		{name: "equal", q1: quality(1_000_000_000_000_000, -15), q2: quality(1_000_000_000_000_000, -15), want: true},
		// The gap is 1.00000005e-7 of the better rate but 9.9999995e-8 of the worse.
		{name: "inside only relative to worse rate", q1: quality(1_000_000_000_000_000, -15), q2: quality(1_000_000_100_000_005, -15), want: true},
		{name: "outside", q1: quality(1_000_000_000_000_000, -15), q2: quality(1_000_000_200_000_000, -15), want: false},
		{name: "across exponents", q1: quality(9_999_999_999_999_999, -16), q2: quality(1_000_000_000_000_000, -15), want: true},
	}
	for _, scale := range []state.MantissaScale{state.MantissaScaleSmall, state.MantissaScaleLarge} {
		ctx := state.NewNumberContext(scale, false)
		dist := ctx.Number(1, -7, state.RoundToNearest)
		for _, tt := range tests {
			for _, pair := range [][2]Quality{{tt.q1, tt.q2}, {tt.q2, tt.q1}} {
				if got := WithinRelativeDistance(ctx, pair[0], pair[1], dist); got != tt.want {
					t.Errorf("scale %v %s: WithinRelativeDistance(%x, %x) = %v, want %v", scale, tt.name, pair[0].Value, pair[1].Value, got, tt.want)
				}
			}
		}
	}
}

func TestWithinRelativeDistanceAmountsDividesInNumber(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	iou := func(mantissa int64) EitherAmount {
		return NewIOUEitherAmount(state.NewIssuedAmountFromValue(mantissa, -15, "USD", issuer))
	}
	tests := []struct {
		name string
		a, b EitherAmount
		want bool
	}{
		{name: "iou equal", a: iou(8_774_911_000_000_000), b: iou(8_774_911_000_000_000), want: true},
		{name: "iou exactly 1e-9 apart", a: iou(8_774_911_000_000_000), b: iou(8_774_910_991_225_089), want: false},
		{name: "iou exactly 1e-9 apart again", a: iou(3_050_020_000_000_000), b: iou(3_050_019_996_949_980), want: false},
		{name: "iou just inside 1e-9", a: iou(9_119_657_000_000_001), b: iou(9_119_656_990_880_344), want: true},
		{name: "xrp exactly 1e-9 apart", a: NewXRPEitherAmount(1_000_000_000), b: NewXRPEitherAmount(999_999_999), want: false},
		{name: "xrp just inside 1e-9", a: NewXRPEitherAmount(1_000_000_001), b: NewXRPEitherAmount(1_000_000_000), want: true},
		{name: "mpt exactly 1e-9 apart", a: NewMPTEitherAmount(1_000_000_000, [24]byte{1}), b: NewMPTEitherAmount(999_999_999, [24]byte{1}), want: false},
		{name: "mpt just inside 1e-9", a: NewMPTEitherAmount(1_000_000_001, [24]byte{1}), b: NewMPTEitherAmount(1_000_000_000, [24]byte{1}), want: true},
	}
	for _, scale := range []state.MantissaScale{state.MantissaScaleSmall, state.MantissaScaleLarge} {
		ctx := state.NewNumberContext(scale, true)
		dist := ctx.Number(1, -9, state.RoundToNearest)
		for _, tt := range tests {
			for _, pair := range [][2]EitherAmount{{tt.a, tt.b}, {tt.b, tt.a}} {
				if got := withinRelativeDistanceAmounts(ctx, pair[0], pair[1], dist); got != tt.want {
					t.Errorf("scale %v %s: withinRelativeDistanceAmounts = %v, want %v", scale, tt.name, got, tt.want)
				}
			}
		}
	}
}
