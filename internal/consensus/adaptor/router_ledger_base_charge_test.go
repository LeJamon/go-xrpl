package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func TestRouter_InvalidLedgerBaseIsNotCharged(t *testing.T) {
	malformed := []message.LedgerNode{{NodeData: []byte{0x01}}, {NodeData: []byte{0x01}}}

	t.Run("inline", func(t *testing.T) {
		r, sender := makeRouterWithBadDataRecorder(t)
		seq := r.adaptor.LedgerService().GetClosedLedger().Sequence()
		hash := [32]byte{0xB5}
		ledger := inbound.New(hash, seq, 7, serveTestLogger())
		r.catchupReplay.fetchTracker.Track(ledger)

		r.handleMessage(&peermanagement.InboundMessage{
			PeerID: 7,
			Type:   message.TypeLedgerData,
			Payload: encodePayload(t, &message.LedgerData{
				LedgerHash: hash[:],
				LedgerSeq:  seq,
				InfoType:   message.LedgerInfoBase,
				Nodes:      malformed,
			}),
		})
		require.Empty(t, sender.getBadDataCalls())
	})

	t.Run("worker", func(t *testing.T) {
		r, sender := makeRouterWithBadDataRecorder(t)
		seq := r.adaptor.LedgerService().GetClosedLedger().Sequence()
		ledger := inbound.New([32]byte{0xB6}, seq, 7, serveTestLogger())
		r.catchupReplay.fetchTracker.Track(ledger)

		result := processAcquisitionWork(t.Context(), ledger, []acquisitionWorkEvent{{
			kind:   acquisitionWorkData,
			peerID: 7,
			data:   &message.LedgerData{InfoType: message.LedgerInfoBase, Nodes: malformed},
		}})
		r.catchupReplay.handleAcquisitionWorkResult(result)
		require.Empty(t, sender.getBadDataCalls())
	})
}
