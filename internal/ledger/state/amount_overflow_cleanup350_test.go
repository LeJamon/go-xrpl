package state

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAmountIntegralOverflowCleanup350(t *testing.T) {
	const maxValue, minValue = int64(math.MaxInt64), int64(math.MinInt64)
	const maxLegalXRP = int64(MaxNativeDrops)

	xrp := NewXRPAmountFromInt
	mpt := func(value int64) Amount {
		return NewMPTAmountWithIssuanceID(value, "rIssuer", arithmeticMPTID)
	}
	add := func(t *testing.T, a, b Amount, ctx NumberContext) Amount {
		sum, err := a.AddWithNumberContext(b, ctx, RoundToNearest)
		require.NoError(t, err)
		return sum
	}
	sub := func(t *testing.T, a, b Amount, ctx NumberContext) Amount {
		difference, err := a.SubWithNumberContext(b, ctx, RoundToNearest)
		require.NoError(t, err)
		return difference
	}
	type operation func(t *testing.T, a, b Amount, ctx NumberContext) Amount

	boundaries := []struct {
		name string
		a, b Amount
		op   operation
		want Amount
	}{
		{"XRP max-1 + 1", xrp(maxValue - 1), xrp(1), add, xrp(maxValue)},
		{"XRP min+1 - 1", xrp(minValue + 1), xrp(1), sub, xrp(minValue)},
		{"XRP max + min", xrp(maxValue), xrp(minValue), add, xrp(-1)},
		{"XRP max legal + max legal", xrp(maxLegalXRP), xrp(maxLegalXRP), add, xrp(2 * maxLegalXRP)},
		{"XRP -max legal - max legal", xrp(-maxLegalXRP), xrp(maxLegalXRP), sub, xrp(-2 * maxLegalXRP)},
		{"MPT max-1 + 1", mpt(maxValue - 1), mpt(1), add, mpt(maxValue)},
		{"MPT min+1 - 1", mpt(minValue + 1), mpt(1), sub, mpt(minValue)},
		{"MPT min+1 + -1", mpt(minValue + 1), mpt(-1), add, mpt(minValue)},
		{"MPT max-1 - -1", mpt(maxValue - 1), mpt(-1), sub, mpt(maxValue)},
		{"MPT max + min", mpt(maxValue), mpt(minValue), add, mpt(-1)},
		{"MPT max - max", mpt(maxValue), mpt(maxValue), sub, mpt(0)},
		{"MPT min - min", mpt(minValue), mpt(minValue), sub, mpt(0)},
		{"MPT max/2 + max/2", mpt(maxValue / 2), mpt(maxValue / 2), add, mpt(maxValue - 1)},
	}
	overflows := []struct {
		name  string
		a, b  Amount
		op    operation
		panic string
	}{
		{"XRP max + 1", xrp(maxValue), xrp(1), add, xrpAmountOverflow},
		{"XRP min + -1", xrp(minValue), xrp(-1), add, xrpAmountOverflow},
		{"XRP min - 1", xrp(minValue), xrp(1), sub, xrpAmountOverflow},
		{"XRP max - -1", xrp(maxValue), xrp(-1), sub, xrpAmountOverflow},
		{"XRP -max - max", xrp(-maxValue), xrp(maxValue), sub, xrpAmountOverflow},
		{"XRP -max + -2", xrp(-maxValue), xrp(-2), add, xrpAmountOverflow},
		{"XRP -max - 2", xrp(-maxValue), xrp(2), sub, xrpAmountOverflow},
		{"MPT max + 1", mpt(maxValue), mpt(1), add, mptAmountOverflow},
		{"MPT min + -1", mpt(minValue), mpt(-1), add, mptAmountOverflow},
		{"MPT min - 1", mpt(minValue), mpt(1), sub, mptAmountOverflow},
		{"MPT max - -1", mpt(maxValue), mpt(-1), sub, mptAmountOverflow},
		{"MPT half + half", mpt(maxValue/2 + 1), mpt(maxValue/2 + 1), add, mptAmountOverflow},
		{"MPT -max - max", mpt(-maxValue), mpt(maxValue), sub, mptAmountOverflow},
	}

	base := NewNumberContext(MantissaScaleLarge330, true)
	for _, fixed := range []bool{false, true} {
		ctx := base.WithFixCleanup3_5_0(fixed)
		for _, c := range boundaries {
			t.Run(fmt.Sprintf("fixCleanup3_5_0=%v/%s", fixed, c.name), func(t *testing.T) {
				require.Equal(t, 0, c.op(t, c.a, c.b, ctx).Compare(c.want))
			})
		}
		if !fixed {
			require.Equal(t, 0, add(t, xrp(maxValue), xrp(1), ctx).Compare(xrp(minValue)))
			_, err := mpt(maxValue).AddWithNumberContext(mpt(1), ctx, RoundToNearest)
			require.ErrorContains(t, err, "MPT addition overflow")
			continue
		}
		for _, c := range overflows {
			t.Run(fmt.Sprintf("fixCleanup3_5_0=%v/%s", fixed, c.name), func(t *testing.T) {
				require.PanicsWithValue(t, c.panic, func() { c.op(t, c.a, c.b, ctx) })
			})
		}
	}
}
