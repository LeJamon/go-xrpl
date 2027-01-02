package amm

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestAMMAdjustXRPQuoteBeforeRounding(t *testing.T) {
	m := numberMath{ctx: state.NewNumberContext(state.MantissaScaleSmall, true)}
	balance := tx.NewXRPAmount(20_000_000_000_000_000)
	lp := func(value string) tx.Amount {
		a, err := state.NewIssuedAmountFromDecimalString(value, "LPX", "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh")
		require.NoError(t, err)
		return a
	}
	supply := lp("31622776601683.79")
	for _, tc := range []struct {
		name              string
		deposit           bool
		request, quote    int64
		raw, first, final string
		moved             int64
	}{
		{"deposit changes only LP", true, 10_000_000_000_000_006, 10_000_000_000_000_010,
			"7107056860390.389", "7107056860390.38", "7107056860390.37", 10_000_000_000_000_006},
		{"deposit changes XRP", true, 19_999_999_999_999_995, 20_000_000_000_000_000,
			"13098582948312", "13098582948312", "13098582948311.98", 19_999_999_999_999_940},
		{"withdraw changes XRP", false, 10_000_000_000_000_006, 10_000_000_000_000_010,
			"9262096826685.912", "9262096826685.91", "9262096826685.89", 9_999_999_999_999_996},
		{"withdraw near full balance", false, 19_999_999_999_999_995, 20_000_000_000_000_000,
			"31622776601683.79", "31622776601683.79", "31622775894577.01", 19_999_999_999_999_995},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokens, inverse, adjust := calcLPTokensIn, ammAssetOut, adjustAssetOutByTokens
			if tc.deposit {
				tokens, inverse, adjust = lpTokensOut, ammAssetIn, adjustAssetInByTokens
			}
			request := tx.NewXRPAmount(tc.request)
			raw := tokens(m, balance, request, supply, 0, true)
			require.Equal(t, lp(tc.raw), raw)
			first := adjustLPTokens(m, supply, raw, tc.deposit)
			require.Equal(t, lp(tc.first), first)
			quote := inverse(m, balance, supply, first, 0, true)
			require.Equal(t, tc.quote, quote.Drops())
			require.Equal(t, m.fromAmount(request), m.fromAmount(quote))

			final, moved := adjust(m, true, balance, request, supply, first, 0)
			require.Equal(t, lp(tc.final), final)
			require.Equal(t, tc.moved, moved.Drops())
		})
	}
}
