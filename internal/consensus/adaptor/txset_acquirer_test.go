package adaptor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// txSetHarness drives a bare txSetAcquirer. Its network records requests and
// charges, delivered records the sets handed to consensus, and the local
// transaction pool is empty.
type txSetHarness struct {
	*txSetAcquirer
	net       *fakeNetwork
	delivered []consensus.TxSetID
}

func newTxSetHarness() *txSetHarness {
	h := &txSetHarness{net: &fakeNetwork{}}
	h.txSetAcquirer = newTxSetAcquirer(txSetAcquirerConfig{
		network:    h.net,
		chargePeer: h.net.IncPeerBadData,
		localTx: func(consensus.TxID) ([]byte, error) {
			return nil, errors.New("transaction not found")
		},
		deliver: func(id consensus.TxSetID, _ [][]byte) { h.delivered = append(h.delivered, id) },
		learn:   func(txSetLearnJob) {},
		now:     time.Now,
		logger:  slog.New(slog.DiscardHandler),
	})
	return h
}

func (h *txSetHarness) HandleData(ld *message.LedgerData, peer uint64) {
	h.txSetAcquirer.HandleData(ld, peer, true)
}

// state returns a snapshot of id's acquisition.
func (a *txSetAcquirer) state(id consensus.TxSetID) (txSetAcquireState, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, ok := a.acquires[id]
	if !ok {
		return txSetAcquireState{}, false
	}
	return *state, true
}

func (a *txSetAcquirer) retained() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.txSetRetainedBytesLocked()
}

func (a *txSetAcquirer) setKnobs(knobs txSetRetryKnobs) txSetRetryKnobs {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev := a.knobs
	a.knobs = knobs
	return prev
}

// withRetryKnobs lowers a's retry knobs for the duration of fn so tests run
// instantly instead of waiting for the production 250 ms cadence window.
func withRetryKnobs(a *txSetAcquirer, minInterval time.Duration, maxStallTicks, peerThreshold int, fn func()) {
	prev := a.setKnobs(txSetRetryKnobs{
		MinInterval:              minInterval,
		NormalTimeouts:           1,
		MaxStallTicks:            maxStallTicks,
		PeerNonProgressThreshold: peerThreshold,
	})
	defer a.setKnobs(prev)
	fn()
}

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

// ldFromWire builds a liTS_CANDIDATE reply carrying the given SHAMap wire nodes.
func ldFromWire(txSetID [32]byte, nodes []shamap.WireNode) *message.LedgerData {
	lns := make([]message.LedgerNode, 0, len(nodes))
	for _, w := range nodes {
		lns = append(lns, message.LedgerNode{NodeID: w.NodeID, NodeData: w.Data})
	}
	return &message.LedgerData{
		InfoType:   message.LedgerInfoTsCandidate,
		LedgerHash: txSetID[:],
		Nodes:      lns,
	}
}

// rootOnlyTxSetLedgerData returns a TMLedgerData carrying ONLY the
// SHAMap root node of a tx-set whose remaining nodes are NOT included.
// Feeding this to HandleData adds the root and leaves the SHAMap
// incomplete, which forces the FinishSync-fails-then-retry branch —
// the exact code path issue #420 targets. AddRootNode succeeds so this
// reply counts as "progress" per the rippled-aligned takeNodes
// semantics (TransactionAcquire.cpp:194-226).
func rootOnlyTxSetLedgerData(t *testing.T, leafCount int) (*message.LedgerData, consensus.TxSetID) {
	t.Helper()
	_, txSetID, wireNodes := buildTxSetForTest(t, leafCount)
	require.Greater(t, len(wireNodes), 1, "tx-set must have non-root nodes so the consumer enters the retry branch")
	return ldFromWire(txSetID, wireNodes[:1]), consensus.TxSetID(txSetID)
}

// emptyTxSetLedgerData returns a TMLedgerData for txSetID carrying no
// nodes at all. Used to drive the non-progress branch once state
// already exists from a prior reply: rootAdded stays false and
// added stays 0, so the peer's non-progress counter increments.
func emptyTxSetLedgerData(txSetID consensus.TxSetID) *message.LedgerData {
	return &message.LedgerData{
		InfoType:   message.LedgerInfoTsCandidate,
		LedgerHash: txSetID[:],
	}
}

// buildLargeTxSet builds a tx-set of n distinct synthetic tx blobs and
// returns its canonical ID plus a NodeID→wire-data index used to serve
// missing-node requests back to the requestor (the server half of an
// acquisition round-trip).
func buildLargeTxSet(t *testing.T, n int) (consensus.TxSetID, map[string][]byte) {
	t.Helper()
	blobs := make([][]byte, n)
	for i := range blobs {
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[:8], uint64(i)+1)
		binary.BigEndian.PutUint64(b[8:], uint64(i)*2654435761+0x9e3779b9)
		blobs[i] = b
	}
	ts, err := newTxSet(blobs)
	require.NoError(t, err)
	require.Equal(t, n, ts.Size(), "synthetic blobs must all be distinct")
	wire, err := ts.shamap().WalkWireNodes()
	require.NoError(t, err)
	byID := make(map[string][]byte, len(wire))
	for _, w := range wire {
		byID[string(w.NodeID)] = w.Data
	}
	return ts.ID(), byID
}

func resourceTxSetID(value byte) consensus.TxSetID {
	var id consensus.TxSetID
	id[0] = value
	return id
}

func resourceLedgerData(id consensus.TxSetID, nodes []message.LedgerNode) *message.LedgerData {
	return &message.LedgerData{
		LedgerHash: append([]byte(nil), id[:]...),
		Nodes:      nodes,
	}
}

func resourceAcquireState(t *testing.T, retained int64) *txSetAcquireState {
	t.Helper()
	txMap := shamap.New(shamap.TypeTransaction)
	require.NoError(t, txMap.StartSync())
	return &txSetAcquireState{
		txMap:           txMap,
		startedAt:       time.Now(),
		lastUpdate:      time.Now(),
		retainedBytes:   retained,
		peerNonProgress: make(map[uint64]int),
	}
}

// TestTxSetAcquire_PipelinesOnProgressAtRTT is the core throughput fix: a
// large tx-set fetched in 256-node batches must re-request the next batch
// IMMEDIATELY on each progressing reply (rate-limited only by the RTT), not
// throttled to one request per MinInterval. It pins:
//
//	(a) each progressing batch pipelines exactly one more request, so the
//	    acquire completes in ~#batches requests despite a huge MinInterval;
//	(b) stallTicks stays 0 across a steadily-progressing acquire;
//	(c) a Tick mid-acquire does NOT delete the partial map (the timer skips
//	    an actively-progressing acquire).
//
// Mirrors rippled's TransactionAcquire::takeNodes → trigger(peer) on every
// onLedgerData.
func TestTxSetAcquire_PipelinesOnProgressAtRTT(t *testing.T) {
	h := newTxSetHarness()

	const leaves = 4000
	txSetID, byID := buildLargeTxSet(t, leaves)
	require.Greater(t, len(byID), 256, "fixture must need multiple 256-node batches")

	// serveMissing returns a liTS_CANDIDATE reply carrying up to max of the
	// requested node IDs, sourced from the canonical tx-set — the server
	// half of an acquisition round-trip.
	serveMissing := func(ids [][]byte, max int) *message.LedgerData {
		if len(ids) > max {
			ids = ids[:max]
		}
		nodes := make([]message.LedgerNode, 0, len(ids))
		for _, id := range ids {
			data, ok := byID[string(id)]
			require.Truef(t, ok, "requested node %x must exist in the source tx-set", id)
			nodes = append(nodes, message.LedgerNode{
				NodeID:   append([]byte(nil), id...),
				NodeData: append([]byte(nil), data...),
			})
		}
		return &message.LedgerData{
			InfoType:   message.LedgerInfoTsCandidate,
			LedgerHash: txSetID[:],
			Nodes:      nodes,
		}
	}

	missingIDs := func() [][]byte {
		state, ok := h.state(txSetID)
		if !ok {
			return nil
		}
		return missingNodeIDs(state.txMap.GetMissingNodes(256, nil))
	}

	// Completion latches the entry done and RETAINS it (stragglers are
	// dropped) rather than deleting it, so completion is observed via the
	// done flag.
	doneSnapshot := func() bool {
		state, ok := h.state(txSetID)
		return ok && state.done
	}

	// MinInterval is deliberately HUGE: if the inbound path still consulted
	// it, only the first batch would ever re-request and the acquire would
	// never complete. The pipelining model ignores it for progressing
	// replies. MaxStallTicks is small so any regression to timer-driven
	// give-up would surface as a premature dormancy.
	withRetryKnobs(h.txSetAcquirer, time.Hour, 3, 1_000_000, func() {
		h.StillNeeded(txSetID)
		// Batch 0: the root. A progressing root reply pipelines exactly one
		// missing-nodes request immediately.
		rootID := make([]byte, 33)
		h.HandleData(serveMissing([][]byte{rootID}, 256), 1)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)),
			"root reply must pipeline exactly one missing-nodes request")

		requestsAtLastProgress := 1
		firedMidTick := false
		for step := 0; step < 10*leaves; step++ {
			if doneSnapshot() { // acquire completed (retained as done)
				break
			}
			ids := missingIDs()
			require.NotEmpty(t, ids, "an incomplete tracked acquire must expose missing nodes")

			// (b) A steadily-progressing acquire never accrues stall ticks.
			state, tracked := h.state(txSetID)
			require.True(t, tracked)
			require.Equalf(t, 0, state.stallTicks,
				"stallTicks must stay 0 while the acquire is steadily progressing (step %d)", step)

			// (c) A timer tick mid-acquire must NOT delete the partial map.
			if !firedMidTick && step == 2 {
				before := len(txSetNodeRequests(h.net))
				h.Tick(time.Now())
				require.Equal(t, before, len(txSetNodeRequests(h.net)),
					"maintenance inside MinInterval must skip the acquire")
				after, stillTracked := h.state(txSetID)
				require.True(t, stillTracked,
					"the partial map must SURVIVE a Tick mid-acquire")
				require.Equal(t, 0, after.stallTicks,
					"a skipped timer tick must not accrue stall ticks on a progressing acquire")
				firedMidTick = true
			}

			prev := len(txSetNodeRequests(h.net))
			h.HandleData(serveMissing(ids, 256), 1)

			// (a) Each progressing batch pipelines exactly one more request
			// IMMEDIATELY, unless it completed the tree (then no re-request).
			if !doneSnapshot() {
				require.Equal(t, prev+1, len(txSetNodeRequests(h.net)),
					"each progressing batch must pipeline exactly one more request (no throttle)")
				requestsAtLastProgress = len(txSetNodeRequests(h.net))
			}
		}

		// Completed: entry retained (done-latched), consensus fed the full set once.
		require.True(t, doneSnapshot(), "acquire must complete (done-latched, entry retained)")
		require.True(t, firedMidTick, "the mid-acquire timer tick must have fired")

		require.Len(t, h.delivered, 1, "the completed tx-set must reach the engine exactly once")
		require.Equal(t, txSetID, h.delivered[0], "the completed set ID must match")

		// The acquire completed in ~#batches pipelined requests — far more
		// than the single request a MinInterval throttle would have allowed.
		require.Greater(t, requestsAtLastProgress, 5,
			"pipelining must issue one request per progressing batch, not throttle to one")
	})
}

func TestTxSetAcquire_DormantRetainsMapAndResumes(t *testing.T) {
	h := newTxSetHarness()
	_, rawID, wireNodes := buildTxSetForTest(t, 8)
	txSetID := consensus.TxSetID(rawID)
	h.StillNeeded(txSetID)

	const maxStall = 3
	withRetryKnobs(h.txSetAcquirer, 0, maxStall, 1_000_000, func() {
		h.HandleData(ldFromWire(rawID, wireNodes[:1]), 1)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)))

		h.Tick(time.Now())
		for range maxStall + 1 {
			h.Tick(time.Now())
		}

		state, tracked := h.state(txSetID)
		require.True(t, tracked, "dormant acquire must be RETAINED, not deleted")
		require.True(t, state.dormant, "acquire must be dormant after exceeding MaxStallTicks")
		require.NotEmpty(t, state.txMap.GetMissingNodes(256, nil), "the partial SHAMap must be retained for resume")

		nAtDormant := len(txSetNodeRequests(h.net))
		h.Tick(time.Now())
		require.Equal(t, nAtDormant, len(txSetNodeRequests(h.net)), "a dormant acquire must not re-request")

		h.StillNeeded(txSetID)
		h.HandleData(ldFromWire(rawID, wireNodes[1:2]), 1)
		require.Greater(t, len(txSetNodeRequests(h.net)), nAtDormant,
			"a re-armed dormant acquire must resume requesting from its retained partial map")

		state, tracked = h.state(txSetID)
		require.True(t, tracked)
		require.False(t, state.dormant, "resuming must clear the dormant latch")
		require.Equal(t, h.knobs.NormalTimeouts, state.stallTicks,
			"resuming must clamp the timeout history to the normal retry threshold")
	})
}

func TestTxSetAcquire_ActiveCountBound(t *testing.T) {
	h := newTxSetHarness()
	oldestUpdate := time.Now().Add(-time.Second)

	for i := 0; i < txSetAcquireMaxActive; i++ {
		state := resourceAcquireState(t, int64(i+1))
		state.lastUpdate = oldestUpdate.Add(time.Duration(i) * time.Millisecond)
		h.acquires[resourceTxSetID(byte(i+1))] = state
	}

	oldestID := resourceTxSetID(1)
	oldest := h.acquires[oldestID]
	admittedID := resourceTxSetID(0xff)
	assert.True(t, h.admitTxSetStillNeeded(admittedID))

	assert.Len(t, h.acquires, txSetAcquireMaxActive)
	assert.NotContains(t, h.acquires, oldestID)
	assert.Contains(t, h.acquires, admittedID)
	assert.Nil(t, oldest.txMap)
	assert.Zero(t, oldest.retainedBytes)
}

func TestTxSetAcquire_AdmissionRejectsZeroID(t *testing.T) {
	h := newTxSetHarness()

	assert.False(t, h.admitTxSetStillNeeded(consensus.TxSetID{}))
	assert.Empty(t, h.acquires)
}

func TestTxSetAcquire_ActiveCountReclaimsDormantState(t *testing.T) {
	h := newTxSetHarness()
	dormantID := resourceTxSetID(1)
	dormant := resourceAcquireState(t, 1024)
	dormant.done = true
	dormant.dormant = true
	dormant.lastUpdate = time.Now().Add(-time.Second)
	h.acquires[dormantID] = dormant
	for i := 1; i < txSetAcquireMaxActive; i++ {
		h.acquires[resourceTxSetID(byte(i+1))] = resourceAcquireState(t, 0)
	}

	newID := resourceTxSetID(0xff)
	h.StillNeeded(newID)
	h.HandleData(resourceLedgerData(newID, nil), 1)

	assert.Len(t, h.acquires, txSetAcquireMaxActive)
	assert.NotContains(t, h.acquires, dormantID)
	assert.Contains(t, h.acquires, newID)
	assert.Nil(t, dormant.txMap)
	assert.Zero(t, dormant.retainedBytes)
}

func TestTxSetAcquire_RetainedByteBounds(t *testing.T) {
	t.Run("per set", func(t *testing.T) {
		h := newTxSetHarness()
		id := resourceTxSetID(1)
		state := resourceAcquireState(t, txSetAcquireMaxSetBytes-4)
		h.acquires[id] = state

		nodes := []message.LedgerNode{{NodeID: []byte{1}, NodeData: make([]byte, 4)}}
		h.HandleData(resourceLedgerData(id, nodes), 1)

		assert.Equal(t, txSetAcquireMaxSetBytes-4, state.retainedBytes)
		assert.Same(t, state, h.acquires[id])
	})

	t.Run("global", func(t *testing.T) {
		h := newTxSetHarness()
		currentID := resourceTxSetID(1)
		current := resourceAcquireState(t, 0)
		h.acquires[currentID] = current
		for i := 0; i < int(txSetAcquireMaxGlobalBytes/txSetAcquireMaxSetBytes); i++ {
			h.acquires[resourceTxSetID(byte(i+2))] = resourceAcquireState(t, txSetAcquireMaxSetBytes)
		}

		nodes := []message.LedgerNode{{NodeID: []byte{1}, NodeData: []byte{1}}}
		h.HandleData(resourceLedgerData(currentID, nodes), 1)

		assert.Zero(t, current.retainedBytes)
		assert.Equal(t, txSetAcquireMaxGlobalBytes, h.retained())
	})

	t.Run("global pressure reclaims oldest dormant map", func(t *testing.T) {
		h := newTxSetHarness()
		ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
		var oldestID consensus.TxSetID
		for i := 0; i < int(txSetAcquireMaxGlobalBytes/txSetAcquireMaxSetBytes); i++ {
			id := resourceTxSetID(byte(0xa0 + i))
			if id == txSetID {
				id[1] = 1
			}
			if i == 0 {
				oldestID = id
			}
			state := resourceAcquireState(t, txSetAcquireMaxSetBytes)
			state.done = true
			state.dormant = true
			state.lastUpdate = time.Unix(int64(i+1), 0)
			h.acquires[id] = state
		}

		h.StillNeeded(txSetID)
		h.HandleData(ld, 1)

		assert.NotContains(t, h.acquires, oldestID)
		state, ok := h.state(txSetID)
		require.True(t, ok)
		assert.Positive(t, state.retainedBytes)
		assert.LessOrEqual(t, h.retained(), txSetAcquireMaxGlobalBytes)
	})

	t.Run("rejected first reply leaves no state", func(t *testing.T) {
		for _, rootData := range [][]byte{nil, {1}} {
			h := newTxSetHarness()
			for i := 0; i < int(txSetAcquireMaxGlobalBytes/txSetAcquireMaxSetBytes); i++ {
				h.acquires[resourceTxSetID(byte(i+2))] = resourceAcquireState(t, txSetAcquireMaxSetBytes)
			}

			newID := resourceTxSetID(1)
			nodes := []message.LedgerNode{{NodeID: make([]byte, shamap.NodeIDSize), NodeData: rootData}}
			h.HandleData(resourceLedgerData(newID, nodes), 1)

			assert.NotContains(t, h.acquires, newID)
			assert.Len(t, h.acquires, int(txSetAcquireMaxGlobalBytes/txSetAcquireMaxSetBytes))
			assert.Equal(t, txSetAcquireMaxGlobalBytes, h.retained())
		}
	})
}

func TestTxSetAcquire_DuplicateNodesDoNotInflateRetainedBytes(t *testing.T) {
	h := newTxSetHarness()
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	h.StillNeeded(txSetID)

	h.HandleData(ld, 1)
	first, _ := h.state(txSetID)
	require.Positive(t, first.retainedBytes)

	h.HandleData(ld, 1)
	second, _ := h.state(txSetID)
	assert.Equal(t, first.retainedBytes, second.retainedBytes)
}

func TestTxSetAcquire_DuplicateHeavyReplyCanUseRemainingSetBudget(t *testing.T) {
	h := newTxSetHarness()
	_, rawID, wireNodes := buildTxSetForTest(t, 8)
	txSetID := consensus.TxSetID(rawID)
	h.StillNeeded(txSetID)
	h.HandleData(ldFromWire(rawID, wireNodes[:1]), 1)

	findWireNode := func(nodeID []byte) message.LedgerNode {
		for _, node := range wireNodes[1:] {
			if bytes.Equal(node.NodeID, nodeID) {
				return message.LedgerNode{NodeID: node.NodeID, NodeData: node.Data}
			}
		}
		return message.LedgerNode{}
	}

	state := h.acquires[txSetID]
	require.NotNil(t, state)
	missing := state.txMap.GetMissingNodes(256, nil)
	require.NotEmpty(t, missing)
	duplicate := findWireNode(missing[0].NodeID.Bytes())
	require.NotEmpty(t, duplicate.NodeData)
	h.HandleData(resourceLedgerData(txSetID, []message.LedgerNode{duplicate}), 1)

	missing = state.txMap.GetMissingNodes(256, nil)
	require.NotEmpty(t, missing)
	targetID := missing[0].NodeID.Bytes()
	target := findWireNode(targetID)
	require.NotEmpty(t, target.NodeData)
	targetBytes := int64(len(target.NodeID)) + int64(len(target.NodeData))
	state.retainedBytes = txSetAcquireMaxSetBytes - targetBytes

	nodes := make([]message.LedgerNode, 0, 9)
	for range 8 {
		nodes = append(nodes, duplicate)
	}
	nodes = append(nodes, target)
	h.HandleData(resourceLedgerData(txSetID, nodes), 1)

	require.Same(t, state, h.acquires[txSetID])
	assert.Equal(t, txSetAcquireMaxSetBytes, state.retainedBytes)
	for _, node := range state.txMap.GetMissingNodes(256, nil) {
		assert.False(t, bytes.Equal(node.NodeID.Bytes(), targetID),
			"the useful node must attach even when duplicates make total reply bytes exceed remaining set budget")
	}
}

func TestTxSetAcquire_CleanupReleasesRetainedBytes(t *testing.T) {
	t.Run("completion", func(t *testing.T) {
		h := newTxSetHarness()
		_, rawID, wireNodes := buildTxSetForTest(t, 4)
		txSetID := consensus.TxSetID(rawID)
		h.StillNeeded(txSetID)

		h.HandleData(ldFromWire(rawID, wireNodes), 1)

		state, ok := h.state(txSetID)
		require.True(t, ok)
		assert.True(t, state.done)
		assert.Nil(t, state.txMap)
		assert.Zero(t, state.retainedBytes)
		assert.Zero(t, h.retained())
	})

	t.Run("recoverable failure", func(t *testing.T) {
		h := newTxSetHarness()
		id := resourceTxSetID(1)
		state := resourceAcquireState(t, 1024)
		h.acquires[id] = state

		h.markTxSetFailed(id)

		assert.True(t, state.done)
		assert.True(t, state.dormant)
		assert.False(t, state.completed)
		assert.NotNil(t, state.txMap)
		assert.Equal(t, int64(1024), h.retained())
	})

	t.Run("ttl sweep", func(t *testing.T) {
		h := newTxSetHarness()
		id := resourceTxSetID(1)
		state := resourceAcquireState(t, 1024)
		state.lastUpdate = time.Now().Add(-txSetAcquireTTL - time.Second)
		h.acquires[id] = state

		h.Tick(time.Now())

		assert.NotContains(t, h.acquires, id)
		assert.Zero(t, h.retained())
		assert.Nil(t, state.txMap)
		assert.Zero(t, state.retainedBytes)
	})
}

// TestTxSetAcquire_RootlessReplyDoesNotCompleteEmpty pins the root-gate fix: a
// reply carrying only NON-root nodes for a set we're not yet tracking must NOT
// complete-empty (the bug: a fresh shamap.New has an empty root, FinishSync on
// it "succeeds" with zero leaves → a bogus tx_count=0 completion + delete →
// recreate storm). Instead the entry is RETAINED rootless and the timer owns the
// retry. Then delivering the root + nodes completes it normally with the right
// tx_count.
func TestTxSetAcquire_RootlessReplyDoesNotCompleteEmpty(t *testing.T) {
	h := newTxSetHarness()
	withRetryKnobs(h.txSetAcquirer, time.Hour, 1_000_000, 1_000_000, func() {
		_, rawID, wireNodes := buildTxSetForTest(t, 8)
		require.Greater(t, len(wireNodes), 1, "fixture must have non-root nodes")
		txSetID := consensus.TxSetID(rawID)
		h.StillNeeded(txSetID)

		h.HandleData(ldFromWire(rawID, wireNodes[1:]), 7)

		// No completion: consensus must not have been fed an empty set.
		require.Empty(t, h.delivered,
			"a rootless reply must not complete-empty and feed the engine")

		// Acquire retained, rootless and not done.
		state, tracked := h.state(txSetID)
		require.True(t, tracked, "the acquire must be retained, not deleted")
		require.False(t, state.haveRoot, "no root installed from a non-root-only reply")
		require.False(t, state.done, "a rootless acquire must not be latched done")
		require.Empty(t, txSetNodeRequests(h.net), "a rootless reply must not ask its sender again")

		// Now deliver root + all nodes → completes normally with the right count.
		h.HandleData(ldFromWire(rawID, wireNodes), 7)

		require.Len(t, h.delivered, 1, "delivering the root + nodes must complete the acquire")
		require.Equal(t, txSetID, h.delivered[0], "the completed set ID must match")

		state, tracked = h.state(txSetID)
		require.True(t, tracked, "a completed acquire is retained (done), not deleted")
		require.True(t, state.done, "a completed acquire is latched done")
	})
}

// TestTxSetAcquire_StragglerAfterDoneIsDropped pins the done-latch anti-storm
// guard: once an acquire completes it is retained as done, and any further
// straggler reply for that set is DROPPED — no engine re-feed, no re-request,
// no fresh acquire. This is the fix for the 860×/25ms recreate storm.
func TestTxSetAcquire_StragglerAfterDoneIsDropped(t *testing.T) {
	h := newTxSetHarness()
	withRetryKnobs(h.txSetAcquirer, time.Hour, 1_000_000, 1_000_000, func() {
		_, rawID, wireNodes := buildTxSetForTest(t, 8)
		txSetID := consensus.TxSetID(rawID)
		completeLD := ldFromWire(rawID, wireNodes)
		h.StillNeeded(txSetID)

		// Complete the acquire in one reply.
		h.HandleData(completeLD, 1)
		require.Len(t, h.delivered, 1, "the set must complete and feed the engine once")

		nAfterComplete := len(txSetNodeRequests(h.net))
		state := h.acquires[txSetID]
		require.NotNil(t, state, "a completed acquire is retained as done")
		require.True(t, state.done)

		// A burst of straggler replies (both a full re-send and empty replies)
		// for the finished set must all be dropped.
		for range 50 {
			h.HandleData(completeLD, 2)
			h.HandleData(emptyTxSetLedgerData(txSetID), 3)
		}
		require.Len(t, h.delivered, 1, "stragglers must not re-feed the engine")
		require.Equal(t, nAfterComplete, len(txSetNodeRequests(h.net)),
			"stragglers for a done acquire must not trigger re-requests")

		// The entry is the same one (not recreated).
		require.Same(t, state, h.acquires[txSetID], "no fresh acquire was created for the finished set")
	})
}

func TestTxSetAcquire_DuplicateReplyAsksNobody(t *testing.T) {
	_, rawID, wireNodes := buildTxSetForTest(t, 16)
	require.Greater(t, len(wireNodes), 2)
	id := consensus.TxSetID(rawID)
	for name, held := range map[string][]shamap.WireNode{
		"root":     wireNodes[:1],
		"non-root": wireNodes[1:2],
		"both":     wireNodes[:2],
	} {
		t.Run(name, func(t *testing.T) {
			h := newTxSetHarness()
			h.StillNeeded(id)
			h.HandleData(ldFromWire(rawID, wireNodes[:2]), 1)
			require.Len(t, txSetNodeRequests(h.net), 1)
			before, _ := h.state(id)

			for peer := uint64(1); peer <= 10; peer++ {
				h.HandleData(ldFromWire(rawID, held), peer)
			}

			assert.Len(t, txSetNodeRequests(h.net), 1)
			after, _ := h.state(id)
			assert.Equal(t, before.lastTick, after.lastTick)
			assert.Empty(t, buildExcludedPeers(after.peerNonProgress, 1), "a duplicate does not count against its sender")
		})
	}
}

func TestTxSetAcquire_StalledTickAfterDuplicateAsksEveryPeer(t *testing.T) {
	_, rawID, wireNodes := buildTxSetForTest(t, 16)
	id := consensus.TxSetID(rawID)
	const cadence = 250 * time.Millisecond
	for _, tc := range []struct {
		name       string
		duplicates int
		broadcasts []int
	}{
		{name: "silent peers", broadcasts: []int{0, 0, 0, 0, 1, 2}},
		{name: "one duplicate", duplicates: 1, broadcasts: []int{0, 1, 1, 1, 2, 3}},
		{name: "a duplicate before every tick", duplicates: 5, broadcasts: []int{0, 1, 2, 3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTxSetHarness()
			clock := time.Unix(1_700_000_000, 0)
			h.now = func() time.Time { return clock }
			h.StillNeeded(id)
			h.HandleData(ldFromWire(rawID, wireNodes[:1]), 1)

			for i, want := range tc.broadcasts {
				clock = clock.Add(cadence - time.Millisecond)
				h.Tick(clock)
				if i < tc.duplicates {
					h.HandleData(ldFromWire(rawID, wireNodes[:1]), 2)
				}
				clock = clock.Add(time.Millisecond)
				h.Tick(clock)
				require.Len(t, h.net.calls("RequestTxSetMissingNodes"), want, "tick %d", i+1)
			}
			assert.Len(t, h.net.calls("RequestTxSetMissingNodesFromPeer"), 1)
		})
	}
}

func TestTxSetAcquire_UnrequestedReplies(t *testing.T) {
	_, rawID, nodes := buildTxSetForTest(t, 16)
	id := consensus.TxSetID(rawID)
	for _, useful := range []bool{false, true} {
		t.Run(map[bool]string{false: "duplicate", true: "useful"}[useful], func(t *testing.T) {
			h := newTxSetHarness()
			h.StillNeeded(id)
			h.HandleData(ldFromWire(rawID, nodes[:1]), 1)
			state, _ := h.state(id)
			tick := state.lastTick.Add(h.knobs.MinInterval)
			h.Tick(tick)
			reply := nodes[:1]
			if useful {
				reply = nodes[1:2]
			}
			h.txSetAcquirer.HandleData(ldFromWire(rawID, reply), 2, false)
			require.Len(t, txSetNodeRequests(h.net), 1)
			h.Tick(tick.Add(h.knobs.MinInterval))
			requests := h.net.calls("RequestTxSetMissingNodes")
			if useful {
				require.Len(t, requests, 1)
				assert.False(t, requests[0].indirect)
			} else {
				assert.Empty(t, requests)
			}
			require.Len(t, h.net.calls("RequestTxSetMissingNodesFromPeer"), 1)
		})
	}
}

func TestTxSetAcquire_DuplicateReplyCompletesFromLocalPool(t *testing.T) {
	blobs := [][]byte{bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16)}
	set, err := newTxSet(blobs)
	require.NoError(t, err)
	wireNodes, err := set.shamap().WalkWireNodes()
	require.NoError(t, err)
	pool := make(map[consensus.TxID][]byte)
	h := newTxSetHarness()
	h.localTx = func(id consensus.TxID) ([]byte, error) { return pool[id], nil }
	h.StillNeeded(set.ID())
	h.HandleData(ldFromWire(set.ID(), wireNodes[:1]), 1)
	require.Empty(t, h.delivered)

	require.NoError(t, set.shamap().ForEach(func(item *shamap.Item) bool {
		pool[consensus.TxID(item.Key())] = item.Data()
		return true
	}))
	h.HandleData(ldFromWire(set.ID(), wireNodes[:1]), 2)

	assert.Equal(t, []consensus.TxSetID{set.ID()}, h.delivered)
}

// TestTxSetRetry_NoProgressReplyDefersToTimer pins the pipelining-model
// anti-storm guard. A PROGRESSING reply re-requests immediately (RTT is
// the rate limiter), but a NON-progress reply must NOT re-request inline —
// otherwise a junk/empty-reply peer amplifies into a broadcast storm. The
// 250ms stall timer, not the inbound path, drives re-requests once a peer
// goes quiet.
func TestTxSetRetry_NoProgressReplyDefersToTimer(t *testing.T) {
	h := newTxSetHarness()
	withRetryKnobs(h.txSetAcquirer, 0, 1_000_000, 1_000_000, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		h.StillNeeded(txSetID)

		// A progressing (root) reply pipelines exactly one request.
		h.HandleData(ld, 1)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)),
			"a progressing reply must pipeline exactly one missing-nodes request")

		// An empty reply makes no progress → must NOT re-request inline.
		h.HandleData(emptyTxSetLedgerData(txSetID), 1)
		assert.Equal(t, 1, len(txSetNodeRequests(h.net)),
			"a non-progress reply must defer to the stall timer, not re-request inline")
	})
}

func TestTxSetRetry_InboundProgressNeverGivesUp(t *testing.T) {
	h := newTxSetHarness()
	// MaxStallTicks deliberately small: if the inbound path fed stall
	// telemetry it would trip and delete the acquire.
	withRetryKnobs(h.txSetAcquirer, 0, 3, 1_000_000, func() {
		_, rawID, wireNodes := buildTxSetForTest(t, 32)
		txSetID := consensus.TxSetID(rawID)
		h.StillNeeded(txSetID)
		h.acquires[txSetID].stallTicks = 2

		const replies = 25
		for i := range replies {
			h.HandleData(ldFromWire(rawID, wireNodes[i:i+1]), uint64(i+1))
		}
		require.Equal(t, replies, len(txSetNodeRequests(h.net)),
			"every progressing inbound reply must pipeline a request — no inbound give-up cap")

		state, tracked := h.state(txSetID)
		require.True(t, tracked, "a progressing acquire is never deleted by the inbound path")
		assert.Equal(t, 2, state.stallTicks, "progressing replies preserve accumulated timeout history")
		assert.False(t, state.dormant, "a progressing acquire never goes dormant")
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
	h := newTxSetHarness()
	const threshold = 2
	withRetryKnobs(h.txSetAcquirer, 0, 1_000_000, threshold, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		h.StillNeeded(txSetID)
		noProgressLD := emptyTxSetLedgerData(txSetID)
		const badPeer = uint64(7)

		// Root-only reply creates state and pipelines one request (root add
		// counts as progress, so the per-peer counter stays at 0).
		h.HandleData(ld, badPeer)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)))
		assert.Empty(t, lastTxSetNodeRequest(t, h.net).excluded,
			"first broadcast must carry no exclusions")

		// Two non-progress replies bump counter[badPeer] to threshold.
		// Neither re-requests inline (deferred to the timer).
		h.HandleData(noProgressLD, badPeer)
		h.HandleData(noProgressLD, badPeer)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)),
			"non-progress replies must not re-request inline")

		h.Tick(time.Now())
		require.Len(t, txSetNodeRequests(h.net), 1)
		h.Tick(time.Now())
		require.Equal(t, 2, len(txSetNodeRequests(h.net)), "timer re-requests once the peer goes quiet")
		require.NotNil(t, lastTxSetNodeRequest(t, h.net).excluded)
		assert.Truef(t, lastTxSetNodeRequest(t, h.net).excluded[badPeer],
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
	h := newTxSetHarness()
	const threshold = 2
	withRetryKnobs(h.txSetAcquirer, 0, 1_000_000, threshold, func() {
		_, rawID, wireNodes := buildTxSetForTest(t, 4)
		txSetID := consensus.TxSetID(rawID)
		h.StillNeeded(txSetID)
		noProgressLD := emptyTxSetLedgerData(txSetID)
		const peer = uint64(11)

		// Root reply creates state (progress).
		h.HandleData(ldFromWire(rawID, wireNodes[:1]), peer)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)))

		// Non-progress reply — counter[peer] = 1.
		h.HandleData(noProgressLD, peer)

		// Progress reply: a new node resets counter[peer] to 0 and
		// pipelines another request.
		h.HandleData(ldFromWire(rawID, wireNodes[1:2]), peer)
		require.Equal(t, 2, len(txSetNodeRequests(h.net)))

		// One further non-progress reply — counter[peer] = 1 again (< threshold).
		h.HandleData(noProgressLD, peer)

		// The timer re-requests; peer must NOT be excluded (1 < 2), proving
		// the intervening progress reply reset the counter.
		h.Tick(time.Now())
		h.Tick(time.Now())
		require.Equal(t, 3, len(txSetNodeRequests(h.net)))
		assert.Falsef(t, lastTxSetNodeRequest(t, h.net).excluded[peer],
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
	h := newTxSetHarness()
	const threshold = 2
	withRetryKnobs(h.txSetAcquirer, 0, 1_000_000, threshold, func() {
		_, txSetID, wireNodes := buildTxSetForTest(t, 4)
		h.StillNeeded(txSetID)
		require.Greater(t, len(wireNodes), 1)

		rootPlusJunkLD := ldFromWire(txSetID, wireNodes[:1])
		rootPlusJunkLD.Nodes = append(rootPlusJunkLD.Nodes,
			message.LedgerNode{NodeID: wireNodes[1].NodeID, NodeData: mismatchedInnerNode(t)})
		const badPeer = uint64(42)

		// Reply 1: root accepted but junk non-root → replyValid=false → the
		// whole reply is non-progress. State is created (root added) but no
		// inline re-request; counter[badPeer] = 1.
		h.HandleData(rootPlusJunkLD, badPeer)
		require.Equal(t, 0, len(txSetNodeRequests(h.net)),
			"a junk-non-root reply is non-progress → no inline re-request")

		// Reply 2: same shape → counter[badPeer] = 2 (== threshold).
		h.HandleData(rootPlusJunkLD, badPeer)
		require.Equal(t, 0, len(txSetNodeRequests(h.net)))

		// The stall timer now re-requests and must exclude badPeer: the junk
		// non-root invalidated the whole reply, so the root-add alone did NOT
		// keep the counter pinned at zero.
		h.Tick(time.Now())
		require.Equal(t, 1, len(txSetNodeRequests(h.net)))
		require.NotNil(t, lastTxSetNodeRequest(t, h.net).excluded,
			"timer re-request after two bad-non-root replies must exclude the peer")
		assert.Truef(t, lastTxSetNodeRequest(t, h.net).excluded[badPeer],
			"peer %d should be excluded — junk non-root must invalidate the whole reply, "+
				"NOT count as progress just because the root was accepted",
			badPeer)
	})
}

// TestTxSetRetry_StillNeededReArmsDormantAcquire pins the stillNeed
// re-arm at the new give-up boundary. Once the stall timer drives an
// acquire dormant (MaxStallTicks consecutive no-progress ticks), it stops
// re-requesting but KEEPS its partial map. A consensus re-ask
// (Adaptor.RequestTxSet → StillNeeded) must clear the dormant latch so
// the very next timer tick resumes requesting instead of waiting out the
// 60s TTL — mirrors rippled's stillNeed reset.
func TestTxSetRetry_StillNeededReArmsDormantAcquire(t *testing.T) {
	h := newTxSetHarness()
	const maxStall = 2
	withRetryKnobs(h.txSetAcquirer, 0, maxStall, 1_000_000, func() {
		ld, txSetID := rootOnlyTxSetLedgerData(t, 4)
		h.StillNeeded(txSetID)

		// Progress reply creates the acquire and pipelines one request.
		h.HandleData(ld, 1)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)))

		h.Tick(time.Now())
		for range maxStall + 1 {
			h.Tick(time.Now())
		}
		state, tracked := h.state(txSetID)
		require.True(t, tracked, "dormant acquire keeps its partial map (not deleted)")
		require.True(t, state.dormant, "acquire must be dormant after MaxStallTicks stall ticks")

		nAtDormant := len(txSetNodeRequests(h.net))
		// While dormant a further timer tick must not re-request.
		h.Tick(time.Now())
		require.Equal(t, nAtDormant, len(txSetNodeRequests(h.net)), "dormant acquire must not re-request")

		// stillNeed re-arm via consensus re-ask, then a timer tick resumes.
		h.StillNeeded(txSetID)
		h.Tick(time.Now())
		assert.Greater(t, len(txSetNodeRequests(h.net)), nAtDormant,
			"after stillNeed re-arm the next timer tick must resume requesting "+
				"instead of being silenced until the TTL sweep")
	})
}

func TestTxSetRetry_StillNeededRecordsRequestedTxSet(t *testing.T) {
	h := newTxSetHarness()
	var unknownID consensus.TxSetID
	unknownID[0] = 0xab

	h.StillNeeded(unknownID)

	state, exists := h.state(unknownID)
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
	h := newTxSetHarness()
	// MinInterval=0 so neither the inbound throttle nor the timer skip
	// fires; high attempt cap so nothing is dropped mid-test.
	withRetryKnobs(h.txSetAcquirer, 0, 1_000_000, 1_000_000, func() {
		_, rawID, wireNodes := buildTxSetForTest(t, 4)
		txSetID := consensus.TxSetID(rawID)
		h.StillNeeded(txSetID)

		// First attempt is inbound-driven, before any timeout → direct.
		h.HandleData(ldFromWire(rawID, wireNodes[:1]), 1)
		require.Equal(t, 1, len(txSetNodeRequests(h.net)), "first reply must broadcast once")
		assert.False(t, txSetNodeRequests(h.net)[0].indirect,
			"first-attempt request must NOT carry query_type (directly routed)")

		h.Tick(time.Now())
		require.Len(t, txSetNodeRequests(h.net), 1, "progress does not count as a timeout")
		h.Tick(time.Now())
		require.Equal(t, 2, len(txSetNodeRequests(h.net)), "stall timer must re-request missing nodes")
		assert.True(t, txSetNodeRequests(h.net)[1].indirect,
			"timer re-trigger is post-stall, so its request must carry query_type=qtINDIRECT")

		// Latch: a further inbound-driven request after the timeout stays
		// indirect (rippled re-triggers with query_type set on every reply
		// once timeouts_ != 0, not just on the timeout itself).
		h.HandleData(ldFromWire(rawID, wireNodes[1:2]), 1)
		require.Equal(t, 3, len(txSetNodeRequests(h.net)))
		assert.True(t, txSetNodeRequests(h.net)[2].indirect,
			"after the acquisition has timed out once, subsequent requests stay indirect (latch)")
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
			h := newTxSetHarness()
			id := consensus.TxSetID{0x70, byte(len(test.name))}
			if test.dormant {
				h.StillNeeded(id)
				state := h.acquires[id]
				state.done = true
				state.dormant = true
				state.stallTicks = 7
				state.lastTick = time.Time{}
			}

			before := time.Now()
			withRetryKnobs(h.txSetAcquirer, time.Hour, 20, 3, func() {
				h.StillNeeded(id)
				h.Tick(time.Now())
			})

			state, ok := h.state(id)
			require.True(t, ok)
			require.False(t, state.lastTick.Before(before))
			require.Equal(t, test.wantTimeouts, state.stallTicks,
				"stillNeed clamps prior timeouts and maintenance inside MinInterval consumes none")
			require.Zero(t, len(txSetNodeRequests(h.net)),
				"maintenance inside MinInterval must not send a missing-node request")
		})
	}
}

// The stall timer mirrors rippled's TransactionAcquire::onTimer cadence: it
// stays out between ticks, observes progress without a timeout,
// retries from the NormalTimeouts-th no-progress tick, and past MaxStallTicks
// goes dormant, keeping its partial map (only the TTL sweep or a consensus
// re-ask reclaims it).
func TestTxSetAcquire_TimerCadence(t *testing.T) {
	type step struct {
		ticks    int
		requests int // timer requests sent so far
		msg      string
	}
	tests := []struct {
		name    string
		knobs   txSetRetryKnobs
		steps   []step
		dormant bool
	}{
		{
			name:  "inside MinInterval",
			knobs: txSetRetryKnobs{MinInterval: time.Hour, NormalTimeouts: 1, MaxStallTicks: 20, PeerNonProgressThreshold: 3},
			steps: []step{
				{1, 0, "timer must not re-request inside the MinInterval cadence window"},
				{4, 0, "maintenance calls inside one interval do not consume timeouts"},
			},
		},
		{
			name:  "rippled timeout cadence",
			knobs: txSetRetryKnobs{NormalTimeouts: 4, MaxStallTicks: 20, PeerNonProgressThreshold: 3},
			steps: []step{
				{1, 0, "the first tick observes the root"},
				{3, 0, "timeouts 1-3 do not broadcast missing nodes"},
				{1, 1, "timeout 4 starts normal retries"},
				{16, 17, "timeouts 4 through 20 all retry"},
				{1, 17, "timeout 21 fails without another retry"},
			},
			dormant: true,
		},
		{
			name:  "dormant at MaxStallTicks",
			knobs: txSetRetryKnobs{NormalTimeouts: 1, MaxStallTicks: 3, PeerNonProgressThreshold: 3},
			steps: []step{
				{10, 3, "timer retries until MaxStallTicks"},
				{1, 3, "no re-requests after the acquire goes dormant"},
			},
			dormant: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newTxSetHarness()
			ld, id := rootOnlyTxSetLedgerData(t, 8)
			h.StillNeeded(id)
			h.setKnobs(test.knobs)
			h.HandleData(ld, 4)
			baseline := len(txSetNodeRequests(h.net))
			require.GreaterOrEqual(t, baseline, 1, "inbound path issues the first request")

			for _, step := range test.steps {
				for range step.ticks {
					h.Tick(time.Now())
				}
				require.Equal(t, baseline+step.requests, len(txSetNodeRequests(h.net)), step.msg)
				if step.requests > 0 {
					require.True(t, lastTxSetNodeRequest(t, h.net).indirect)
				}
			}

			state, tracked := h.state(id)
			require.True(t, tracked, "a dormant acquire keeps its partial map (not deleted)")
			require.Equal(t, test.dormant, state.dormant)
			require.Equal(t, test.dormant, state.done)
			require.False(t, state.completed)
		})
	}
}

func TestTxSetAcquire_TimerFinalizesCompleteMapAfterInvalidTrailingNode(t *testing.T) {
	h := newTxSetHarness()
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
	h.StillNeeded(id)

	withRetryKnobs(h.txSetAcquirer, 0, 20, 3, func() {
		h.HandleData(reply, 71)
		require.Empty(t, h.delivered, "invalid reply returns before finalization")

		h.Tick(time.Now())
	})

	require.Equal(t, []consensus.TxSetID{id}, h.delivered,
		"the retry driver must finalize a complete map left by an invalid trailing node")
}

func TestTxSetAcquire_TimerFailedMapIsRevivable(t *testing.T) {
	h := newTxSetHarness()
	ld, id := rootOnlyTxSetLedgerData(t, 8)
	h.StillNeeded(id)
	h.HandleData(ld, 72)

	state := h.acquires[id]
	require.NotNil(t, state)
	require.NoError(t, state.txMap.SetImmutable())
	state.lastTick = time.Time{}

	before := len(txSetNodeRequests(h.net))
	withRetryKnobs(h.txSetAcquirer, 0, 20, 3, func() {
		h.Tick(time.Now())
		h.Tick(time.Now())
	})

	failed, ok := h.state(id)
	require.True(t, ok)
	require.True(t, failed.done, "a zero-frontier map that cannot FinishSync is failed")
	require.True(t, failed.dormant, "failed maps wait for stillNeed before accepting more data")
	require.False(t, failed.completed)
	require.Equal(t, before, len(txSetNodeRequests(h.net)), "terminal maps must not spin requests")

	h.StillNeeded(id)
	revived, _ := h.state(id)
	require.False(t, revived.done, "stillNeed clears rippled's failed_ analogue")
	require.False(t, revived.dormant)
}

// A given-up acquire is terminal to stragglers but revivable by consensus:
// after the timer drives it dormant (and latches it done), a straggler
// TMLedgerData for the same tx-set is DROPPED — it must not revive the acquire
// nor trigger a re-request (that recreate/re-request churn is what wedged the
// network). Only a consensus re-ask (StillNeeded) clears the latch, after
// which the RETAINED partial map resumes — mirroring rippled's failed_ latch
// that only stillNeed() clears.
func TestTxSetAcquire_GivenUpAcquireDropsStragglerRevivableByStillNeed(t *testing.T) {
	h := newTxSetHarness()
	ld, txSetID := rootOnlyTxSetLedgerData(t, 8)
	h.StillNeeded(txSetID)

	withRetryKnobs(h.txSetAcquirer, 0, 3, 3, func() {
		// Create the acquire, then drive ticks past the stall cap to dormancy.
		h.HandleData(ld, 4)
		for range 10 {
			h.Tick(time.Now())
		}
		state, tracked := h.state(txSetID)
		require.True(t, tracked, "given-up acquire keeps its partial map (not deleted)")
		require.True(t, state.dormant, "acquire must be dormant after exceeding MaxStallTicks")
		require.True(t, state.done, "a given-up acquire is latched terminal so stragglers are dropped")

		n := len(txSetNodeRequests(h.net))

		// A straggler reply for the given-up set must be dropped: no revive, no
		// re-request.
		h.HandleData(ld, 5)
		require.Equal(t, n, len(txSetNodeRequests(h.net)),
			"a straggler for a given-up acquire must be dropped, not re-request")
		state, tracked = h.state(txSetID)
		require.True(t, tracked, "the acquire remains tracked after the dropped straggler")
		require.True(t, state.dormant, "a straggler must not revive a given-up acquire")

		// Consensus re-asks (stillNeed): the acquire wakes and the next timer
		// tick resumes requesting from the retained partial map.
		h.StillNeeded(txSetID)
		h.Tick(time.Now())
		require.Greater(t, len(txSetNodeRequests(h.net)), n,
			"after a stillNeed re-ask the acquire resumes from its retained map")
		state, tracked = h.state(txSetID)
		require.True(t, tracked, "the acquire remains tracked after revival")
		require.False(t, state.dormant, "stillNeed must clear the dormant latch")
	})
}

// Only replies over the resource limits are charged; rippled drops other
// unusable tx-set data without penalising the sender.
func TestTxSetAcquire_RejectedReplies(t *testing.T) {
	_, completeID, completeNodes := buildTxSetForTest(t, 4)
	_, partialID, partialNodes := buildTxSetForTest(t, 8)
	require.Greater(t, len(partialNodes), 1)
	oversized := make([]message.LedgerNode, 8)
	for i := range oversized {
		oversized[i].NodeData = make([]byte, txSetAcquireMaxReplyBytes/8+1)
	}
	invalidSHAMap := ldFromWire(partialID, partialNodes[:1]).Nodes
	invalidSHAMap = append(invalidSHAMap, message.LedgerNode{NodeID: partialNodes[1].NodeID, NodeData: mismatchedInnerNode(t)})

	tests := []struct {
		name      string
		id        consensus.TxSetID
		requested bool
		completed bool // the set completes before the rejected reply
		nodes     []message.LedgerNode
		reason    string
		tracked   bool
		allocated bool
	}{
		{
			name:  "unsolicited complete set",
			id:    completeID,
			nodes: ldFromWire(completeID, completeNodes).Nodes,
		},
		{
			name:  "unsolicited partial set",
			id:    partialID,
			nodes: ldFromWire(partialID, partialNodes[:1]).Nodes,
		},
		{
			name:      "post-completion straggler",
			id:        completeID,
			requested: true,
			completed: true,
			nodes:     ldFromWire(completeID, completeNodes).Nodes,
			tracked:   true,
		},
		{
			name:      "missing node data",
			id:        consensus.TxSetID{1, 0xa5},
			requested: true,
			nodes:     []message.LedgerNode{{NodeID: make([]byte, shamap.NodeIDSize)}},
			tracked:   true,
		},
		{
			name:      "invalid node id",
			id:        consensus.TxSetID{2, 0xa5},
			requested: true,
			nodes:     []message.LedgerNode{{NodeID: []byte{1}, NodeData: []byte{1}}},
			tracked:   true,
		},
		{
			name:      "empty reply",
			id:        consensus.TxSetID{3, 0xa5},
			requested: true,
			tracked:   true,
		},
		{
			name:      "invalid SHAMap reply",
			id:        partialID,
			requested: true,
			nodes:     invalidSHAMap,
			tracked:   true,
			allocated: true,
		},
		{
			name:   "reply node count",
			id:     resourceTxSetID(1),
			nodes:  make([]message.LedgerNode, txSetAcquireMaxReplyNodes+1),
			reason: "txset-resource-limit",
		},
		{
			name:   "reply bytes",
			id:     resourceTxSetID(2),
			nodes:  oversized,
			reason: "txset-resource-limit",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newTxSetHarness()
			if test.requested {
				h.StillNeeded(test.id)
			}
			reply := &message.LedgerData{
				LedgerHash: test.id[:],
				InfoType:   message.LedgerInfoTsCandidate,
				Nodes:      test.nodes,
			}
			delivered := 0
			if test.completed {
				h.HandleData(reply, 40)
				delivered = 1
				require.Len(t, h.delivered, delivered)
				require.Empty(t, h.net.badData())
			}

			h.HandleData(reply, 41)

			if test.reason == "" {
				assert.Empty(t, h.net.badData())
			} else {
				assert.Equal(t, []badDataCall{{peerID: 41, reason: test.reason}}, h.net.badData())
			}
			state, tracked := h.state(test.id)
			assert.Equal(t, test.tracked, tracked)
			if tracked {
				assert.Equal(t, test.allocated, state.txMap != nil,
					"rejected framing must not allocate a SHAMap")
			}
			assert.Len(t, h.delivered, delivered, "rejected data must not reach consensus")
		})
	}
}

func TestTxSetAcquire_ReplyWithoutRootAsksNobody(t *testing.T) {
	_, rawID, wireNodes := buildTxSetForTest(t, 8)
	require.Greater(t, len(wireNodes), 1)
	id := consensus.TxSetID(rawID)
	badRoot := shamap.WireNode{NodeID: make([]byte, shamap.NodeIDSize), Data: mismatchedInnerNode(t)}
	const peer = uint64(62)

	for _, test := range []struct {
		name  string
		nodes []shamap.WireNode
	}{
		{name: "bad root", nodes: []shamap.WireNode{badRoot}},
		{name: "bad root then valid root", nodes: append([]shamap.WireNode{badRoot}, wireNodes...)},
		{name: "bad root then non-root", nodes: []shamap.WireNode{badRoot, wireNodes[1]}},
		{name: "non-root", nodes: wireNodes[1:2]},
		{name: "non-root before root", nodes: []shamap.WireNode{wireNodes[1], wireNodes[0]}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newTxSetHarness()
			clock := time.Unix(1_700_000_000, 0)
			h.now = func() time.Time { return clock }
			h.StillNeeded(id)

			for range h.knobs.NormalTimeouts {
				require.Empty(t, txSetNodeRequests(h.net))
				clock = clock.Add(h.knobs.MinInterval)
				h.HandleData(ldFromWire(rawID, test.nodes), peer)
				h.Tick(clock)
			}

			assert.Empty(t, h.net.badData())
			assert.Empty(t, h.delivered)
			requests := h.net.calls("RequestTxSetMissingNodes")
			require.Len(t, requests, 1, "the timer asks every peer for the root")
			require.Len(t, requests[0].nodes, 1)
			assert.True(t, isShamapRootNodeID(requests[0].nodes[0]))
			state, ok := h.state(id)
			require.True(t, ok)
			assert.False(t, state.haveRoot)

			h.HandleData(ldFromWire(rawID, wireNodes), peer)
			assert.Equal(t, []consensus.TxSetID{id}, h.delivered)
		})
	}
}
