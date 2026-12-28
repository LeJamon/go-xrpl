package payment

import (
	"encoding/binary"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestIssuerMPTOfferForward(t *testing.T) {
	issuer, buyer := [20]byte{1}, [20]byte{2}
	id := keylet.MakeMPTID(1, issuer)
	view := newPaymentMockLedgerView()
	view.rules = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Enable(amendment.FeatureMPTokensV2).Build()
	view.createAccount(issuer, 100_000_000, 2)
	view.createAccount(buyer, 100_000_000, 0)
	putCappedMPTIssuance(t, view, id, 100, 110, 25_000)
	step := NewBookStep(Issue{Currency: "XRP"}, NewMPTIssue(id), buyer, buyer, nil, true)
	directory := step.bookBaseKey()
	quality := QualityFromAmounts(NewXRPEitherAmount(100), NewMPTEitherAmount(100, id))
	binary.BigEndian.PutUint64(directory[24:], quality.Value)
	key := putMPTBookOffer(t, view, step, issuer, 2, tx.NewXRPAmount(100), newMPTAmount(100, id), directory)
	base := NewPaymentSandbox(view)
	for _, input := range []int64{7, 8} {
		reverse := NewChildSandbox(base)
		removals := make(map[[32]byte]bool)
		in, out := step.Rev(reverse, base, removals, NewMPTEitherAmount(100, id))
		require.Equal(t, int64(8), in.XRP)
		require.Equal(t, int64(8), out.MPT)

		forward := NewChildSandbox(base)
		in, out = step.Fwd(forward, base, removals, NewXRPEitherAmount(input))
		require.Equal(t, input, in.XRP)
		require.Equal(t, input, out.MPT)
		require.Empty(t, removals)
		data, err := forward.Read(keylet.Keylet{Key: key})
		require.NoError(t, err)
		if input == 8 {
			require.Nil(t, data)
		} else {
			order, err := state.ParseLedgerOffer(data)
			require.NoError(t, err)
			require.Equal(t, int64(93), order.TakerPays.Drops())
			require.Equal(t, int64(93), ToEitherAmount(order.TakerGets).MPT)
		}
	}
}
