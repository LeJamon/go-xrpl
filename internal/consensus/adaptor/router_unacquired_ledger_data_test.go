package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouter_StateNodesForUnacquiredLedgerAreDiscarded(t *testing.T) {
	r, sender := makeRouterWithBadDataRecorder(t)
	closed := r.adaptor.LedgerService().GetClosedLedger()
	require.NotNil(t, closed)
	stateMap, err := closed.StateMapSnapshot()
	require.NoError(t, err)
	wire, err := stateMap.WalkWireNodes()
	require.NoError(t, err)
	require.NotEmpty(t, wire)
	entry, err := shamap.FlushEntryFromWire(wire[0].Data, closed.Sequence(), shamap.TypeState)
	require.NoError(t, err)

	hash := [32]byte{0xA1}
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7,
		Type:   message.TypeLedgerData,
		Payload: encodePayload(t, &message.LedgerData{
			LedgerHash: hash[:],
			LedgerSeq:  closed.Sequence(),
			InfoType:   message.LedgerInfoAsNode,
			Nodes:      []message.LedgerNode{{NodeID: wire[0].NodeID, NodeData: wire[0].Data}},
		}),
	})

	_, ok := r.catchupReplay.fetchPacks.get(entry.Hash, time.Now())
	assert.False(t, ok)
	assert.Empty(t, sender.getBadDataCalls())
}
