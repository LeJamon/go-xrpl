package payment

import (
	"math"
	"testing"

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

func TestPassiveThresholdForUnrepresentableRateCrossesEverything(t *testing.T) {
	pzq := func(mantissa int64, exponent int) EitherAmount {
		return NewIOUEitherAmount(tx.NewIssuedAmount(mantissa, exponent, "PZQ", "rKUhGKnoQPyCSdyc3JReTH1UqVXwHqpD68"))
	}
	threshold := QualityFromAmounts(NewXRPEitherAmount(10_000_000), pzq(5_000_000_000_000_000, 73))
	require.Zero(t, threshold.Value, "10 XRP for 5e88 units underflows the rate to zero")

	bookOffer := QualityFromAmounts(NewXRPEitherAmount(10_000_000), pzq(1, 0))
	require.True(t, bookOffer.WorseThan(threshold), "without the passive increment nothing crosses")
	require.False(t, bookOffer.WorseThan(threshold.Increment()), "the passive threshold accepts the offer")
}
