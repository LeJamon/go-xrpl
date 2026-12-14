package offer

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestBuilderBuildsDoNotAliasSequence(t *testing.T) {
	alice := jtx.NewAccount("alice")
	amount := tx.NewXRPAmount(100)
	builder := OfferCreate(alice, amount, amount).Sequence(1)

	first := builder.BuildOfferCreate()
	builder.Sequence(2)
	second := builder.BuildOfferCreate()

	require.Equal(t, uint32(1), *first.Sequence)
	require.Equal(t, uint32(2), *second.Sequence)
	require.NotSame(t, first.Sequence, second.Sequence)
}

func TestTicketSequenceOrderRemainsExplicit(t *testing.T) {
	alice := jtx.NewAccount("alice")
	amount := tx.NewXRPAmount(100)

	sequenceAfterTicket := OfferCreate(alice, amount, amount).TicketSeq(8).Sequence(9).BuildOfferCreate()
	require.Equal(t, uint32(9), *sequenceAfterTicket.Sequence)
	require.Equal(t, uint32(8), *sequenceAfterTicket.TicketSequence)

	ticketAfterSequence := OfferCreate(alice, amount, amount).Sequence(9).TicketSeq(8).BuildOfferCreate()
	require.Equal(t, uint32(0), *ticketAfterSequence.Sequence)
	require.Equal(t, uint32(8), *ticketAfterSequence.TicketSequence)
}
