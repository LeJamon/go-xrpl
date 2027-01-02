package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func TestAcquisitionTimeoutRetriesMissingRoot(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	closed := f.svc.GetClosedLedger()
	ledger := inbound.New(closed.Hash(), closed.Sequence(), 7, serveTestLogger())
	require.True(t, ledger.NeedsHeader())
	require.NoError(t, ledger.GotBase(f.router.buildLedgerBaseNodes(t.Context(), closed)[:1]))
	require.False(t, ledger.NeedsHeader())
	now := ledger.Now()
	require.Equal(t, inbound.TimerRefresh, ledger.OnTimer(now.Add(time.Hour)))
	require.Equal(t, inbound.TimerEscalate, ledger.OnTimer(now.Add(2*time.Hour)))
	f.router.catchupReplay.escalateAcquisition(ledger)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	calls := f.net.calls("RequestStateNodes")
	require.Len(t, calls, 1)
	require.Equal(t, [][]byte{shamap.NodeID{}.Bytes()}, calls[0].nodes)
	require.True(t, calls[0].indirect)
}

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
