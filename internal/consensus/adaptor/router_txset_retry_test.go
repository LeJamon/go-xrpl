package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// txSetNodeRequests returns the broadcast and unicast tx-set missing-node
// requests in call order.
func txSetNodeRequests(net *fakeNetwork) []netCall {
	return net.calls("RequestTxSetMissingNodes", "RequestTxSetMissingNodesFromPeer")
}

func lastTxSetNodeRequest(t *testing.T, net *fakeNetwork) netCall {
	t.Helper()
	reqs := txSetNodeRequests(net)
	require.NotEmpty(t, reqs)
	return reqs[len(reqs)-1]
}

func newRetryRouter(t *testing.T) (*Router, *fakeNetwork) {
	t.Helper()
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	return f.router, f.net
}

// rootOnlyTxSetLedgerData returns a TMLedgerData carrying ONLY the
// SHAMap root node of a tx-set whose remaining nodes are NOT included.
// Feeding this to handleTxSetData adds the root and leaves the SHAMap
// incomplete, which forces the FinishSync-fails-then-retry branch —
// the exact code path issue #420 targets. AddRootNode succeeds so this
// reply counts as "progress" per the rippled-aligned takeNodes
// semantics (TransactionAcquire.cpp:194-226).
func rootOnlyTxSetLedgerData(t *testing.T, leafCount int) (*message.LedgerData, consensus.TxSetID) {
	t.Helper()
	_, txSetID, wireNodes := buildTxSetForTest(t, leafCount)
	require.Greater(t, len(wireNodes), 1, "tx-set must have non-root nodes so the consumer enters the retry branch")
	rootNode := wireNodes[0]
	ld := &message.LedgerData{
		InfoType:   message.LedgerInfoTsCandidate,
		LedgerHash: txSetID[:],
		Nodes: []message.LedgerNode{
			{NodeID: rootNode.NodeID, NodeData: rootNode.Data},
		},
	}
	return ld, consensus.TxSetID(txSetID)
}

// emptyTxSetLedgerData returns a TMLedgerData for txSetID carrying no
// nodes at all. Used to drive the non-progress branch once state
// already exists from a prior reply: rootAccepted stays false and
// added stays 0, so the peer's non-progress counter increments.
func emptyTxSetLedgerData(txSetID consensus.TxSetID) *message.LedgerData {
	return &message.LedgerData{
		InfoType:   message.LedgerInfoTsCandidate,
		LedgerHash: txSetID[:],
		Nodes:      nil,
	}
}

// withRetryKnobs overrides this router's tx-set acquire retry knobs for
// the duration of fn so tests run instantly instead of waiting for the
// production 250 ms cadence window. Restores prior values on return.
func withRetryKnobs(router *Router, minInterval time.Duration, maxStallTicks, peerThreshold int, fn func()) {
	prev := router.txSetRetryKnobs
	router.setTxSetRetryKnobsForTest(txSetRetryKnobs{
		MinInterval:              minInterval,
		NormalTimeouts:           1,
		MaxStallTicks:            maxStallTicks,
		PeerNonProgressThreshold: peerThreshold,
	})
	defer router.setTxSetRetryKnobsForTest(prev)
	fn()
}

// TestTxSetRetry_NoProgressReplyDefersToTimer pins the pipelining-model
// anti-storm guard. A PROGRESSING reply re-requests immediately (RTT is
// the rate limiter), but a NON-progress reply must NOT re-request inline —
// otherwise a junk/empty-reply peer amplifies into a broadcast storm. The
// 250ms stall timer, not the inbound path, drives re-requests once a peer
// goes quiet.
func TestTxSetRetry_NoProgressReplyDefersToTimer(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	withRetryKnobs(f.router, 0, 1_000_000, 1_000_000, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)

		// A progressing (root) reply pipelines exactly one request.
		f.router.handleTxSetData(ld, 1)
		require.Equal(t, 1, len(txSetNodeRequests(f.net)),
			"a progressing reply must pipeline exactly one missing-nodes request")

		// An empty reply makes no progress → must NOT re-request inline.
		f.router.handleTxSetData(emptyTxSetLedgerData(txSetID), 1)
		assert.Equal(t, 1, len(txSetNodeRequests(f.net)),
			"a non-progress reply must defer to the stall timer, not re-request inline")
	})
}

func TestTxSetRetry_InboundProgressNeverGivesUp(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	// MaxStallTicks deliberately small: if the inbound path fed stall
	// telemetry it would trip and delete the acquire.
	withRetryKnobs(f.router, 0, 3, 1_000_000, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)
		f.router.txSetAcquire[txSetID].stallTicks = 2

		const replies = 25
		for i := range replies {
			f.router.handleTxSetData(ld, uint64(i+1))
		}
		require.Equal(t, replies, len(txSetNodeRequests(f.net)),
			"every progressing inbound reply must pipeline a request — no inbound give-up cap")

		f.router.txSetAcquireMu.Lock()
		state, tracked := f.router.txSetAcquire[txSetID]
		stall, dormant := 0, false
		if tracked {
			stall, dormant = state.stallTicks, state.dormant
		}
		f.router.txSetAcquireMu.Unlock()
		require.True(t, tracked, "a progressing acquire is never deleted by the inbound path")
		assert.Equal(t, 2, stall, "progressing replies preserve accumulated timeout history")
		assert.False(t, dormant, "a progressing acquire never goes dormant")
	})
}

// TestTxSetRetry_DeprioritizesNonProgressingPeer pins per-peer
// exclusion. A peer that returns PeerNonProgressThreshold
// non-progressing replies in a row is dropped from the next
// missing-nodes broadcast via the excluded map. Under the pipelining
// model, non-progress replies no longer re-request inline (they defer
// to the timer), so the exclusion surfaces on the timer's re-request.
// Non-progress matches rippled's takeNodes invalid() branch: a reply
// that adds neither root nor non-root nodes.
func TestTxSetRetry_DeprioritizesNonProgressingPeer(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	const threshold = 2
	withRetryKnobs(f.router, 0, 1_000_000, threshold, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)
		noProgressLD := emptyTxSetLedgerData(txSetID)
		const badPeer = uint64(7)

		// Root-only reply creates state and pipelines one request (root add
		// counts as progress, so the per-peer counter stays at 0).
		f.router.handleTxSetData(ld, badPeer)
		require.Equal(t, 1, len(txSetNodeRequests(f.net)))
		assert.Empty(t, lastTxSetNodeRequest(t, f.net).excluded,
			"first broadcast must carry no exclusions")

		// Two non-progress replies bump counter[badPeer] to threshold.
		// Neither re-requests inline (deferred to the timer).
		f.router.handleTxSetData(noProgressLD, badPeer)
		f.router.handleTxSetData(noProgressLD, badPeer)
		require.Equal(t, 1, len(txSetNodeRequests(f.net)),
			"non-progress replies must not re-request inline")

		// The stall timer now re-requests and must route around badPeer.
		f.router.retryStalledTxSetAcquires()
		require.Equal(t, 2, len(txSetNodeRequests(f.net)), "timer re-requests once the peer goes quiet")
		require.NotNil(t, lastTxSetNodeRequest(t, f.net).excluded)
		assert.Truef(t, lastTxSetNodeRequest(t, f.net).excluded[badPeer],
			"peer %d should be excluded once non-progress count reaches threshold (%d)",
			badPeer, threshold)
	})
}

// TestTxSetRetry_ProgressResetsNonProgressCounter pins that a peer
// reply that DOES extend the SHAMap resets that peer's non-progress
// counter, so a transient stretch of empty replies doesn't permanently
// banish a recovered peer. The exclusion decision is observed on the
// timer's re-request (the inbound non-progress path no longer broadcasts).
func TestTxSetRetry_ProgressResetsNonProgressCounter(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	const threshold = 2
	withRetryKnobs(f.router, 0, 1_000_000, threshold, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)
		noProgressLD := emptyTxSetLedgerData(txSetID)
		const peer = uint64(11)

		// Root reply creates state (progress).
		f.router.handleTxSetData(ld, peer)
		require.Equal(t, 1, len(txSetNodeRequests(f.net)))

		// Non-progress reply — counter[peer] = 1.
		f.router.handleTxSetData(noProgressLD, peer)

		// Progress reply: same root (ErrRootAlreadySet still counts as
		// rootAccepted=true) — resets counter[peer] to 0 and pipelines
		// another request.
		f.router.handleTxSetData(ld, peer)
		require.Equal(t, 2, len(txSetNodeRequests(f.net)))

		// One further non-progress reply — counter[peer] = 1 again (< threshold).
		f.router.handleTxSetData(noProgressLD, peer)

		// The timer re-requests; peer must NOT be excluded (1 < 2), proving
		// the intervening progress reply reset the counter.
		f.router.retryStalledTxSetAcquires()
		require.Equal(t, 3, len(txSetNodeRequests(f.net)))
		assert.Falsef(t, lastTxSetNodeRequest(t, f.net).excluded[peer],
			"progress reset the non-progress counter; one further empty reply "+
				"should not be enough to exclude the peer")
	})
}

// TestTxSetRetry_BadNonRootInvalidatesWholeReply pins the
// rippled-faithful takeNodes useful() semantics (M1 from PR #454
// review). A reply that adds a valid root but ALSO carries any
// non-root node that fails to parse / be added must NOT count as
// progress for the peer that sent it — mirrors rippled's
// TransactionAcquire.cpp:217-220 where one bad non-root short-circuits
// the whole reply to invalid() and the caller charges feeUselessData
// (InboundTransactions.cpp:177-178). Without this, a peer trickling
// one valid node alongside junk pins its non-progress counter at zero
// forever and is never de-prioritized by the per-peer threshold.
func TestTxSetRetry_BadNonRootInvalidatesWholeReply(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	const threshold = 2
	withRetryKnobs(f.router, 0, 1_000_000, threshold, func() {
		_, txSetID, wireNodes := buildTxSetForTest(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)
		rootNode := wireNodes[0]
		require.Greater(t, len(wireNodes), 1)

		nonRootID := wireNodes[1].NodeID
		rootPlusJunkLD := &message.LedgerData{
			InfoType:   message.LedgerInfoTsCandidate,
			LedgerHash: txSetID[:],
			Nodes: []message.LedgerNode{
				{NodeID: rootNode.NodeID, NodeData: rootNode.Data},
				{NodeID: nonRootID, NodeData: mismatchedInnerNode(t)},
			},
		}
		const badPeer = uint64(42)

		// Reply 1: root accepted but junk non-root → replyValid=false → the
		// whole reply is non-progress. State is created (root added) but no
		// inline re-request; counter[badPeer] = 1.
		f.router.handleTxSetData(rootPlusJunkLD, badPeer)
		require.Equal(t, 0, len(txSetNodeRequests(f.net)),
			"a junk-non-root reply is non-progress → no inline re-request")

		// Reply 2: same shape → counter[badPeer] = 2 (== threshold).
		f.router.handleTxSetData(rootPlusJunkLD, badPeer)
		require.Equal(t, 0, len(txSetNodeRequests(f.net)))

		// The stall timer now re-requests and must exclude badPeer: the junk
		// non-root invalidated the whole reply, so the root-add alone did NOT
		// keep the counter pinned at zero.
		f.router.retryStalledTxSetAcquires()
		require.Equal(t, 1, len(txSetNodeRequests(f.net)))
		require.NotNil(t, lastTxSetNodeRequest(t, f.net).excluded,
			"timer re-request after two bad-non-root replies must exclude the peer")
		assert.Truef(t, lastTxSetNodeRequest(t, f.net).excluded[badPeer],
			"peer %d should be excluded — junk non-root must invalidate the whole reply, "+
				"NOT count as progress just because the root was accepted",
			badPeer)
	})
}

// TestTxSetRetry_StillNeededReArmsDormantAcquire pins the stillNeed
// re-arm at the new give-up boundary. Once the stall timer drives an
// acquire dormant (MaxStallTicks consecutive no-progress ticks), it stops
// re-requesting but KEEPS its partial map. A consensus re-ask
// (Adaptor.RequestTxSet → MarkTxSetStillNeeded) must clear the dormant
// latch so the very next timer tick resumes requesting instead of waiting
// out the 60s TTL — mirrors rippled's stillNeed reset.
func TestTxSetRetry_StillNeededReArmsDormantAcquire(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	const maxStall = 2
	withRetryKnobs(f.router, 0, maxStall, 1_000_000, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)

		// Progress reply creates the acquire and pipelines one request.
		f.router.handleTxSetData(ld, 1)
		require.Equal(t, 1, len(txSetNodeRequests(f.net)))

		// Drive consecutive no-progress timer ticks to dormancy.
		for range maxStall + 1 {
			f.router.retryStalledTxSetAcquires()
		}
		f.router.txSetAcquireMu.Lock()
		state, tracked := f.router.txSetAcquire[txSetID]
		dormant := tracked && state.dormant
		f.router.txSetAcquireMu.Unlock()
		require.True(t, tracked, "dormant acquire keeps its partial map (not deleted)")
		require.True(t, dormant, "acquire must be dormant after MaxStallTicks stall ticks")

		nAtDormant := len(txSetNodeRequests(f.net))
		// While dormant a further timer tick must not re-request.
		f.router.retryStalledTxSetAcquires()
		require.Equal(t, nAtDormant, len(txSetNodeRequests(f.net)), "dormant acquire must not re-request")

		// stillNeed re-arm via consensus re-ask, then a timer tick resumes.
		require.NoError(t, f.router.adaptor.RequestTxSet(txSetID))
		f.router.retryStalledTxSetAcquires()
		assert.Greater(t, len(txSetNodeRequests(f.net)), nAtDormant,
			"after stillNeed re-arm the next timer tick must resume requesting "+
				"instead of being silenced until the TTL sweep")
	})
}

func TestTxSetRetry_StillNeededRecordsRequestedTxSet(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	var unknownID consensus.TxSetID
	unknownID[0] = 0xab

	f.router.MarkTxSetStillNeeded(unknownID)

	f.router.txSetAcquireMu.Lock()
	state, exists := f.router.txSetAcquire[unknownID]
	f.router.txSetAcquireMu.Unlock()
	require.True(t, exists, "the request hook must record the tx-set before the request is sent")
	assert.Nil(t, state.txMap, "recording intent must not allocate a SHAMap before data arrives")
	assert.False(t, state.done)
}

// TestTxSetRetry_QueryTypeEscalation pins issue #977's requester-side
// escalation for tx-set acquisition: the first (inbound-driven)
// missing-nodes request is direct (query_type absent, non-relayable),
// while requests issued after the stall timer fires carry indirect=true
// (query_type=qtINDIRECT) so peers relay them on our behalf. Once the
// acquisition has timed out, the latch holds: later inbound-driven
// requests stay indirect too — mirroring rippled's TransactionAcquire
// timeouts_ != 0 gate (TransactionAcquire.cpp:133,164), which is a
// per-acquisition latch, not a per-request flag.
func TestTxSetRetry_QueryTypeEscalation(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	// MinInterval=0 so neither the inbound throttle nor the timer skip
	// fires; high attempt cap so nothing is dropped mid-test.
	withRetryKnobs(f.router, 0, 1_000_000, 1_000_000, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		f.router.MarkTxSetStillNeeded(txSetID)

		// First attempt is inbound-driven, before any timeout → direct.
		f.router.handleTxSetData(ld, 1)
		require.Equal(t, 1, len(txSetNodeRequests(f.net)), "first reply must broadcast once")
		assert.False(t, txSetNodeRequests(f.net)[0].indirect,
			"first-attempt request must NOT carry query_type (directly routed)")

		// The stall timer firing IS the timeout signal → indirect, and it
		// latches the acquisition into the aggressive (relayable) mode.
		f.router.retryStalledTxSetAcquires()
		require.Equal(t, 2, len(txSetNodeRequests(f.net)), "stall timer must re-request missing nodes")
		assert.True(t, txSetNodeRequests(f.net)[1].indirect,
			"timer re-trigger is post-stall, so its request must carry query_type=qtINDIRECT")

		// Latch: a further inbound-driven request after the timeout stays
		// indirect (rippled re-triggers with query_type set on every reply
		// once timeouts_ != 0, not just on the timeout itself).
		f.router.handleTxSetData(ld, 1)
		require.Equal(t, 3, len(txSetNodeRequests(f.net)))
		assert.True(t, txSetNodeRequests(f.net)[2].indirect,
			"after the acquisition has timed out once, subsequent requests stay indirect (latch)")
	})
}
