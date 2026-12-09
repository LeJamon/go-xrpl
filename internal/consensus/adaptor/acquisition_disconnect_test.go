package adaptor

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type missingNodeTarget struct {
	peerID      uint64
	transaction bool
}

func newMissingNodeChurnRouter(t *testing.T, errs map[missingNodeTarget]error, replacements ...uint64) *routerFixture {
	t.Helper()
	f := newRouterFixture(t)
	f.net.requestStateNodes = func(peerID uint64, _ [32]byte, _ [][]byte, _ uint32, _ bool) error {
		return errs[missingNodeTarget{peerID: peerID}]
	}
	f.net.requestTransactionNodes = func(peerID uint64, _ [32]byte, _ [][]byte, _ uint32, _ bool) error {
		return errs[missingNodeTarget{peerID: peerID, transaction: true}]
	}
	f.net.selectLedgerPeers = func(_ [32]byte, _ uint32, excluded []uint64, max int) []uint64 {
		return pickPeers(replacements, excluded, max)
	}
	return f
}

func missingNodeCalls(f *routerFixture) []netCall {
	return f.net.calls("RequestStateNodes", "RequestTransactionNodes")
}

func newDisconnectFrontier(
	t *testing.T,
	transaction bool,
) (*inbound.Ledger, []message.LedgerNode) {
	t.Helper()
	mapType := shamap.TypeState
	if transaction {
		mapType = shamap.TypeTransaction
	}
	source := shamap.New(mapType)
	for i, prefix := range []byte{0x10, 0xE0} {
		var key [32]byte
		key[0] = prefix
		key[31] = byte(i + 1)
		data := make([]byte, 12)
		data[0] = byte(i + 1)
		data[1] = 0xA5
		require.NoError(t, source.Put(key, data))
	}
	rootHash, err := source.Hash()
	require.NoError(t, err)
	rootData, err := source.SerializeRoot()
	require.NoError(t, err)
	ledgerHeader := header.LedgerHeader{CloseTimeResolution: 10, LedgerIndex: 200}
	baseNodes := []message.LedgerNode{{}}
	var stateReplies []message.LedgerNode
	if transaction {
		state := shamap.New(shamap.TypeState)
		for i, prefix := range []byte{0x20, 0xD0} {
			var stateKey [32]byte
			stateKey[0] = prefix
			stateKey[31] = byte(i + 1)
			require.NoError(t, state.Put(stateKey, make([]byte, 12)))
		}
		stateHash, err := state.Hash()
		require.NoError(t, err)
		stateRoot, err := state.SerializeRoot()
		require.NoError(t, err)
		stateWire, err := state.WalkWireNodes()
		require.NoError(t, err)
		for _, node := range stateWire {
			if node.NodeID[32] > 0 {
				stateReplies = append(stateReplies, message.LedgerNode{
					NodeID: node.NodeID, NodeData: node.Data,
				})
			}
		}
		ledgerHeader.AccountHash = stateHash
		ledgerHeader.TxHash = rootHash
		baseNodes = append(baseNodes,
			message.LedgerNode{NodeData: stateRoot},
			message.LedgerNode{NodeData: rootData},
		)
	} else {
		ledgerHeader.AccountHash = rootHash
		baseNodes = append(baseNodes, message.LedgerNode{NodeData: rootData})
	}
	headerData := header.AddRaw(ledgerHeader, false)
	ledgerHash := sha512half.Sum(protocol.HashPrefixLedgerMaster().Bytes(), headerData)
	ledger := inbound.New(ledgerHash, ledgerHeader.LedgerIndex, 1, serveTestLogger())
	baseNodes[0].NodeData = headerData
	require.NoError(t, ledger.GotBase(baseNodes))
	require.Equal(t, inbound.StateWantState, ledger.State())
	if transaction {
		require.NoError(t, ledger.GotStateNodes(stateReplies))
		_, _, complete, err := ledger.CollectMissingRequestContext(t.Context(), false)
		require.NoError(t, err)
		require.False(t, complete)
	}

	wire, err := source.WalkWireNodes()
	require.NoError(t, err)
	replies := make([]message.LedgerNode, 0, len(wire)-1)
	for _, node := range wire {
		if node.NodeID[32] == 0 {
			continue
		}
		replies = append(replies, message.LedgerNode{NodeID: node.NodeID, NodeData: node.Data})
	}
	require.NotEmpty(t, replies)
	return ledger, replies
}

func TestAcquisitionWorkResult_RecoversStaleTimerTargets(t *testing.T) {
	t.Run("all stale retargets exact batch", func(t *testing.T) {
		f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{
			{peerID: 1}: peermanagement.ErrPeerNotFound,
		}, 2)
		router := f.router
		ledger, _ := newDisconnectFrontier(t, false)
		router.catchupReplay.fetchTracker.Track(ledger)
		trackCatchupPeer(router, 1, ledger.Seq())
		stateIDs, _, complete, err := ledger.CollectMissingRequestContext(t.Context(), false)
		require.NoError(t, err)
		require.False(t, complete)
		require.NotEmpty(t, stateIDs)

		router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
			ledger:   ledger,
			targets:  []uint64{1},
			stateIDs: stateIDs,
		})

		calls := missingNodeCalls(f)
		require.Len(t, calls, 2)
		assert.Equal(t, []uint64{1, 2}, []uint64{calls[0].peer, calls[1].peer})
		assert.ElementsMatch(t, calls[0].nodes, calls[1].nodes)
		assert.NotContains(t, ledger.Peers(), uint64(1))
		assert.Contains(t, ledger.Peers(), uint64(2))
		router.catchupReplay.peersMu.RLock()
		_, stale := router.catchupReplay.peerStates[1]
		router.catchupReplay.peersMu.RUnlock()
		assert.False(t, stale)
	})

	t.Run("mixed fanout keeps live delivery", func(t *testing.T) {
		f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{
			{peerID: 1}: peermanagement.ErrConnectionClosed,
		})
		router := f.router
		ledger, _ := newDisconnectFrontier(t, false)
		require.True(t, ledger.AddPeer(2))
		router.catchupReplay.fetchTracker.Track(ledger)
		stateIDs, _, complete, err := ledger.CollectMissingRequestContext(t.Context(), false)
		require.NoError(t, err)
		require.False(t, complete)

		router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
			ledger:   ledger,
			targets:  []uint64{1, 2},
			stateIDs: stateIDs,
		})

		calls := missingNodeCalls(f)
		require.Len(t, calls, 2)
		assert.Equal(t, []uint64{1, 2}, []uint64{calls[0].peer, calls[1].peer})
		assert.ElementsMatch(t, calls[0].nodes, calls[1].nodes)
		assert.NotContains(t, ledger.Peers(), uint64(1))
		assert.Contains(t, ledger.Peers(), uint64(2))
	})
}

func TestMissingReplyRequest_DisconnectErrorsReleaseAndRetarget(t *testing.T) {
	tests := []struct {
		name        string
		transaction bool
		err         error
	}{
		{name: "state peer not found", err: peermanagement.ErrPeerNotFound},
		{name: "transaction connection closed", transaction: true, err: peermanagement.ErrConnectionClosed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := missingNodeTarget{peerID: 1, transaction: tc.transaction}
			f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{target: tc.err}, 2)
			router := f.router
			ledger, _ := newDisconnectFrontier(t, tc.transaction)
			router.catchupReplay.fetchTracker.Track(ledger)
			trackCatchupPeer(router, 1, ledger.Seq())
			requests, complete, err := ledger.CollectMissingReplyRequestsContext(t.Context(), []uint64{1})
			require.NoError(t, err)
			require.False(t, complete)
			require.Len(t, requests, 1)
			require.Equal(t, tc.transaction, requests[0].Transaction)

			router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
				ledger:   ledger,
				requests: requests,
			})

			calls := missingNodeCalls(f)
			require.Len(t, calls, 2)
			assert.Equal(t, []uint64{1, 2}, []uint64{calls[0].peer, calls[1].peer})
			assert.Equal(t, tc.transaction, calls[1].method == "RequestTransactionNodes")
			assert.ElementsMatch(t, calls[0].nodes, calls[1].nodes)
			assert.Equal(t, uint32(1), calls[1].depth)
			assert.NotContains(t, ledger.Peers(), uint64(1))
			assert.Contains(t, ledger.Peers(), uint64(2))
			assert.Equal(t, 1, ledger.Snapshot().RequestPeers)
		})
	}
}

func TestMissingReplyRequest_StaleSessionSkipsSendAndRetargets(t *testing.T) {
	for _, transaction := range []bool{false, true} {
		name := "state"
		if transaction {
			name = "transaction"
		}
		t.Run(name, func(t *testing.T) {
			f := newMissingNodeChurnRouter(t, nil, 2)
			router := f.router
			router.setPeerSessionView(&testPeerSessions{
				connected: map[peermanagement.PeerID]bool{2: true},
			})
			ledger, _ := newDisconnectFrontier(t, transaction)
			router.catchupReplay.fetchTracker.Track(ledger)
			trackCatchupPeer(router, 1, ledger.Seq())
			requests, complete, err := ledger.CollectMissingReplyRequestsContext(t.Context(), []uint64{1})
			require.NoError(t, err)
			require.False(t, complete)
			require.Len(t, requests, 1)

			router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
				ledger:   ledger,
				requests: requests,
			})

			calls := missingNodeCalls(f)
			require.Len(t, calls, 1)
			assert.Equal(t, uint64(2), calls[0].peer)
			assert.Equal(t, transaction, calls[0].method == "RequestTransactionNodes")
			assert.NotContains(t, ledger.Peers(), uint64(1))
			assert.Contains(t, ledger.Peers(), uint64(2))
		})
	}
}

func TestAcquisitionWorkResult_StaleTimerSessionSkipsSendAndRetargets(t *testing.T) {
	f := newMissingNodeChurnRouter(t, nil, 2)
	router := f.router
	router.setPeerSessionView(&testPeerSessions{
		connected: map[peermanagement.PeerID]bool{2: true},
	})
	ledger, _ := newDisconnectFrontier(t, false)
	router.catchupReplay.fetchTracker.Track(ledger)
	stateIDs, _, complete, err := ledger.CollectMissingRequestContext(t.Context(), false)
	require.NoError(t, err)
	require.False(t, complete)
	require.NotEmpty(t, stateIDs)

	router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
		ledger:   ledger,
		targets:  []uint64{1},
		stateIDs: stateIDs,
	})

	calls := missingNodeCalls(f)
	require.Len(t, calls, 1)
	assert.Equal(t, uint64(2), calls[0].peer)
	assert.NotContains(t, ledger.Peers(), uint64(1))
	assert.Contains(t, ledger.Peers(), uint64(2))
}

func TestRequestMissingAcquisitionNodes_MixedStaleLiveFanout(t *testing.T) {
	f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{
		{peerID: 1}: peermanagement.ErrPeerNotFound,
	})
	router := f.router
	ledger, _ := newDisconnectFrontier(t, false)
	require.True(t, ledger.AddPeer(2))
	router.catchupReplay.fetchTracker.Track(ledger)

	router.catchupReplay.requestMissingAcquisitionNodes(ledger, 0)

	calls := missingNodeCalls(f)
	require.Len(t, calls, 2)
	assert.Equal(t, []uint64{1, 2}, []uint64{calls[0].peer, calls[1].peer})
	assert.NotContains(t, ledger.Peers(), uint64(1))
	assert.Contains(t, ledger.Peers(), uint64(2))
}

func TestMissingNodeRecovery_ChurnIsBoundedAndCompletes(t *testing.T) {
	f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{
		{peerID: 1}: peermanagement.ErrPeerNotFound,
		{peerID: 2}: peermanagement.ErrConnectionClosed,
	}, 2)
	router := f.router
	ledger, replies := newDisconnectFrontier(t, false)
	router.catchupReplay.fetchTracker.Track(ledger)
	stateIDs, _, complete, err := ledger.CollectMissingRequestContext(t.Context(), false)
	require.NoError(t, err)
	require.False(t, complete)

	router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
		ledger:   ledger,
		targets:  []uint64{1},
		stateIDs: stateIDs,
	})

	calls := missingNodeCalls(f)
	require.Len(t, calls, 2)
	assert.Equal(t, []uint64{1, 2}, []uint64{calls[0].peer, calls[1].peer})
	assert.Empty(t, ledger.Peers())
	assert.Len(t, missingNodeCalls(f), 2)

	router.handlePeerConnect(3)

	calls = missingNodeCalls(f)
	require.Len(t, calls, 3)
	assert.Equal(t, uint64(3), calls[2].peer)
	assert.ElementsMatch(t, calls[0].nodes, calls[2].nodes)
	require.NoError(t, ledger.GotStateNodes(replies))
	_, _, complete, err = ledger.CollectMissingRequestContext(t.Context(), false)
	require.NoError(t, err)
	assert.True(t, complete)
	assert.True(t, ledger.IsComplete())
}

func TestMissingNodeRecovery_LatePeerAfterNoReplacement(t *testing.T) {
	f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{
		{peerID: 1}: peermanagement.ErrPeerNotFound,
	})
	router := f.router
	ledger, _ := newDisconnectFrontier(t, false)
	router.catchupReplay.fetchTracker.Track(ledger)
	stateIDs, _, complete, err := ledger.CollectMissingRequestContext(t.Context(), false)
	require.NoError(t, err)
	require.False(t, complete)

	router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
		ledger:   ledger,
		targets:  []uint64{1},
		stateIDs: stateIDs,
	})

	calls := missingNodeCalls(f)
	require.Len(t, calls, 1)
	assert.Equal(t, uint64(1), calls[0].peer)

	router.handlePeerConnect(2)

	calls = missingNodeCalls(f)
	require.Len(t, calls, 2)
	assert.Equal(t, uint64(2), calls[1].peer)
	assert.ElementsMatch(t, calls[0].nodes, calls[1].nodes)
}

func TestMissingReplyRequest_NonDisconnectErrorDoesNotEvictOrRetarget(t *testing.T) {
	sendErr := errors.New("temporary queue failure")
	f := newMissingNodeChurnRouter(t, map[missingNodeTarget]error{
		{peerID: 1}: sendErr,
	}, 2)
	router := f.router
	ledger, _ := newDisconnectFrontier(t, false)
	router.catchupReplay.fetchTracker.Track(ledger)
	requests, complete, err := ledger.CollectMissingReplyRequestsContext(t.Context(), []uint64{1})
	require.NoError(t, err)
	require.False(t, complete)
	require.Len(t, requests, 1)

	router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
		ledger:   ledger,
		requests: requests,
	})

	assert.Len(t, missingNodeCalls(f), 1)
	assert.Contains(t, ledger.Peers(), uint64(1))
	assert.NotContains(t, ledger.Peers(), uint64(2))
	assert.Zero(t, ledger.Snapshot().RequestPeers)
}
