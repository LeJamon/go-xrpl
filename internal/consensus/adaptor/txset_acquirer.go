package adaptor

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
)

// txSetAcquirer fetches proposed transaction sets by ID during a consensus
// round. Its lock never nests with a router or coordinator lock: requests,
// charges, delivery and learning all run after it is released.
type txSetAcquirer struct {
	txSetAcquirerConfig

	// mu guards the in-flight acquisitions, whose SHAMaps accumulate across
	// TMLedgerData responses until complete, and the retry knobs, which tests
	// lower to avoid the production cadence.
	mu       sync.Mutex
	acquires map[consensus.TxSetID]*txSetAcquireState
	knobs    txSetRetryKnobs
}

type txSetAcquirerConfig struct {
	network    txSetNetwork
	chargePeer func(peerID uint64, reason string)
	localTx    func(consensus.TxID) ([]byte, error)
	// deliver hands a completed set to consensus.
	deliver func(consensus.TxSetID, [][]byte)
	// learn queues an acquired transaction for open-ledger admission.
	learn  func(txSetLearnJob)
	now    func() time.Time
	logger *slog.Logger
}

func newTxSetAcquirer(cfg txSetAcquirerConfig) *txSetAcquirer {
	return &txSetAcquirer{
		txSetAcquirerConfig: cfg,
		acquires:            make(map[consensus.TxSetID]*txSetAcquireState),
		knobs:               defaultTxSetRetryKnobs(),
	}
}

type txSetAcquireState struct {
	txMap         *shamap.SHAMap
	startedAt     time.Time
	lastUpdate    time.Time
	retainedBytes int64

	// Retry bookkeeping. lastRequest is when we most recently broadcast a
	// RequestTxSetMissingNodes. attempts is pure telemetry (the broadcast
	// count surfaced in logs). stallTicks counts no-progress timer ticks —
	// the give-up signal. peerNonProgress tracks consecutive
	// TMLedgerData responses from a peer that failed to extend the SHAMap;
	// peers at or over the per-peer threshold are skipped during the next
	// broadcast.
	lastRequest     time.Time
	attempts        int
	stallTicks      int
	peerNonProgress map[uint64]int

	// timedOut latches once the stall timer (Tick) has
	// re-triggered this acquisition — go-xrpl's analogue of rippled's
	// TransactionAcquire timeouts_ != 0. Once set, every subsequent
	// missing-nodes request (inbound or timer) is sent indirect
	// (query_type=qtINDIRECT) so peers relay it on our behalf.
	timedOut bool

	// dormant latches once stallTicks exceeds MaxStallTicks: the timer stops
	// actively re-requesting, but the partial SHAMap is RETAINED so a later
	// StillNeeded resumes the acquire from where it left off. The TTL
	// sweep still reclaims a truly-abandoned entry.
	dormant bool

	// completed distinguishes a successfully acquired set from recoverable
	// terminal failures. stillNeed revives failed acquisitions, but never a set
	// that was already delivered to consensus.
	completed bool

	// haveRoot latches once the real root node for this tx-set hash has been
	// installed. A fresh shamap.New carries a non-nil but EMPTY root, which
	// would let an empty tree "complete" with zero leaves; until haveRoot is
	// set the acquire only requests the root and can never complete.
	haveRoot bool

	// done latches a terminal acquire. Straggling data is charged and dropped;
	// only recoverable failures can be revived.
	done bool
}

const (
	// 60s covers a consensus round (~15s) plus retries with margin.
	txSetAcquireTTL = 60 * time.Second

	// Acquisition limits bound both the number of independently addressable
	// SHAMaps and the work or payload that any one peer response can retain.
	// The node ceiling matches the production serve-path hard cap. The byte
	// limits independently prevent a peer from turning a requested set into
	// unbounded process memory.
	txSetAcquireMaxActive      = 64
	txSetAcquireMaxReplyNodes  = 12288
	txSetAcquireMaxReplyBytes  = int64(message.MaxMessageSize)
	txSetAcquireMaxSetBytes    = int64(message.MaxMessageSize)
	txSetAcquireMaxGlobalBytes = 4 * txSetAcquireMaxSetBytes
)

func txSetReplyBytes(ld *message.LedgerData) (int64, bool) {
	if len(ld.Nodes) > txSetAcquireMaxReplyNodes {
		return 0, false
	}
	var total int64
	for _, node := range ld.Nodes {
		nodeBytes := int64(len(node.NodeID)) + int64(len(node.ID)) + int64(len(node.NodeData))
		if node.Depth != nil {
			nodeBytes += 4
		}
		if nodeBytes > txSetAcquireMaxReplyBytes-total {
			return 0, false
		}
		total += nodeBytes
	}
	return total, true
}

// Caller must hold a.mu.
func (a *txSetAcquirer) txSetRetainedBytesLocked() int64 {
	var total int64
	for _, state := range a.acquires {
		total += state.retainedBytes
	}
	return total
}

// Caller must hold a.mu.
func (a *txSetAcquirer) makeTxSetByteRoomLocked(state *txSetAcquireState, additional int64) bool {
	if additional < 0 || additional > txSetAcquireMaxSetBytes-state.retainedBytes {
		return false
	}
	for additional > txSetAcquireMaxGlobalBytes-a.txSetRetainedBytesLocked() {
		oldestID, ok := a.oldestDoneTxSetAcquireLocked(true, true, state)
		if !ok {
			return false
		}
		a.deleteTxSetAcquireLocked(oldestID)
	}
	return true
}

func (a *txSetAcquirer) reserveTxSetNodeBytes(txSetID consensus.TxSetID, state *txSetAcquireState, txMap *shamap.SHAMap, nodeBytes int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	current, ok := a.acquires[txSetID]
	if !ok || current != state || current.txMap != txMap || current.done ||
		!a.makeTxSetByteRoomLocked(current, nodeBytes) {
		return false
	}
	current.retainedBytes += nodeBytes
	return true
}

func (a *txSetAcquirer) releaseTxSetNodeBytes(txSetID consensus.TxSetID, state *txSetAcquireState, txMap *shamap.SHAMap, nodeBytes int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	current, ok := a.acquires[txSetID]
	if !ok || current != state || current.txMap != txMap {
		return
	}
	current.retainedBytes -= nodeBytes
}

// Caller must hold a.mu.
func (a *txSetAcquirer) releaseTxSetMapLocked(state *txSetAcquireState) {
	state.txMap = nil
	state.retainedBytes = 0
}

// Caller must hold a.mu.
func (a *txSetAcquirer) deleteTxSetAcquireLocked(txSetID consensus.TxSetID) {
	if state, ok := a.acquires[txSetID]; ok {
		a.releaseTxSetMapLocked(state)
		delete(a.acquires, txSetID)
	}
}

func txSetIDLess(left, right consensus.TxSetID) bool {
	for i := range left {
		if left[i] != right[i] {
			return left[i] < right[i]
		}
	}
	return false
}

// Caller must hold a.mu.
func (a *txSetAcquirer) oldestDoneTxSetAcquireLocked(
	dormant bool,
	retainedOnly bool,
	exclude *txSetAcquireState,
) (consensus.TxSetID, bool) {
	var oldestID consensus.TxSetID
	var oldestUpdate time.Time
	found := false
	for id, state := range a.acquires {
		if state == exclude || !state.done || state.dormant != dormant ||
			(retainedOnly && state.retainedBytes == 0) {
			continue
		}
		if !found || state.lastUpdate.Before(oldestUpdate) ||
			(state.lastUpdate.Equal(oldestUpdate) && txSetIDLess(id, oldestID)) {
			oldestID = id
			oldestUpdate = state.lastUpdate
			found = true
		}
	}
	return oldestID, found
}

// Caller must hold a.mu.
func (a *txSetAcquirer) makeTxSetAcquireRoomLocked() bool {
	if len(a.acquires) < txSetAcquireMaxActive {
		return true
	}
	for _, dormant := range []bool{false, true} {
		oldestID, ok := a.oldestDoneTxSetAcquireLocked(dormant, false, nil)
		if ok {
			a.deleteTxSetAcquireLocked(oldestID)
			return true
		}
	}

	// Every entry is active. A newly requested consensus position must not be
	// suppressed by older work, so replace the least-recently-updated acquire.
	// The ID tie-break keeps admission deterministic when timestamps match.
	var oldestID consensus.TxSetID
	var oldestUpdate time.Time
	found := false
	for id, state := range a.acquires {
		if state.done {
			continue
		}
		if !found || state.lastUpdate.Before(oldestUpdate) ||
			(state.lastUpdate.Equal(oldestUpdate) && txSetIDLess(id, oldestID)) {
			oldestID = id
			oldestUpdate = state.lastUpdate
			found = true
		}
	}
	if !found {
		return false
	}
	a.deleteTxSetAcquireLocked(oldestID)
	return true
}

// txSetRetryKnobs collects the tunable parameters of the tx-set acquire
// retry loop. The inbound path pipelines a re-request on every
// progressing reply (rate-limited by the RTT itself); the 250ms timer
// drives stalled acquires and owns the give-up decision.
//
//   - MinInterval: minimum spacing between successive TIMER broadcasts
//     for the same acquisition (250ms). An actively-progressing acquire
//     keeps lastRequest fresh, so the timer stays out of its way.
//   - MaxStallTicks: consecutive no-progress timer ticks before an
//     acquire goes dormant (20 ≈ 5s of continuous silence). Any
//     progressing inbound reply resets the counter, so this only fires
//     when a set is genuinely un-servable, not merely slow.
//   - PeerNonProgressThreshold: consecutive non-progressing
//     TMLedgerData replies from one peer before it is skipped on the
//     next broadcast. 3 is small enough to react quickly to a truly
//     stuck peer and large enough to ride out a transient empty reply.
type txSetRetryKnobs struct {
	MinInterval              time.Duration
	NormalTimeouts           int
	MaxStallTicks            int
	PeerNonProgressThreshold int
}

type txSetNetwork interface {
	RequestTxSetMissingNodes(id consensus.TxSetID, nodeIDs [][]byte, excluded map[uint64]bool, indirect bool) error
	RequestTxSetMissingNodesFromPeer(id consensus.TxSetID, nodeIDs [][]byte, peerID uint64, indirect bool) error
	PeerWithTxSet(target [32]byte, exclude uint64) (uint64, bool)
	NotePeerHasTxSet(peerID uint64, hash [32]byte) bool
}

func defaultTxSetRetryKnobs() txSetRetryKnobs {
	return txSetRetryKnobs{
		MinInterval:              250 * time.Millisecond,
		NormalTimeouts:           4,
		MaxStallTicks:            20,
		PeerNonProgressThreshold: 3,
	}
}

// learnTxFromLeaf queues the transaction carried by an acquired tx-set
// leaf for open-ledger admission and, on acceptance, active relay.
// A tx-set leaf is a tnTRANSACTION_NM node whose wire form is
// `tx_blob || WireTypeTransaction`; inner nodes and malformed data are
// skipped by the trailing-type-byte check. Membership and execution happen
// on a transaction worker, never on the consensus router. A tx the open
// ledger already holds is not resubmitted. The submit is peer-sourced and
// the relay reuses relayTransaction exactly as handleTransaction does for an inbound
// TMTransaction (see handleTransaction), excluding originPeer and every other
// recorded source — so a set the node only holds transiently still pushes its
// novel txs to peers instead of relying on the slower TMHaveTransactions announce.
//
// We deliberately do not keep a per-acquisition node cache: the acquired
// node is already held in txMap and the missing-leaf local-fill (below)
// re-sources tx leaves from the open-ledger pool, so a cache has no role
// here.
func (a *txSetAcquirer) learnTxFromLeaf(originPeer uint64, wire []byte) {
	if len(wire) < 2 || protocol.WireType(wire[len(wire)-1]) != protocol.WireTypeTransaction {
		return
	}
	leaf, err := shamap.NewTransactionLeafFromWire(wire)
	if err != nil {
		return
	}
	item := leaf.Item()
	if item == nil {
		return
	}
	a.learn(txSetLearnJob{
		peer: originPeer,
		id:   item.Key(),
		blob: bytes.Clone(item.Data()),
	})
}

// txLeafWire frames a raw transaction blob as a SHAMap transaction-leaf
// node: `tx_blob || WireTypeTransaction`. The SHAMap wire decoders reverse
// this framing.
func txLeafWire(blob []byte) []byte {
	wire := make([]byte, len(blob)+1)
	copy(wire, blob)
	wire[len(blob)] = byte(protocol.WireTypeTransaction)
	return wire
}

// buildExcludedPeers returns the set of peer IDs whose consecutive
// non-progress count has reached threshold, so the next missing-nodes
// request can route around them. Returns nil when none qualify (a nil
// map is a valid empty exclusion set for RequestTxSetMissingNodes).
func buildExcludedPeers(peerNonProgress map[uint64]int, threshold int) map[uint64]bool {
	var excluded map[uint64]bool
	for pid, count := range peerNonProgress {
		if count >= threshold {
			if excluded == nil {
				excluded = make(map[uint64]bool)
			}
			excluded[pid] = true
		}
	}
	return excluded
}

// missingNodeIDs projects the wire NodeID bytes of every still-missing
// SHAMap node, in order, for RequestTxSetMissingNodes.
func missingNodeIDs(missing []shamap.MissingNode) [][]byte {
	nodeIDs := make([][]byte, len(missing))
	for i, m := range missing {
		nodeIDs[i] = m.NodeID.Bytes()
	}
	return nodeIDs
}

// HandleData consumes a TMLedgerData{type=liTS_CANDIDATE} response on the
// router loop. Each node is a SHAMap node (root/inner/leaf), not a raw
// transaction. It accumulates nodes across responses, then either finishes
// (→ deliver) or requests missing nodes. State is keyed by tx-set ID so
// partial responses can resume.
//
// originPeer is the peer ID of the sender, used to attribute non-progress
// for per-peer de-prioritization.
func (a *txSetAcquirer) HandleData(ld *message.LedgerData, originPeer uint64) {
	if len(ld.LedgerHash) != 32 {
		return
	}
	_, withinReplyLimit := txSetReplyBytes(ld)
	if !withinReplyLimit {
		a.logger.Info("tx-set sync: reply exceeds resource limit",
			"t", "consensus", "event", "txset-resource-limit",
			"node_count", len(ld.Nodes))
		if originPeer != 0 {
			a.chargePeer(originPeer, "txset-resource-limit")
		}
		return
	}
	var txSetID consensus.TxSetID
	copy(txSetID[:], ld.LedgerHash)

	a.mu.Lock()
	a.sweepStaleTxSetAcquireLocked(a.now())
	state, exists := a.acquires[txSetID]
	if !exists || state.done {
		a.mu.Unlock()
		return
	}

	if len(ld.Nodes) == 0 {
		state.peerNonProgress[originPeer]++
		a.mu.Unlock()
		return
	}
	for i := range ld.Nodes {
		node := &ld.Nodes[i]
		if len(node.NodeData) == 0 {
			a.mu.Unlock()
			return
		}
		id, err := node.SHAMapNodeID()
		if err != nil {
			a.mu.Unlock()
			return
		}
		node.NodeID = id.Bytes()
		node.ID = nil
		node.Depth = nil
	}

	if state.txMap == nil {
		state.txMap = shamap.New(shamap.TypeTransaction)
		if err := state.txMap.StartSync(); err != nil {
			a.deleteTxSetAcquireLocked(txSetID)
			a.mu.Unlock()
			a.logger.Info("tx-set sync: StartSync failed",
				"t", "consensus", "event", "txset-reject",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"error", err.Error())
			return
		}
	}
	state.lastUpdate = a.now()
	txMap := state.txMap
	haveRoot := state.haveRoot
	a.mu.Unlock()

	resourceLimited := false
	defer func() {
		if !resourceLimited {
			return
		}
		a.mu.Lock()
		state, exists := a.acquires[txSetID]
		if !exists || state.retainedBytes != 0 {
			a.mu.Unlock()
			return
		}
		a.deleteTxSetAcquireLocked(txSetID)
		a.mu.Unlock()
	}()

	// Root NodeID is 33 zero bytes. AddRootNode is idempotent
	// (ErrRootAlreadySet treated as success). rootAccepted feeds
	// per-peer progress accounting so a peer whose reply contains
	// only the root still counts as making progress.
	rootAccepted := false
	badRootProvided := false
	for _, node := range ld.Nodes {
		if !isShamapRootNodeID(node.NodeID) {
			continue
		}
		nodeBytes := int64(len(node.NodeID)) + int64(len(node.NodeData))
		reserved := haveRoot || a.reserveTxSetNodeBytes(txSetID, state, txMap, nodeBytes)
		if !reserved {
			resourceLimited = true
			continue
		}
		err := txMap.AddRootNode([32]byte(txSetID), node.NodeData)
		switch {
		case err == nil:
			rootAccepted = true
		case errors.Is(err, shamap.ErrRootAlreadySet):
			rootAccepted = true
			if !haveRoot {
				a.releaseTxSetNodeBytes(txSetID, state, txMap, nodeBytes)
			}
		default:
			badRootProvided = true
			if !haveRoot {
				a.releaseTxSetNodeBytes(txSetID, state, txMap, nodeBytes)
			}
			a.logger.Info("tx-set sync: AddRootNode failed",
				"t", "consensus", "event", "txset-reject",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"error", err.Error())
		}
		continue
	}
	if rootAccepted && !haveRoot {
		haveRoot = true
		a.mu.Lock()
		state.haveRoot = true
		a.mu.Unlock()
	}

	// Process nodes in wire order. A bad root is tolerated and processing
	// continues, while a bad non-root invalidates the reply immediately.
	added := 0
	duplicates := 0
	replyValid := true
	for _, node := range ld.Nodes {
		if isShamapRootNodeID(node.NodeID) {
			continue
		}
		parsedID, err := shamap.ParseNodeID(node.NodeID)
		if err != nil {
			replyValid = false
			a.logger.Debug("tx-set sync: malformed node ID",
				"t", "consensus", "event", "txset-node-reject",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"node_id_len", len(node.NodeID),
				"error", err.Error())
			break
		}
		nodeBytes := int64(len(node.NodeID)) + int64(len(node.NodeData))
		if !a.reserveTxSetNodeBytes(txSetID, state, txMap, nodeBytes) {
			resourceLimited = true
			continue
		}
		res, err := txMap.AddKnownNodeByID(parsedID, node.NodeData)
		if res != shamap.NodeUseful {
			a.releaseTxSetNodeBytes(txSetID, state, txMap, nodeBytes)
		}
		if res == shamap.NodeReRequest {
			continue
		}
		if res == shamap.NodeInvalid {
			replyValid = false
			a.logger.Debug("tx-set sync: node rejected",
				"t", "consensus", "event", "txset-node-reject",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"node_id", fmt.Sprintf("%x", node.NodeID),
				"node_data_len", len(node.NodeData),
				"error", err)
			break
		}
		if res == shamap.NodeDuplicate {
			duplicates++
			continue
		}
		added++
		a.learnTxFromLeaf(originPeer, node.NodeData)
	}

	if !replyValid {
		a.mu.Lock()
		if originPeer != 0 {
			state.peerNonProgress[originPeer]++
		}
		a.mu.Unlock()
		if !haveRoot {
			a.mu.Lock()
			indirect := state.timedOut
			a.mu.Unlock()
			if err := a.requestTxSetRoot(txSetID, originPeer, indirect); err != nil {
				a.logger.Info("tx-set sync: root request failed",
					"t", "consensus", "event", "txset-reject",
					"txset", fmt.Sprintf("%x", txSetID[:8]),
					"error", err.Error())
			}
		}
		return
	}

	if !haveRoot {
		a.mu.Lock()
		if originPeer != 0 {
			if badRootProvided {
				state.peerNonProgress[originPeer] = 0
			} else {
				state.peerNonProgress[originPeer]++
			}
		}
		if badRootProvided {
			now := a.now()
			state.dormant = false
			state.attempts++
			state.lastRequest = now
			state.lastUpdate = now
		}
		indirect := state.timedOut
		a.mu.Unlock()
		if err := a.requestTxSetRoot(txSetID, originPeer, indirect); err != nil {
			a.logger.Info("tx-set sync: root request failed",
				"t", "consensus", "event", "txset-reject",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"error", err.Error())
		}
		return
	}

	if err := txMap.FinishSync(); err != nil {
		// Request the missing nodes. Before going to peers, fill any
		// missing TX-leaf nodes from our own pending pool. For
		// tnTRANSACTION_NM the leaf-node hash equals the tx ID, so a
		// single tx-ID lookup resolves the leaf.
		missing := txMap.GetMissingNodes(256, nil)
		if len(missing) == 0 {
			// Root present but the map is inconsistent: terminal. Latch done
			// and KEEP the entry (TTL reclaims it); StillNeeded can
			// revive it. Deleting would let the next straggler recreate a fresh
			// empty acquire.
			a.markTxSetFailed(txSetID)
			a.logger.Info("tx-set sync: stuck",
				"t", "consensus", "event", "txset-reject",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"err", err.Error())
			return
		}

		a.mu.Lock()
		filledFromPool := a.fillTxSetFromLocalPool(txSetID, state, missing)
		a.mu.Unlock()
		var remaining []shamap.MissingNode
		if filledFromPool > 0 {
			if syncErr := txMap.FinishSync(); syncErr == nil {
				// Tree complete after local fill — remaining stays empty,
				// falling through to the leaf-walk + engine feed below.
				a.logger.Info("tx-set sync: completed via local pool",
					"t", "consensus", "event", "txset-local-fill",
					"txset", fmt.Sprintf("%x", txSetID[:8]),
					"filled", filledFromPool,
					"non_root_added", added,
				)
			} else {
				// Still incomplete — recompute remaining via the SHAMap
				// since AddKnownNode may have revealed deeper holes.
				remaining = txMap.GetMissingNodes(256, nil)
			}
		} else {
			// Nothing sourced locally; every node is still missing.
			remaining = missing
		}

		if len(remaining) > 0 {
			madeProgress := added > 0 || rootAccepted
			validAllDuplicate := duplicates > 0 && added == 0 && !rootAccepted
			a.mu.Lock()
			// Knobs are read under mu so a test override can't tear a
			// half-updated struct into the hot path.
			knobs := a.knobs
			if !madeProgress && !validAllDuplicate {
				// No fresh attach: do NOT re-request inline — that would let a
				// junk/empty-reply peer amplify into a broadcast storm; let the
				// 250ms stall timer drive it.
				if originPeer != 0 && !resourceLimited {
					state.peerNonProgress[originPeer]++
				}
				a.mu.Unlock()
				a.logger.Debug("tx-set sync: no-progress reply, deferring to timer",
					"t", "consensus", "event", "txset-retry-defer",
					"txset", fmt.Sprintf("%x", txSetID[:8]),
					"missing", len(remaining),
				)
				return
			}
			// Useful reply: pipeline the next missing-nodes request
			// IMMEDIATELY. A valid duplicate is useful even though it does not
			// attach a fresh node.
			// The RTT itself rate-limits (one re-request per received reply),
			// so there is no storm and no MinInterval gate is needed. A fresh
			// lastRequest keeps the stall timer out of an actively-progressing
			// acquire; un-dormant so a resumed acquire keeps pipelining.
			// Give-up lives only on the timer.
			if originPeer != 0 {
				state.peerNonProgress[originPeer] = 0
			}
			state.dormant = false
			state.attempts++
			state.lastRequest = a.now()
			state.lastUpdate = state.lastRequest
			excluded := buildExcludedPeers(state.peerNonProgress, knobs.PeerNonProgressThreshold)
			attempts := state.attempts
			indirect := state.timedOut
			a.mu.Unlock()

			nodeIDs := missingNodeIDs(remaining)
			a.logger.Info("tx-set sync: requesting missing nodes",
				"t", "consensus", "event", "txset-retry",
				"txset", fmt.Sprintf("%x", txSetID[:8]),
				"non_root_added", added,
				"filled_local", filledFromPool,
				"missing", len(remaining),
				"attempts", attempts,
				"excluded_peers", len(excluded),
				"indirect", indirect,
			)
			if reqErr := a.requestTxSetMissingNodesUnicast(txSetID, nodeIDs, originPeer, excluded, indirect); reqErr != nil {
				a.logger.Info("tx-set sync: missing-nodes request failed",
					"t", "consensus", "event", "txset-reject",
					"txset", fmt.Sprintf("%x", txSetID[:8]),
					"error", reqErr.Error())
			}
			return
		}
	}

	// Walk leaves into blobs, then replace the completed map with a lightweight
	// terminal tombstone. Stragglers are dropped without retaining the SHAMap
	// payload until the TTL sweep.
	blobs := make([][]byte, 0, added+1)
	if err := txMap.ForEach(func(item *shamap.Item) bool {
		blobs = append(blobs, item.Data())
		return true
	}); err != nil {
		a.deleteTxSetAcquire(txSetID)
		return
	}
	a.markTxSetComplete(txSetID)

	a.logger.Info("received tx-set from peer",
		"t", "consensus", "event", "txset-recv",
		"txset", fmt.Sprintf("%x", txSetID[:8]),
		"node_count", len(ld.Nodes),
		"tx_count", len(blobs))

	if len(blobs) == 0 {
		return
	}

	a.deliver(txSetID, blobs)
}

func (a *txSetAcquirer) deleteTxSetAcquire(txSetID consensus.TxSetID) {
	a.mu.Lock()
	a.deleteTxSetAcquireLocked(txSetID)
	a.mu.Unlock()
}

func (a *txSetAcquirer) markTxSetComplete(txSetID consensus.TxSetID) {
	a.mu.Lock()
	if state, ok := a.acquires[txSetID]; ok {
		state.done = true
		state.completed = true
		a.releaseTxSetMapLocked(state)
	}
	a.mu.Unlock()
}

func (a *txSetAcquirer) markTxSetFailed(txSetID consensus.TxSetID) {
	a.mu.Lock()
	if state, ok := a.acquires[txSetID]; ok {
		state.done = true
		state.dormant = true
		state.completed = false
	}
	a.mu.Unlock()
}

// requestTxSetRoot (re)fetches the SHAMap root (the 33-byte zero node ID) of a
// tx-set. It unicasts to the replying peer when known, falling back to a
// broadcast when the origin is unknown. Both paths skip Adaptor.RequestTxSet so
// onTxSetRequested (StillNeeded) does not reset the acquire's stall
// bookkeeping.
func (a *txSetAcquirer) requestTxSetRoot(txSetID consensus.TxSetID, originPeer uint64, indirect bool) error {
	rootID := [][]byte{make([]byte, shamap.NodeIDSize)}
	if originPeer != 0 {
		return a.network.RequestTxSetMissingNodesFromPeer(txSetID, rootID, originPeer, indirect)
	}
	return a.network.RequestTxSetMissingNodes(txSetID, rootID, nil, indirect)
}

// requestTxSetMissingNodesUnicast pipelines the next missing-nodes request to
// the single replying peer. It falls back to a filtered broadcast only when the
// origin is unknown (peerID 0, e.g. tests); the excluded set applies solely to
// that fallback, being irrelevant to a unicast.
func (a *txSetAcquirer) requestTxSetMissingNodesUnicast(txSetID consensus.TxSetID, nodeIDs [][]byte, originPeer uint64, excluded map[uint64]bool, indirect bool) error {
	if originPeer != 0 {
		return a.network.RequestTxSetMissingNodesFromPeer(txSetID, nodeIDs, originPeer, indirect)
	}
	return a.network.RequestTxSetMissingNodes(txSetID, nodeIDs, excluded, indirect)
}

// fillTxSetFromLocalPool satisfies as many of the still-missing tx-leaf
// nodes as it can from the local pending-tx pool, returning the number
// filled. For tnTRANSACTION_NM the leaf-node hash equals the tx ID, so a
// single localTx lookup resolves the leaf — avoiding a peer round-trip for a
// tx we already hold. Shared by the inbound (HandleData) and timer
// (Tick) paths. Both callers run on the router loop and hold mu while this
// updates retained-byte accounting.
func (a *txSetAcquirer) fillTxSetFromLocalPool(txSetID consensus.TxSetID, state *txSetAcquireState, missing []shamap.MissingNode) int {
	filled := 0
	for _, m := range missing {
		blob, err := a.localTx(consensus.TxID(m.Hash))
		if err != nil || len(blob) == 0 {
			continue
		}
		wire := txLeafWire(blob)
		nodeBytes := int64(shamap.NodeIDSize) + int64(len(wire))
		current, ok := a.acquires[txSetID]
		if !ok || current != state || current.txMap == nil ||
			!a.makeTxSetByteRoomLocked(current, nodeBytes) {
			continue
		}
		if addErr := current.txMap.AddKnownNode(m.Hash, wire); addErr == nil {
			current.retainedBytes += nodeBytes
			filled++
		}
	}
	return filled
}

// admitTxSetStillNeeded records a new acquisition or revives a recoverable
// one, leaving completed acquisitions latched. Timeout history is clamped
// rather than reset.
func (a *txSetAcquirer) admitTxSetStillNeeded(txSetID consensus.TxSetID) bool {
	if txSetID == (consensus.TxSetID{}) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.sweepStaleTxSetAcquireLocked(now)
	state, ok := a.acquires[txSetID]
	if !ok {
		if !a.makeTxSetAcquireRoomLocked() {
			return false
		}
		a.acquires[txSetID] = &txSetAcquireState{
			startedAt:       now,
			lastUpdate:      now,
			lastRequest:     now,
			peerNonProgress: make(map[uint64]int),
		}
		return true
	}
	state.lastUpdate = now
	if state.done && state.completed {
		return true
	}
	state.done = false
	state.dormant = false
	state.stallTicks = min(state.stallTicks, a.knobs.NormalTimeouts)
	state.attempts = 0
	state.lastRequest = now
	return true
}

// StillNeeded runs on the engine goroutine whenever consensus asks for a set.
func (a *txSetAcquirer) StillNeeded(txSetID consensus.TxSetID) {
	_ = a.admitTxSetStillNeeded(txSetID)
}

// sweepStaleTxSetAcquireLocked drops entries older than txSetAcquireTTL.
// Caller must hold a.mu.
func (a *txSetAcquirer) sweepStaleTxSetAcquireLocked(now time.Time) {
	cutoff := now.Add(-txSetAcquireTTL)
	for id, state := range a.acquires {
		if state.lastUpdate.Before(cutoff) {
			a.deleteTxSetAcquireLocked(id)
		}
	}
}

// Tick re-requests the still-missing nodes of any in-flight tx-set acquisition
// whose inbound responses have gone quiet, and sweeps entries past their TTL.
// It fires every 250ms.
//
// The inbound path (HandleData) pipelines a re-request on every
// progressing reply. When a peer falls silent mid-acquire nothing re-requests
// the remaining nodes, so the acquisition would stall until the 60s TTL sweep;
// under load that drops the node into wrongLedger and the mixed network below
// quorum. This timer is the missing driver. Each firing on a stalled acquire
// is a no-progress tick (stallTicks); past MaxStallTicks the
// acquire goes dormant, RETAINING its partial map rather than deleting it, so
// a later StillNeeded / progressing reply can resume it. Because the
// inbound path keeps lastRequest fresh while making progress, the MinInterval
// gate keeps this timer out of an actively-progressing acquire and only fires
// once responses stop arriving.
//
// A stalled tick re-requests by broadcast (filtered by the non-progress
// exclusion set) rather than adding one targeted peer at a time: under the
// high-throughput stalls this drives, fanning out to find any server fast
// matters more than minimising duplicate requests.
//
// Runs on the router loop (same as HandleData), so reading state.txMap here
// never races the inbound path.
func (a *txSetAcquirer) Tick(now time.Time) {
	type txSetKick struct {
		id       consensus.TxSetID
		nodeIDs  [][]byte
		excluded map[uint64]bool
		attempts int
		missing  int
	}
	type txSetDrop struct {
		id       consensus.TxSetID
		attempts int
		missing  int
	}
	type txSetComplete struct {
		id     consensus.TxSetID
		txMap  *shamap.SHAMap
		filled int
	}
	type txSetTerminal struct {
		id       consensus.TxSetID
		attempts int
		err      error
	}
	var kicks []txSetKick
	var drops []txSetDrop
	var completes []txSetComplete
	var terminals []txSetTerminal
	var rootKicks []consensus.TxSetID

	a.mu.Lock()
	a.sweepStaleTxSetAcquireLocked(now)
	knobs := a.knobs
	for id, state := range a.acquires {
		if state.done {
			continue
		}
		// Only re-trigger once the inbound path has been quiet for a full
		// cadence window. An actively progressing acquire keeps
		// lastRequest fresh and is skipped here.
		if !state.lastRequest.IsZero() && now.Sub(state.lastRequest) < knobs.MinInterval {
			continue
		}
		// A dormant acquire has given up actively re-requesting but keeps
		// its partial map for a StillNeeded resume; the TTL sweep
		// reclaims it if it stays abandoned.
		if state.dormant {
			continue
		}
		if !state.haveRoot {
			// Rootless acquire: its empty root exposes no missing nodes, so
			// GetMissingNodes can't drive it. Re-request the root (broadcast
			// fallback for a silent peer) with the same stall accounting as any
			// stalled re-trigger.
			state.stallTicks++
			state.timedOut = true
			if state.stallTicks > knobs.MaxStallTicks {
				state.dormant = true
				state.done = true
				drops = append(drops, txSetDrop{id: id, attempts: state.attempts, missing: 0})
				continue
			}
			if state.stallTicks < knobs.NormalTimeouts {
				continue
			}
			state.attempts++
			state.lastRequest = now
			rootKicks = append(rootKicks, id)
			continue
		}
		missing := state.txMap.GetMissingNodes(256, nil)
		if len(missing) == 0 {
			state.done = true
			if err := state.txMap.FinishSync(); err == nil {
				state.completed = true
				completes = append(completes, txSetComplete{id: id, txMap: state.txMap})
			} else {
				state.dormant = true
				state.completed = false
				terminals = append(terminals, txSetTerminal{id: id, attempts: state.attempts, err: err})
			}
			continue
		}
		// Before re-requesting from peers, source any still-missing tx-leaf
		// nodes from our own pending pool — the same local fill the inbound
		// path performs (HandleData). If the pool has grown since the
		// last inbound reply it can complete the tree outright. localTx is a
		// local pool read and txMap is owned by the router loop, so the
		// fill is safe under mu.
		filled := a.fillTxSetFromLocalPool(id, state, missing)
		var finishErr error
		if filled > 0 {
			finishErr = state.txMap.FinishSync()
			if finishErr == nil {
				state.done = true
				state.completed = true
				completes = append(completes, txSetComplete{id: id, txMap: state.txMap, filled: filled})
				continue
			}
			missing = state.txMap.GetMissingNodes(256, nil)
		}
		if len(missing) == 0 {
			state.done = true
			state.dormant = true
			state.completed = false
			terminals = append(terminals, txSetTerminal{id: id, attempts: state.attempts, err: finishErr})
			continue
		}
		// Past MaxStallTicks the acquire goes dormant: it RETAINS its partial
		// map (only the TTL sweep or an explicit resume reclaims it) instead
		// of being deleted, so consensus re-asking picks up where it left off.
		state.stallTicks++
		state.timedOut = true
		if state.stallTicks > knobs.MaxStallTicks {
			// Give up: latch dormant AND done so stragglers are dropped, while
			// KEEPING the partial map. Only StillNeeded revives it; the
			// TTL sweep reclaims it if it stays abandoned.
			state.dormant = true
			state.done = true
			drops = append(drops, txSetDrop{id: id, attempts: state.attempts, missing: len(missing)})
			continue
		}
		if state.stallTicks < knobs.NormalTimeouts {
			continue
		}
		state.attempts++
		state.lastRequest = now
		excluded := buildExcludedPeers(state.peerNonProgress, knobs.PeerNonProgressThreshold)
		nodeIDs := missingNodeIDs(missing)
		kicks = append(kicks, txSetKick{id: id, nodeIDs: nodeIDs, excluded: excluded, attempts: state.attempts, missing: len(missing)})
	}
	a.mu.Unlock()

	for _, c := range completes {
		a.finalizeCompletedTxSet(c.id, c.txMap, c.filled)
	}
	for _, terminal := range terminals {
		a.logger.Info("tx-set sync: terminal invalid map",
			"t", "consensus", "event", "txset-reject",
			"txset", fmt.Sprintf("%x", terminal.id[:8]),
			"attempts", terminal.attempts,
			"error", terminal.err,
		)
	}
	for _, d := range drops {
		// Dormant + done, not deleted: the partial map is retained so a later
		// StillNeeded resumes the acquire, and the TTL sweep reclaims
		// it if it stays abandoned.
		a.logger.Info("tx-set sync: stall limit reached, acquire dormant",
			"t", "consensus", "event", "txset-dormant",
			"txset", fmt.Sprintf("%x", d.id[:8]),
			"attempts", d.attempts,
			"missing", d.missing,
		)
	}
	for _, id := range rootKicks {
		a.logger.Info("tx-set sync: timer root re-request",
			"t", "consensus", "event", "txset-timer-root",
			"txset", fmt.Sprintf("%x", id[:8]),
		)
		// Broadcast the root fetch (post-stall → indirect). Uses the
		// missing-nodes path, not RequestTxSet, so onTxSetRequested does not
		// reset the stall accounting we just advanced.
		if err := a.requestTxSetRoot(id, 0, true); err != nil {
			a.logger.Info("tx-set sync: timer root request failed",
				"t", "consensus", "event", "txset-reject",
				"txset", fmt.Sprintf("%x", id[:8]),
				"error", err.Error())
		}
	}
	for _, k := range kicks {
		a.logger.Info("tx-set sync: timer re-trigger",
			"t", "consensus", "event", "txset-timer-retry",
			"txset", fmt.Sprintf("%x", k.id[:8]),
			"missing", k.missing,
			"attempts", k.attempts,
			"excluded_peers", len(k.excluded),
		)
		// Timer re-triggers are always post-stall, so always indirect.
		if err := a.network.RequestTxSetMissingNodes(k.id, k.nodeIDs, k.excluded, true); err != nil {
			a.logger.Info("tx-set sync: timer missing-nodes request failed",
				"t", "consensus", "event", "txset-reject",
				"txset", fmt.Sprintf("%x", k.id[:8]),
				"error", err.Error())
		}
	}
}

func (a *txSetAcquirer) finalizeCompletedTxSet(txSetID consensus.TxSetID, txMap *shamap.SHAMap, filled int) {
	blobs := make([][]byte, 0)
	if err := txMap.ForEach(func(item *shamap.Item) bool {
		blobs = append(blobs, item.Data())
		return true
	}); err != nil {
		a.deleteTxSetAcquire(txSetID)
		return
	}
	// Keep a lightweight tombstone so stragglers are dropped; the retained
	// SHAMap payload is released immediately.
	a.markTxSetComplete(txSetID)
	if len(blobs) == 0 {
		return
	}
	a.logger.Info("tx-set sync: completed on retry",
		"t", "consensus", "event", "txset-complete",
		"txset", fmt.Sprintf("%x", txSetID[:8]),
		"filled", filled,
		"tx_count", len(blobs))
	a.deliver(txSetID, blobs)
}

// isShamapRootNodeID matches the SHAMap root wire encoding (33 zero bytes
// = zero path + depth=0).
func isShamapRootNodeID(b []byte) bool {
	if len(b) != shamap.NodeIDSize {
		return false
	}
	for _, by := range b {
		if by != 0 {
			return false
		}
	}
	return true
}
