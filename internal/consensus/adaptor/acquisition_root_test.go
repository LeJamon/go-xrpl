package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func TestAcquisitionWorkHeaderOnlyRequestsStateRoot(t *testing.T) {
	source := shamap.New(shamap.TypeState)
	require.NoError(t, source.Put([32]byte{0x71}, make([]byte, 12)))
	require.NoError(t, source.Put([32]byte{0x72}, make([]byte, 12)))
	ledger, base := newWantBaseWorkLedger(t, source, []uint64{7})
	wire, err := source.WalkWireNodes()
	require.NoError(t, err)
	nodes := make([]message.LedgerNode, len(wire))
	for i, node := range wire {
		nodes[i] = message.LedgerNode{NodeID: node.NodeID, NodeData: node.Data}
	}
	reply := func(kind message.LedgerInfoType, nodes []message.LedgerNode) acquisitionWorkResult {
		t.Helper()
		result := processAcquisitionWork(t.Context(), ledger, []acquisitionWorkEvent{{
			kind: acquisitionWorkData, peerID: 7,
			data: &message.LedgerData{InfoType: kind, Nodes: nodes},
		}})
		require.NoError(t, result.err)
		require.False(t, result.remove)
		return result
	}

	first := reply(message.LedgerInfoBase, base[:1])
	require.Len(t, first.requests, 1)
	require.False(t, first.requests[0].Transaction)
	require.Equal(t, [][]byte{nodes[0].NodeID}, first.requests[0].NodeIDs)
	second := reply(message.LedgerInfoAsNode, nodes[:1])
	require.Len(t, second.requests, 1)
	require.Equal(t, [][]byte{nodes[1].NodeID}, second.requests[0].NodeIDs)
	require.True(t, reply(message.LedgerInfoAsNode, nodes[1:]).complete)
}
