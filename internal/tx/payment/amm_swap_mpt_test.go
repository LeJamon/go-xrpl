package payment

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/stretchr/testify/require"
)

const ammMPTID = "00000004AE123A8556F3CF91154711376AFB0F894F832B3D"

func TestAMMNumberMathUsesIntegralRoundingForMPT(t *testing.T) {
	ctx := state.NewNumberContext(state.MantissaScaleLarge, true)
	m := numberMath{ctx: ctx}
	fractional := ctx.Number(11, -1, state.RoundToNearest)
	prototype := state.NewMPTAmountWithIssuanceID(0, "rIssuer", ammMPTID)

	got := m.toAmountWithNativeRounding(fractional, prototype, state.RoundUpward, state.RoundToNearest)
	raw, ok := got.MPTRaw()
	require.True(t, ok)
	require.Equal(t, int64(2), raw)
}

func TestAMMMPTAmountFactoriesPreserveIssue(t *testing.T) {
	original := state.NewMPTAmountWithIssuanceID(7, "rIssuer", ammMPTID)

	zero := zeroLikeAmount(original)
	value, ok := zero.MPTRaw()
	require.True(t, ok)
	require.Zero(t, value)
	require.Equal(t, ammMPTID, zero.MPTIssuanceID())

	either := toEitherAmt(original)
	require.True(t, either.IsMPT)
	require.Equal(t, int64(7), either.MPT)
}
