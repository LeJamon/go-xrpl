package offer

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestTicketSequenceOrderRemainsExplicit(t *testing.T) {
	alice := jtx.NewAccount("alice")
	amount := tx.NewXRPAmount(100)

	sequenceAfterTicket := OfferCreate(alice, amount, amount).TicketSeq(8).Sequence(9).BuildOfferCreate()
	require.Equal(t, uint32(9), *sequenceAfterTicket.Sequence)
	require.Equal(t, uint32(8), *sequenceAfterTicket.TicketSequence)

	ticketAfterSequence := OfferCreate(alice, amount, amount).Sequence(9).TicketSeq(8).BuildOfferCreate()
	require.Equal(t, uint32(0), *ticketAfterSequence.Sequence)
	require.Equal(t, uint32(8), *ticketAfterSequence.TicketSequence)

	cancelSequenceAfterTicket := OfferCancel(alice, 7).TicketSeq(8).Sequence(9).BuildOfferCancel()
	require.Equal(t, uint32(9), *cancelSequenceAfterTicket.Sequence)
	require.Equal(t, uint32(8), *cancelSequenceAfterTicket.TicketSequence)

	cancelTicketAfterSequence := OfferCancel(alice, 7).Sequence(9).TicketSeq(8).BuildOfferCancel()
	require.Equal(t, uint32(0), *cancelTicketAfterSequence.Sequence)
	require.Equal(t, uint32(8), *cancelTicketAfterSequence.TicketSequence)
}
