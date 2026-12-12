package payment

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/stretchr/testify/require"
)

// Compose rounds the muldiv quotient up, then truncates while scaling the
// mantissa back into range and rounds up only on the final divide by 10.
func TestQualityCompose_Rounding(t *testing.T) {
	tests := []struct {
		name  string
		lhsM  uint64
		lhsE  int
		rhsM  uint64
		rhsE  int
		wantM uint64
		wantE int
	}{
		{
			name: "exact product",
			lhsM: 2000000000000000, lhsE: -15,
			rhsM: 3000000000000000, rhsE: -15,
			wantM: 6000000000000000, wantE: -15,
		},
		{
			name: "intermediate divide truncates",
			lhsM: 1500000000000000, lhsE: -21,
			rhsM: 6666666666666667, rhsE: -9,
			wantM: 1000000000000000, wantE: -14,
		},
		{
			name: "final divide rounds up",
			lhsM: 1000000000000001, lhsE: -15,
			rhsM: 1000000000000001, rhsE: -15,
			wantM: 1000000000000003, wantE: -15,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lhs := QualityFromMantissaExp(tc.lhsM, tc.lhsE)
			rhs := QualityFromMantissaExp(tc.rhsM, tc.rhsE)
			want := QualityFromMantissaExp(tc.wantM, tc.wantE)
			require.Equal(t, want, lhs.Compose(rhs))
			require.Equal(t, want, rhs.Compose(lhs))
		})
	}
}

func TestQualityCompose_BoundedAmountEdges(t *testing.T) {
	minimum := Quality{Value: (uint64(state.MinExponent+100) << 56) | uint64(state.MinMantissa)}
	underflow := minimum.Compose(minimum)
	require.Equal(t, minimum, underflow)

	maximum := Quality{Value: (uint64(state.MaxExponent+100) << 56) | uint64(state.MaxMantissa)}
	require.PanicsWithValue(t, "IOUAmount overflow", func() {
		maximum.Compose(maximum)
	})
}

// A composed quality whose amount lands just above the IOU range overflows,
// in either order, while the neighbouring results that fit do not.
// Reference: rippled Quality.cpp composedQuality (mulRound throws on overflow).
func TestQualityComposeOverflowsAboveIOURange(t *testing.T) {
	fee := QualityFromMantissaExp(1250000000000000, -15)
	limit := QualityFromMantissaExp(9999999999999999, 80)
	require.PanicsWithValue(t, "IOUAmount overflow", func() { fee.Compose(limit) })
	require.PanicsWithValue(t, "IOUAmount overflow", func() { limit.Compose(fee) })
	require.Equal(t, QualityFromMantissaExp(9999999999999999, 80), QualityFromMantissaExp(1000000000000000, -15).Compose(limit))
	require.Equal(t, QualityFromMantissaExp(1250000000000000, 80), fee.Compose(QualityFromMantissaExp(1000000000000000, 80)))
}
