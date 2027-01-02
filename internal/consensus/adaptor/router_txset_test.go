package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTxSetIngressRouter(t *testing.T) (*Router, *fakeNetwork, *mockEngine) {
	t.Helper()
	engine := &mockEngine{}
	f := newRouterFixture(t, withEngine(engine), withoutIdentity(), withHeaderRequests(),
		withInbox(make(chan *peermanagement.InboundMessage, 1)))
	return f.router, f.net, engine
}

func deliverTxSetData(t *testing.T, r *Router, peerID uint64, data *message.LedgerData) {
	t.Helper()
	r.handleLedgerData(&peermanagement.InboundMessage{
		PeerID:  peermanagement.PeerID(peerID),
		Type:    message.TypeLedgerData,
		Payload: encodePayload(t, data),
	})
}

func TestTxSetIngress_RequestRecordedBeforeNetworkSend(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}), withoutIdentity())
	var observed bool
	f.net.requestTxSet = func(id consensus.TxSetID) error {
		state, ok := f.router.txSetAcquirer.state(id)
		observed = ok && state.txMap == nil && !state.done
		return nil
	}
	id := consensus.TxSetID{0x91}

	require.NoError(t, f.adaptor.RequestTxSet(id))
	require.True(t, observed, "request intent must exist before TMGetLedger is emitted")
	require.Equal(t, 1, f.net.count("RequestTxSet"))
}

func TestTxSetIngress_ZeroSetAvailableWithoutNetworkRequest(t *testing.T) {
	net := &fakeNetwork{}
	a := New(Config{Sender: net})

	local, err := a.BuildTxSet([][]byte{makeBlob(0x51)})
	require.NoError(t, err)
	require.NotEqual(t, consensus.TxSetID{}, local.ID(),
		"fixture represents our non-empty consensus position")

	peerSet, err := a.GetTxSet(consensus.TxSetID{})
	require.NoError(t, err)
	require.NotNil(t, peerSet)
	require.Zero(t, peerSet.Size(), "a peer's zero position is the canonical empty set")

	require.NoError(t, a.RequestTxSet(consensus.TxSetID{}))
	require.Zero(t, net.count("RequestTxSet"), "the canonical zero set must never start network acquisition")
}

func TestTxSetIngress_RepeatedRequestJoinsAcquisition(t *testing.T) {
	_, rawID, nodes := buildTxSetForTest(t, 8)
	id := consensus.TxSetID(rawID)
	root := [][]byte{make([]byte, shamap.NodeIDSize)}

	t.Run("running", func(t *testing.T) {
		f := newRouterFixture(t, withEngine(&mockEngine{}))
		for range 3 {
			require.NoError(t, f.adaptor.RequestTxSet(id))
		}
		require.Equal(t, 1, f.net.count("RequestTxSet"))
		require.Empty(t, txSetNodeRequests(f.net))
	})

	t.Run("revived", func(t *testing.T) {
		f := newRouterFixture(t, withEngine(&mockEngine{}))
		require.NoError(t, f.adaptor.RequestTxSet(id))
		withRetryKnobs(f.router.txSetAcquirer, 0, 2, 3, func() {
			for range 3 {
				f.router.maintenanceTick()
			}
			state, _ := f.router.txSetAcquirer.state(id)
			require.True(t, state.done)
			asked := len(txSetNodeRequests(f.net))

			require.NoError(t, f.adaptor.RequestTxSet(id))
			require.Equal(t, 1, f.net.count("RequestTxSet"))
			f.router.maintenanceTick()
			require.Len(t, txSetNodeRequests(f.net), asked+1)
			require.Equal(t, root, lastTxSetNodeRequest(t, f.net).nodes)
		})
	})

	t.Run("completed", func(t *testing.T) {
		engine := &mockEngine{}
		f := newRouterFixture(t, withEngine(engine))
		require.NoError(t, f.adaptor.RequestTxSet(id))
		f.router.txSetAcquirer.HandleData(ldFromWire(rawID, nodes), 4, true)
		require.Equal(t, []consensus.TxSetID{id}, recordedHaveSetTxSets(engine))
		require.NoError(t, f.adaptor.RequestTxSet(id))
		require.Equal(t, 1, f.net.count("RequestTxSet"))
		require.Empty(t, txSetNodeRequests(f.net))
	})
}

func TestTxSetIngress_AnnouncingPeerIsAskedForMissingRoot(t *testing.T) {
	_, rawID, nodes := buildTxSetForTest(t, 8)
	id := consensus.TxSetID(rawID)
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	announce := func(peer peermanagement.PeerID) {
		f.router.handleMessage(&peermanagement.InboundMessage{
			PeerID:  peer,
			Type:    message.TypeHaveSet,
			Payload: encodePayload(t, HaveSetToMessage(id, message.TxSetStatusHave)),
		})
	}
	announce(7)
	require.Empty(t, txSetNodeRequests(f.net))

	require.NoError(t, f.adaptor.RequestTxSet(id))
	announce(8)
	request := lastTxSetNodeRequest(t, f.net)
	require.Equal(t, uint64(8), request.peer)
	require.Equal(t, [32]byte(id), request.hash)
	require.Equal(t, [][]byte{make([]byte, shamap.NodeIDSize)}, request.nodes)
	require.False(t, request.indirect)

	f.router.txSetAcquirer.HandleData(ldFromWire(rawID, nodes[:1]), 8, true)
	asked := len(txSetNodeRequests(f.net))
	announce(9)
	require.Len(t, txSetNodeRequests(f.net), asked)
}

// Ledger-data dispatch charges a reply without nodes before the acquirer sees
// it, and routes every other candidate-set reply to the acquirer, which drops
// unsolicited data without a charge.
func TestTxSetIngress_DispatchRoutesCandidateSets(t *testing.T) {
	_, unsolicitedID, unsolicitedNodes := buildTxSetForTest(t, 4)
	tests := []struct {
		name      string
		id        consensus.TxSetID
		requested bool
		nodes     []message.LedgerNode
		reason    string
	}{
		{name: "empty reply", id: consensus.TxSetID{3, 0xa5}, requested: true, reason: "ledger-data-count"},
		{
			name:  "unsolicited set",
			id:    unsolicitedID,
			nodes: ldFromWire(unsolicitedID, unsolicitedNodes).Nodes,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			engine := &mockEngine{}
			f := newRouterFixture(t, withEngine(engine), withoutIdentity(), withHeaderRequests())
			if test.requested {
				f.router.txSetAcquirer.StillNeeded(test.id)
			}

			deliverTxSetData(t, f.router, 22, &message.LedgerData{
				LedgerHash: test.id[:],
				InfoType:   message.LedgerInfoTsCandidate,
				Nodes:      test.nodes,
			})

			if test.reason == "" {
				assert.Empty(t, f.net.badData())
			} else {
				assert.Equal(t, []badDataCall{{peerID: 22, reason: test.reason}}, f.net.badData())
			}
			state, tracked := f.router.txSetAcquirer.state(test.id)
			assert.Equal(t, test.requested, tracked)
			assert.Nil(t, state.txMap, "rejected framing must not allocate a SHAMap")
			engine.mu.Lock()
			defer engine.mu.Unlock()
			assert.Empty(t, engine.txSets, "rejected data must not reach Engine.OnTxSet")
		})
	}
}

// Issue #724: tx-set acquisition must keep re-requesting missing nodes on a
// timer even when no further TMLedgerData arrives. The inbound path
// (HandleData) only fires on an arriving response; if the serving peer
// falls silent mid-acquire, maintenanceTick's tx-set Tick is the only thing
// that re-drives the request — mirroring rippled's
// TransactionAcquire::onTimer.
func TestTxSetAcquire_TimerRetriggersWhenInboundQuiet(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	f.router.txSetAcquirer.StillNeeded(txSetID)

	// MinInterval=0 so each tick is eligible to fire (no production wait).
	withRetryKnobs(f.router.txSetAcquirer, 0, 20, 3, func() {
		// First inbound response: creates the acquire (root only → incomplete)
		// and issues the inbound missing-nodes request.
		f.router.txSetAcquirer.HandleData(ld, 4, true)
		firstN := len(txSetNodeRequests(f.net))
		require.GreaterOrEqual(t, firstN, 1, "inbound path issues the first missing-nodes request")

		f.router.maintenanceTick()
		require.Len(t, txSetNodeRequests(f.net), firstN, "the first tick observes progress")

		f.router.maintenanceTick()
		require.Greater(t, len(txSetNodeRequests(f.net)), firstN,
			"timer must re-request missing nodes when inbound responses stop (issue #724)")

		// And it keeps re-driving on subsequent ticks while still incomplete.
		n2 := len(txSetNodeRequests(f.net))
		f.router.maintenanceTick()
		require.Greater(t, len(txSetNodeRequests(f.net)), n2,
			"timer keeps re-requesting each tick until the acquire completes or hits the cap")

		require.Equal(t, txSetID, consensus.TxSetID(lastTxSetNodeRequest(t, f.net).hash), "re-request targets the same tx-set")
		require.NotEmpty(t, lastTxSetNodeRequest(t, f.net).nodes, "re-request carries the missing node IDs")
	})
}
