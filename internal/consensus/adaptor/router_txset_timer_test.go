package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

// Issue #724: tx-set acquisition must keep re-requesting missing nodes on a
// timer even when no further TMLedgerData arrives. The inbound path
// (handleTxSetData) only fires on an arriving response; if the serving peer
// falls silent mid-acquire, maintenanceTick's retryStalledTxSetAcquires is
// the only thing that re-drives the request — mirroring rippled's
// TransactionAcquire::onTimer.

// When inbound responses stop, the timer re-requests the still-missing nodes
// on each tick while the acquire is incomplete.
func TestTxSetAcquire_TimerRetriggersWhenInboundQuiet(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(txSetID)

	// MinInterval=0 so each tick is eligible to fire (no production wait).
	withRetryKnobs(f.router, 0, 20, 3, func() {
		// First inbound response: creates the acquire (root only → incomplete)
		// and issues the inbound missing-nodes request.
		f.router.handleTxSetData(ld, 4)
		firstN := len(txSetNodeRequests(f.net))
		require.GreaterOrEqual(t, firstN, 1, "inbound path issues the first missing-nodes request")

		// Peer goes silent. The timer must re-request without any new inbound.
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

func TestTxSetAcquire_InitialRequestDefersRetryMaintenance(t *testing.T) {
	for _, test := range []struct {
		name         string
		dormant      bool
		wantTimeouts int
	}{
		{name: "new"},
		{name: "revived", dormant: true, wantTimeouts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRouterFixture(t, withEngine(&mockEngine{}))
			id := consensus.TxSetID{0x70, byte(len(test.name))}
			if test.dormant {
				f.router.MarkTxSetStillNeeded(id)
				f.router.txSetAcquireMu.Lock()
				state := f.router.txSetAcquire[id]
				state.done = true
				state.dormant = true
				state.stallTicks = 7
				state.lastRequest = time.Time{}
				f.router.txSetAcquireMu.Unlock()
			}

			before := time.Now()
			withRetryKnobs(f.router, time.Hour, 20, 3, func() {
				require.NoError(t, f.router.adaptor.RequestTxSet(id))
				f.router.retryStalledTxSetAcquires()
			})

			f.router.txSetAcquireMu.Lock()
			state := f.router.txSetAcquire[id]
			require.NotNil(t, state)
			require.False(t, state.lastRequest.Before(before))
			require.Equal(t, test.wantTimeouts, state.stallTicks,
				"stillNeed clamps prior timeouts and maintenance inside MinInterval consumes none")
			f.router.txSetAcquireMu.Unlock()
			require.Zero(t, len(txSetNodeRequests(f.net)),
				"maintenance inside MinInterval must not send a missing-node request")
		})
	}
}

func TestTxSetAcquire_TimerFinalizesCompleteMapAfterInvalidTrailingNode(t *testing.T) {
	engine := &mockEngine{}
	f := newRouterFixture(t, withEngine(engine))
	_, rawID, wireNodes := buildTxSetForTest(t, 8)
	id := consensus.TxSetID(rawID)
	require.Greater(t, len(wireNodes), 1)

	usedBranches := make(map[byte]bool)
	for _, node := range wireNodes[1:] {
		if len(node.NodeID) == shamap.NodeIDSize && node.NodeID[32] == 1 {
			usedBranches[node.NodeID[0]>>4] = true
		}
	}
	var emptyBranch byte
	foundEmpty := false
	for branch := byte(0); branch < shamap.BranchFactor; branch++ {
		if !usedBranches[branch] {
			emptyBranch = branch
			foundEmpty = true
			break
		}
	}
	require.True(t, foundEmpty)
	badNodeIDBytes := make([]byte, shamap.NodeIDSize)
	badNodeIDBytes[0] = emptyBranch << 4
	badNodeIDBytes[shamap.NodeIDSize-1] = 1
	badNodeID, err := shamap.ParseNodeID(badNodeIDBytes)
	require.NoError(t, err)

	reply := ldFromWire(rawID, wireNodes)
	reply.Nodes = append(reply.Nodes, message.LedgerNode{
		NodeID:   badNodeID.Bytes(),
		NodeData: mismatchedInnerNode(t),
	})
	f.router.MarkTxSetStillNeeded(id)

	withRetryKnobs(f.router, 0, 20, 3, func() {
		f.router.handleTxSetData(reply, 71)
		engine.mu.Lock()
		require.Empty(t, engine.txSets, "invalid reply returns before finalization")
		engine.mu.Unlock()

		f.router.retryStalledTxSetAcquires()
	})

	engine.mu.Lock()
	defer engine.mu.Unlock()
	require.Equal(t, []consensus.TxSetID{id}, engine.txSets,
		"the retry driver must finalize a complete map left by an invalid trailing node")
}

func TestTxSetAcquire_TimerFailedMapIsRevivable(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, id := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(id)
	f.router.handleTxSetData(ld, 72)

	f.router.txSetAcquireMu.Lock()
	state := f.router.txSetAcquire[id]
	require.NotNil(t, state)
	require.NoError(t, state.txMap.SetImmutable())
	state.lastRequest = time.Time{}
	f.router.txSetAcquireMu.Unlock()

	before := len(txSetNodeRequests(f.net))
	withRetryKnobs(f.router, 0, 20, 3, func() {
		f.router.retryStalledTxSetAcquires()
		f.router.retryStalledTxSetAcquires()
	})

	f.router.txSetAcquireMu.Lock()
	assertState := f.router.txSetAcquire[id]
	require.NotNil(t, assertState)
	require.True(t, assertState.done, "a zero-frontier map that cannot FinishSync is failed")
	require.True(t, assertState.dormant, "failed maps wait for stillNeed before accepting more data")
	require.False(t, assertState.completed)
	f.router.txSetAcquireMu.Unlock()
	require.Equal(t, before, len(txSetNodeRequests(f.net)), "terminal maps must not spin requests")

	f.router.MarkTxSetStillNeeded(id)
	f.router.txSetAcquireMu.Lock()
	assertState = f.router.txSetAcquire[id]
	require.False(t, assertState.done, "stillNeed clears rippled's failed_ analogue")
	require.False(t, assertState.dormant)
	f.router.txSetAcquireMu.Unlock()
}

func TestTxSetAcquire_TimerMatchesRippledTimeoutCadence(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, id := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(id)
	f.router.setTxSetRetryKnobsForTest(txSetRetryKnobs{
		MinInterval:              0,
		NormalTimeouts:           4,
		MaxStallTicks:            20,
		PeerNonProgressThreshold: 3,
	})
	f.router.handleTxSetData(ld, 4)
	baseline := len(txSetNodeRequests(f.net))

	for range 3 {
		f.router.maintenanceTick()
	}
	require.Equal(t, baseline, len(txSetNodeRequests(f.net)), "timeouts 1-3 do not broadcast missing nodes")

	f.router.maintenanceTick()
	require.Equal(t, baseline+1, len(txSetNodeRequests(f.net)), "timeout 4 starts normal retries")
	require.True(t, lastTxSetNodeRequest(t, f.net).indirect)

	for range 16 {
		f.router.maintenanceTick()
	}
	atTwenty := len(txSetNodeRequests(f.net))
	require.Equal(t, baseline+17, atTwenty, "timeouts 4 through 20 all retry")

	f.router.maintenanceTick()
	require.Equal(t, atTwenty, len(txSetNodeRequests(f.net)), "timeout 21 fails without another retry")
	f.router.txSetAcquireMu.Lock()
	state := f.router.txSetAcquire[id]
	require.True(t, state.done)
	require.True(t, state.dormant)
	require.False(t, state.completed)
	f.router.txSetAcquireMu.Unlock()
}

// The timer respects the MinInterval cadence: an acquire whose inbound path
// just requested (fresh lastRequest) is not re-fired by a tick inside the
// window, mirroring rippled's 250ms TX_ACQUIRE_TIMEOUT spacing.
func TestTxSetAcquire_TimerRespectsMinInterval(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(txSetID)

	withRetryKnobs(f.router, time.Hour, 20, 3, func() {
		f.router.handleTxSetData(ld, 4)
		afterInbound := len(txSetNodeRequests(f.net))
		// lastRequest was just set; a tick inside the (1h) window must not fire.
		f.router.maintenanceTick()
		require.Equal(t, afterInbound, len(txSetNodeRequests(f.net)),
			"timer must not re-request inside the MinInterval cadence window")
	})
}

// Once MaxStallTicks consecutive no-progress ticks elapse, the timer stops
// re-requesting and marks the acquire dormant — but KEEPS its partial map,
// unlike the pre-pipelining model which deleted it. The retained map lets a
// consensus re-ask resume from where it left off; the TTL sweep reclaims a
// truly-abandoned entry (rippled's TransactionAcquire keeps mMap across
// retries and fails only after MAX_TIMEOUTS).
func TestTxSetAcquire_TimerGoesDormantAtMaxStallTicks(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(txSetID)

	withRetryKnobs(f.router, 0, 3, 3, func() {
		f.router.handleTxSetData(ld, 4)
		// Drive ticks well past the stall cap; the acquire must go dormant
		// (retained, not deleted) and re-requests must stop.
		for range 10 {
			f.router.maintenanceTick()
		}
		f.router.txSetAcquireMu.Lock()
		state, stillTracked := f.router.txSetAcquire[txSetID]
		dormant := stillTracked && state.dormant
		f.router.txSetAcquireMu.Unlock()
		require.True(t, stillTracked,
			"acquire must be RETAINED (partial map kept) after going dormant, not deleted")
		require.True(t, dormant, "acquire must be dormant after MaxStallTicks stall ticks")

		// No further re-requests once dormant.
		n := len(txSetNodeRequests(f.net))
		f.router.maintenanceTick()
		require.Equal(t, n, len(txSetNodeRequests(f.net)), "no re-requests after the acquire goes dormant")
	})
}

// The timer must not compound with an actively-progressing inbound path. While
// the inbound lastRequest is still fresh (inside the cadence window), repeated
// maintenance ticks add ZERO extra missing-nodes requests. This pins the
// anti-compounding invariant the timer relies on: the inbound path keeps
// lastRequest fresh while making progress, and the MinInterval gate keeps the
// timer out until responses actually stop.
func TestTxSetAcquire_TimerStaysOutWhileInboundFresh(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(txSetID)

	// Real (large) cadence window: the inbound request just set lastRequest, so
	// every tick below falls inside the window.
	withRetryKnobs(f.router, time.Hour, 20, 3, func() {
		f.router.handleTxSetData(ld, 4)
		afterInbound := len(txSetNodeRequests(f.net))
		require.GreaterOrEqual(t, afterInbound, 1, "inbound path issues the first request")

		for range 5 {
			f.router.maintenanceTick()
		}
		require.Equal(t, afterInbound, len(txSetNodeRequests(f.net)),
			"timer must add zero requests while the inbound lastRequest is fresh "+
				"(anti-compounding invariant)")
	})
}

// A given-up acquire is terminal to stragglers but revivable by consensus:
// after the timer drives it dormant (and latches it done), a straggler
// TMLedgerData for the same tx-set is DROPPED — it must not revive the acquire
// nor trigger a re-request (that recreate/re-request churn is what wedged the
// network). Only a consensus re-ask (MarkTxSetStillNeeded) clears the latch,
// after which the RETAINED partial map resumes — mirroring rippled's failed_
// latch that only stillNeed() clears.
func TestTxSetAcquire_GivenUpAcquireDropsStragglerRevivableByStillNeed(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	f.router.MarkTxSetStillNeeded(txSetID)

	withRetryKnobs(f.router, 0, 3, 3, func() {
		// Create the acquire, then drive ticks past the stall cap to dormancy.
		f.router.handleTxSetData(ld, 4)
		for range 10 {
			f.router.maintenanceTick()
		}
		f.router.txSetAcquireMu.Lock()
		state, tracked := f.router.txSetAcquire[txSetID]
		dormant := tracked && state.dormant
		done := tracked && state.done
		f.router.txSetAcquireMu.Unlock()
		require.True(t, tracked, "given-up acquire keeps its partial map (not deleted)")
		require.True(t, dormant, "acquire must be dormant after exceeding MaxStallTicks")
		require.True(t, done, "a given-up acquire is latched terminal so stragglers are dropped")

		n := len(txSetNodeRequests(f.net))

		// A straggler reply for the given-up set must be dropped: no revive, no
		// re-request.
		f.router.handleTxSetData(ld, 5)
		require.Equal(t, n, len(txSetNodeRequests(f.net)),
			"a straggler for a given-up acquire must be dropped, not re-request")
		f.router.txSetAcquireMu.Lock()
		state, tracked = f.router.txSetAcquire[txSetID]
		stillDormant := tracked && state.dormant
		f.router.txSetAcquireMu.Unlock()
		require.True(t, tracked, "the acquire remains tracked after the dropped straggler")
		require.True(t, stillDormant, "a straggler must not revive a given-up acquire")

		// Consensus re-asks (stillNeed): the acquire wakes and the next timer
		// tick resumes requesting from the retained partial map.
		f.router.MarkTxSetStillNeeded(txSetID)
		f.router.maintenanceTick()
		require.Greater(t, len(txSetNodeRequests(f.net)), n,
			"after a stillNeed re-ask the acquire resumes from its retained map")
		f.router.txSetAcquireMu.Lock()
		state, tracked = f.router.txSetAcquire[txSetID]
		revivedDormant := tracked && state.dormant
		f.router.txSetAcquireMu.Unlock()
		require.True(t, tracked, "the acquire remains tracked after revival")
		require.False(t, revivedDormant, "stillNeed must clear the dormant latch")
	})
}
