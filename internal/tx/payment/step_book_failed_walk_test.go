package payment

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestBookFailedWalkKeepsOnlyPriorRemovals(t *testing.T) {
	step, book, keys := newBookCursorFixture(t, 4, 4)
	step.defaultPath = false
	step.qualityLimit = nil
	step.parentCloseTime = 100
	unreadable := [20]byte{9}
	for i, mutate := range map[int]func(*state.LedgerOffer){
		0: func(offer *state.LedgerOffer) { offer.Expiration = step.parentCloseTime },
		2: func(offer *state.LedgerOffer) { offer.Expiration = step.parentCloseTime },
		3: func(offer *state.LedgerOffer) { offer.Account = state.EncodeAccountIDSafe(unreadable) },
	} {
		offer, err := state.ParseLedgerOffer(book.data[keys[i]])
		require.NoError(t, err)
		mutate(offer)
		book.data[keys[i]], err = state.SerializeLedgerOffer(offer)
		require.NoError(t, err)
	}
	gateway := step.book.In.Issuer
	book.createAccount(gateway, 100_000_000, 0)
	book.createTrustLine([20]byte{1}, gateway, "USD", 0, 1000, 1000)
	base := NewPaymentSandbox(&offerCleanupFaultView{
		paymentMockLedgerView: book.paymentMockLedgerView,
		faultKey:              keylet.Line(unreadable, gateway, "USD").Key,
		fault:                 true,
	})

	removals := make(map[[32]byte]bool)
	partial, whole := NewXRPEitherAmount(500_000), NewXRPEitherAmount(2_000_000)
	_, out := step.Rev(NewChildSandbox(base), NewChildSandbox(base), removals, partial)
	want := map[[32]byte]bool{keys[0]: true}
	require.Equal(t, partial, out)
	require.Equal(t, want, removals)
	require.Equal(t, uint32(2), step.OffersUsed())

	walks := []struct {
		name string
		walk func(sb, afView *PaymentSandbox)
	}{
		{"reverse", func(sb, afView *PaymentSandbox) { step.Rev(sb, afView, removals, whole) }},
		{"forward", func(sb, afView *PaymentSandbox) {
			step.Fwd(sb, afView, removals, ToEitherAmount(tx.NewIssuedAmountFromFloat64(2, "USD", state.EncodeAccountIDSafe(gateway))))
		}},
	}
	for _, test := range walks {
		t.Run(test.name, func(t *testing.T) {
			failure := recoverFlowError(t, func() { test.walk(NewChildSandbox(base), NewChildSandbox(base)) })
			require.Equal(t, ter.TefINTERNAL, failure.ter)
			require.Equal(t, want, removals)
			require.Equal(t, want, step.PermRemovals())
			require.Equal(t, uint32(2), step.OffersUsed())
		})
	}

	result := ExecuteStrand(base, Strand{step}, nil, whole)
	require.False(t, result.Success)
	require.Empty(t, result.OffsToRm)
	require.Empty(t, step.PermRemovals())
	require.Equal(t, uint32(2), result.OffersUsed)
}
