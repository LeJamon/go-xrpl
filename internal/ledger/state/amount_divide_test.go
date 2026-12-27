package state

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDivideByIntRounding(t *testing.T) {
	xrp := NewXRPAmountFromInt
	usd := func(mantissa int64, exponent int) Amount {
		return NewIssuedAmountFromValue(mantissa, exponent, "USD", "rIssuer")
	}
	for _, test := range []struct {
		name       string
		mptokensV2 bool
		amount     Amount
		divisor    int64
		nearest    Amount
		downward   Amount
	}{
		{name: "XRP two thirds", amount: xrp(2), divisor: 3, nearest: xrp(1), downward: xrp(0)},
		{name: "XRP half goes up", amount: xrp(1), divisor: 2, nearest: xrp(1), downward: xrp(0)},
		{name: "XRP odd amount", amount: xrp(5), divisor: 2, nearest: xrp(3), downward: xrp(2)},
		{name: "XRP exact", amount: xrp(6), divisor: 3, nearest: xrp(2), downward: xrp(2)},
		{name: "XRP maximum", amount: xrp(maxNativeDrops), divisor: 1, nearest: xrp(maxNativeDrops), downward: xrp(maxNativeDrops)},
		{name: "XRP half with a quotient above int64", amount: xrp(92_236_720_368_547_765), divisor: 10, nearest: xrp(9_223_672_036_854_776), downward: xrp(9_223_672_036_854_776)},
		{name: "XRP half with a dropped digit", mptokensV2: true, amount: xrp(92_236_720_368_547_765), divisor: 10, nearest: xrp(9_223_672_036_854_777), downward: xrp(9_223_672_036_854_776)},
		{name: "XRP odd amount above int64", amount: xrp(92_233_720_368_547_759), divisor: 1, nearest: xrp(92_233_720_368_547_759), downward: xrp(92_233_720_368_547_759)},
		{name: "XRP odd amount with a dropped digit", mptokensV2: true, amount: xrp(92_233_720_368_547_759), divisor: 1, nearest: xrp(92_233_720_368_547_760), downward: xrp(92_233_720_368_547_759)},
		{name: "XRP negative", amount: xrp(-1), divisor: 2, nearest: xrp(-1), downward: xrp(-1)},
		{name: "IOU exact", amount: usd(3, 0), divisor: 2, nearest: usd(15, -1), downward: usd(15, -1)},
		{name: "IOU one third", amount: usd(1, 0), divisor: 3, nearest: usd(3_333_333_333_333_334, -16), downward: usd(3_333_333_333_333_333, -16)},
		{name: "IOU two thirds", amount: usd(2, 0), divisor: 3, nearest: usd(6_666_666_666_666_667, -16), downward: usd(6_666_666_666_666_667, -16)},
		{name: "IOU odd last digit", amount: usd(9_000_000_000_000_001, -15), divisor: 2, nearest: usd(4_500_000_000_000_001, -15), downward: usd(45, -1)},
		{name: "IOU negative", amount: usd(-1, 0), divisor: 3, nearest: usd(-3_333_333_333_333_334, -16), downward: usd(-3_333_333_333_333_334, -16)},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, scale := range []MantissaScale{MantissaScaleSmall, MantissaScaleLarge, MantissaScaleLarge330} {
				ctx := NewNumberContext(scale, true).WithMPTokensV2(test.mptokensV2)
				require.Equal(t, test.nearest, ctx.DivideByInt(test.amount, test.divisor, RoundToNearest))
				require.Equal(t, test.downward, ctx.DivideByInt(test.amount, test.divisor, RoundDownward))
			}
		})
	}
}
