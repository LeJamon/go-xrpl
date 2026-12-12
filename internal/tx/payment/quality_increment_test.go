package payment

import (
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestQualityIncrement(t *testing.T) {
	require.Equal(t, Quality{Value: 41}, Quality{Value: 42}.Increment())
	require.True(t, Quality{Value: 42}.Increment().BetterThan(Quality{Value: 42}))

	// A zero quality wraps to the worst quality, as rippled's ++threshold does.
	worst := Quality{}.Increment()
	require.Equal(t, uint64(math.MaxUint64), worst.Value)
	require.False(t, Quality{Value: math.MaxUint64 - 1}.WorseThan(worst))
}

func TestPassiveThresholdForUnrepresentableRate(t *testing.T) {
	input := tx.NewXRPAmount(10_000_000)
	output := NewIOUEitherAmount(tx.NewIssuedAmount(5_000_000_000_000_000, 73, "PZQ", "rIssuer"))
	legacy := state.NewNumberContext(state.MantissaScaleLarge, true)
	for _, enabled := range []bool{false, true} {
		_, threshold, ok := offerCrossingLimit(input, output, ToEitherAmount(input), QualityOne, true, legacy.WithFixCleanup3_5_0(enabled))
		require.True(t, ok)
		if enabled {
			require.Zero(t, threshold.Value)
		} else {
			require.Equal(t, uint64(math.MaxUint64), threshold.Value)
		}
	}
}

func TestOfferCrossingGrossInputOverflow(t *testing.T) {
	legacy := state.NewNumberContext(state.MantissaScaleLarge, true)
	input := tx.NewIssuedAmount(9_000_000_000_000_000, 80, "USD", "rIssuer")
	output := ToEitherAmount(input)
	balance := NewIOUEitherAmount(tx.NewIssuedAmount(100, 0, "USD", "rIssuer"))
	const rate = uint32(1_500_000_000)
	_, _, ok := offerCrossingLimit(input, output, balance, rate, false, legacy)
	require.False(t, ok)
	cleanup := legacy.WithFixCleanup3_5_0(true)
	spend, q, ok := offerCrossingLimit(input, output, balance, rate, false, cleanup)
	require.True(t, ok)
	require.Zero(t, spend.Compare(balance))
	require.Equal(t, QualityFromMantissaExp(15, -1), q)
	one := NewIOUEitherAmount(tx.NewIssuedAmount(1, 0, "EUR", "rIssuer"))
	_, q, ok = offerCrossingLimit(input, one, balance, rate, false, cleanup)
	require.True(t, ok)
	require.Equal(t, QualityFromAmountsWithNumberContext(ToEitherAmount(input), one, cleanup), q)

	id := [24]byte{0: 1, 23: 8}
	mpt := newMPTAmount(math.MaxInt64, id)
	mptBalance := NewMPTEitherAmount(100, id)
	_, _, ok = offerCrossingLimit(mpt, one, mptBalance, rate, false, legacy)
	require.False(t, ok)
	v2 := legacy.WithMPTokensV2(true)
	spend, q, ok = offerCrossingLimit(mpt, one, mptBalance, rate, false, v2)
	require.True(t, ok)
	require.Equal(t, mptBalance, spend)
	require.Greater(t, q.Value, QualityFromAmountsWithNumberContext(ToEitherAmount(mpt), one, v2).Value)
}
