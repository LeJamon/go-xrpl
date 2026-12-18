package payment

import (
	"math"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestBookStageMatchesSortedSum(t *testing.T) {
	small := NewIOUEitherAmount(tx.NewIssuedAmount(6_000_000_000_000_000, -31, "USD", "issuer"))
	one := NewIOUEitherAmount(tx.NewIssuedAmount(1, 0, "USD", "issuer"))
	two := NewIOUEitherAmount(tx.NewIssuedAmount(2, 0, "USD", "issuer"))
	for _, ctx := range []state.NumberContext{
		state.NewNumberContext(state.MantissaScaleSmall, false),
		state.NewNumberContext(state.MantissaScaleLargeLegacy, false),
		state.NewNumberContext(state.MantissaScaleLarge320, true).WithFixCleanup3_5_0(true),
	} {
		for _, amounts := range [][]EitherAmount{
			{one, small, small, two, one, two, two, small},
			{small, small, one, two, two, two, small},
			{NewXRPEitherAmount(2), NewXRPEitherAmount(1), NewXRPEitherAmount(2)},
			{NewMPTEitherAmount(2, [24]byte{1}), NewMPTEitherAmount(2, [24]byte{1}), NewMPTEitherAmount(1, [24]byte{1})},
		} {
			var committed, reference amountMultiset
			var total EitherAmount
			for _, a := range amounts {
				before := slices.Clone(committed.elems)
				next, sum := committed.stage(a, total, ctx)
				require.Equal(t, before, committed.elems)
				reference.insert(a)
				require.Equal(t, reference.elems, next.elems)
				require.Equal(t, reference.sum(EitherAmount{}, ctx), sum)
				committed, total = next, sum
			}
		}
	}
}

func TestBookStageOverflowKeepsCommittedAmounts(t *testing.T) {
	ctx := state.NewNumberContext(state.MantissaScaleSmall, false).WithFixCleanup3_5_0(true)
	for _, amount := range []EitherAmount{
		NewXRPEitherAmount(math.MaxInt64),
		NewMPTEitherAmount(math.MaxInt64, [24]byte{1}),
		NewIOUEitherAmount(tx.NewIssuedAmount(6, 95, "USD", "issuer")),
	} {
		book := amountMultiset{elems: make([]EitherAmount, 1, 2)}
		book.elems[0] = amount
		failure := recoverFlowError(t, func() { book.stage(amount, amount, ctx) })
		require.Equal(t, ter.TecPATH_DRY, failure.ter)
		require.Equal(t, []EitherAmount{amount}, book.elems)
	}
}
