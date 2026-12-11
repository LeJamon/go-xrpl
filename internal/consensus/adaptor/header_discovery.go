package adaptor

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

const (
	// A header walk is useful only while the target is close enough that
	// replaying each successor is cheaper than rebuilding a full state tree.
	headerDiscoveryMaxRequests   = maxForwardDeltaGap * 2
	headerDiscoveryRetryInterval = 500 * time.Millisecond
	headerDiscoveryDeadline      = 10 * time.Second
	headerDiscoveryRepairBackoff = 5 * time.Second
	headerDiscoveryMaxRepairs    = 3
)

var (
	errHeaderDiscoveryConflict    = errors.New("header ancestry conflict")
	errHeaderDiscoveryUnavailable = errors.New("header ancestry unavailable")
)

// ledgerHeaderNetwork is optional so existing acquisition senders keep their
// narrow interface. OverlaySender implements it using the same liBASE wire
// request as a normal ledger-base acquisition; keeping the semantic method
// separate prevents a header-only walk from creating an inbound full-state
// acquisition.
type ledgerHeaderNetwork interface {
	RequestLedgerHeaderFromPeer(peerID uint64, hash [32]byte, seq uint32, indirect bool) error
}

type headerDiscoveryNetwork interface {
	ledgerHeaderNetwork
	IncPeerBadData(peerID uint64, reason string)
}

// headerDiscoveryHost is the coordinator side of a header walk.
type headerDiscoveryHost interface {
	findAcquisition(hash [32]byte) *inbound.Ledger
	chooseAcquisitionPeer(seq uint32, hash [32]byte, preferred uint64, excluded map[uint64]struct{}, replayOnly bool) (uint64, bool)
	// heldReplayBase reports why a walk's base is no longer held, if it is not.
	heldReplayBase(seq uint32, hash [32]byte) error
	localSeqHashAnchor() uint32
	cancelFrozenPivotForHeaderDiscovery(baseSeq uint32, baseHash [32]byte, targetSeq uint32, targetHash [32]byte)
	armCatchupTowardTargetWithPeer(peerHint uint64)
	headerChainCommitted(baseSeq uint32, baseHash [32]byte, targetSeq uint32, targetHash [32]byte, chain []header.LedgerHeader, peerID uint64)
}

// headerDiscovery runs one serial walk at a time from a trusted target back to
// the local replay anchor. mu may take the network view's lock and is never
// taken under another coordinator lock. Requests and host calls run after mu
// is released, on the calling goroutine.
type headerDiscovery struct {
	view    *networkView
	network headerDiscoveryNetwork // nil when the overlay cannot request headers
	host    headerDiscoveryHost
	stopped *atomic.Bool
	logger  *slog.Logger

	mu         sync.Mutex
	session    *headerDiscoverySession
	generation uint64
	// retired keeps the requests of ended walks until they expire, so late
	// replies are consumed without penalizing the peer.
	retired map[[32]byte]time.Time
}

// headerDiscoverySession is a serial walk from a trusted target to the local
// replay anchor. Headers are retained until the walk reaches the anchor, so a
// peer cannot make a partial or speculative chain look acquired.
type headerDiscoverySession struct {
	generation    uint64
	baseSeq       uint32
	baseHash      [32]byte
	targetSeq     uint32
	targetHash    [32]byte
	targetSource  catchupTargetSource
	nextSeq       uint32
	nextHash      [32]byte
	peerID        uint64
	attempts      uint16
	pending       bool
	terminal      bool
	repairAfter   time.Time
	repairRound   uint8
	deadline      time.Time
	lastSentAt    time.Time
	excludedPeers map[uint64]struct{}
	headers       map[uint32]header.LedgerHeader
}

func (current *headerDiscoverySession) target() catchupTarget {
	return catchupTarget{seq: current.targetSeq, hash: current.targetHash, source: current.targetSource}
}

// Caller holds mu. Repeated notifications for the same failure must not move
// the cooldown forward indefinitely.
func (current *headerDiscoverySession) markUnavailable(now time.Time) {
	current.pending = false
	current.terminal = true
	if current.repairAfter.IsZero() && current.repairRound < headerDiscoveryMaxRepairs {
		current.repairAfter = now.Add(headerDiscoveryRepairBackoff << current.repairRound)
	}
}

func (current *headerDiscoverySession) headerHashSeen(hash [32]byte) bool {
	if current == nil || hash == ([32]byte{}) {
		return false
	}
	for _, h := range current.headers {
		if h.Hash == hash {
			return true
		}
	}
	return false
}

func trustedHeaderDiscoverySource(source catchupTargetSource) bool {
	return source == catchupSourceQuorum
}

// Start admits a walk from the base ledger to the trusted target. It reports
// whether a walk toward the target is active or cooling down before a repair.
func (d *headerDiscovery) Start(baseSeq uint32, baseHash [32]byte, target catchupTarget, peerHint uint64) bool {
	if d.stopped.Load() || target.hash == ([32]byte{}) || !trustedHeaderDiscoverySource(target.source) {
		return false
	}
	if target.seq <= baseSeq || target.seq-baseSeq > maxForwardDeltaGap || baseHash == ([32]byte{}) {
		return false
	}
	if d.network == nil {
		return false
	}
	// Recheck the frontier at admission. Callers snapshot it before doing
	// service work, so a newer peer-only or withdrawn target must not start a
	// walk for stale evidence.
	currentTarget := d.view.Target()
	if !trustedHeaderDiscoverySource(currentTarget.source) ||
		currentTarget.seq != target.seq || currentTarget.hash != target.hash {
		return false
	}

	d.mu.Lock()
	if d.stopped.Load() {
		d.mu.Unlock()
		return false
	}
	var repairRound uint8
	if current := d.session; current != nil {
		if current.terminal &&
			(baseSeq > current.baseSeq || current.baseHash != baseHash) {
			// A completed fallback or ledger switch moved the replay anchor.
			// Retire the old terminal session so a later outage gets a fresh
			// bounded budget; a moving target alone must not reset a failed walk.
			d.rememberRequestsLocked(current)
			d.generation++
			d.session = nil
		} else if current.terminal && !current.repairAfter.IsZero() {
			// A failed walk can prevent its own anchor from advancing. Retry
			// the frozen trusted target after backoff, not the moving head, with
			// a bounded number of fresh request/deadline budgets per anchor.
			if time.Now().Before(current.repairAfter) {
				d.mu.Unlock()
				return true
			}
			if !d.view.StillTrusts(current.target()) {
				current.repairAfter = time.Time{}
				d.mu.Unlock()
				return false
			}
			target = current.target()
			repairRound = current.repairRound + 1
			peerHint = 0
			d.rememberRequestsLocked(current)
		} else {
			// The admitted target and replay base are immutable for this walk.
			// A newer validation is re-armed after it completes, so it cannot
			// replace the anchor while replies are in flight.
			active := !current.terminal
			d.mu.Unlock()
			return active
		}
	}
	d.generation++
	now := time.Now()
	current := &headerDiscoverySession{
		generation:    d.generation,
		baseSeq:       baseSeq,
		baseHash:      baseHash,
		targetSeq:     target.seq,
		targetHash:    target.hash,
		targetSource:  target.source,
		nextSeq:       target.seq,
		nextHash:      target.hash,
		peerID:        peerHint,
		repairRound:   repairRound,
		deadline:      now.Add(headerDiscoveryDeadline),
		excludedPeers: make(map[uint64]struct{}),
		headers:       make(map[uint32]header.LedgerHeader, target.seq-baseSeq),
	}
	d.session = current
	d.mu.Unlock()
	if repairRound > 0 {
		d.logger.Info("retrying header ancestry from preserved replay base",
			"base_seq", baseSeq, "target_seq", target.seq, "repair_round", repairRound)
	}

	d.host.cancelFrozenPivotForHeaderDiscovery(baseSeq, baseHash, target.seq, target.hash)
	if err := d.issueRequest(current.generation); err != nil {
		d.requestFailed(current.generation, err)
		d.retry(current.generation)
	}
	return true
}

func (d *headerDiscovery) issueRequest(generation uint64) error {
	if d.network == nil {
		return errHeaderDiscoveryUnavailable
	}

	d.mu.Lock()
	current := d.session
	if current == nil || current.generation != generation || current.terminal {
		d.mu.Unlock()
		return errHeaderDiscoveryUnavailable
	}
	now := time.Now()
	if !current.deadline.IsZero() && !now.Before(current.deadline) {
		current.markUnavailable(now)
		d.mu.Unlock()
		return errHeaderDiscoveryUnavailable
	}
	if current.attempts >= headerDiscoveryMaxRequests {
		current.markUnavailable(now)
		d.mu.Unlock()
		return errHeaderDiscoveryUnavailable
	}
	seq := current.nextSeq
	hash := current.nextHash
	peerHint := current.peerID
	excluded := make(map[uint64]struct{}, len(current.excludedPeers))
	for peerID := range current.excludedPeers {
		excluded[peerID] = struct{}{}
	}
	indirect := current.attempts > 0
	d.mu.Unlock()

	peerID, found := d.host.chooseAcquisitionPeer(seq, hash, peerHint, excluded, false)
	if !found {
		d.mu.Lock()
		if current = d.session; current != nil && current.generation == generation {
			current.attempts++
			current.pending = false
			current.lastSentAt = now
			if current.attempts >= headerDiscoveryMaxRequests {
				current.markUnavailable(now)
			}
		}
		d.mu.Unlock()
		return errHeaderDiscoveryUnavailable
	}

	d.mu.Lock()
	current = d.session
	now = time.Now()
	if current == nil || current.generation != generation || current.terminal ||
		current.nextSeq != seq || current.nextHash != hash {
		d.mu.Unlock()
		return errHeaderDiscoveryUnavailable
	}
	if !current.deadline.IsZero() && !now.Before(current.deadline) {
		current.markUnavailable(now)
		d.mu.Unlock()
		return errHeaderDiscoveryUnavailable
	}
	current.peerID = peerID
	current.attempts++
	current.pending = true
	current.lastSentAt = now
	d.mu.Unlock()

	return d.network.RequestLedgerHeaderFromPeer(peerID, hash, seq, indirect)
}

func (d *headerDiscovery) requestFailed(generation uint64, err error) {
	d.mu.Lock()
	current := d.session
	if current == nil || current.generation != generation {
		d.mu.Unlock()
		return
	}
	current.pending = false
	peerID := current.peerID
	seq := current.nextSeq
	hash := current.nextHash
	attempts := current.attempts
	if peerID != 0 {
		current.excludedPeers[peerID] = struct{}{}
	}
	if isAcquisitionDisconnectError(err) {
		current.peerID = 0
	}
	if current.attempts >= headerDiscoveryMaxRequests ||
		(!current.deadline.IsZero() && !time.Now().Before(current.deadline)) {
		current.markUnavailable(time.Now())
	}
	d.mu.Unlock()
	d.logger.Debug("header ancestry request unavailable",
		"error", err,
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
		"attempts", attempts,
	)
}

// Tick retries a silent request on another peer, expires the walk at its
// deadline, and re-arms catch-up once a failed walk's repair is due.
func (d *headerDiscovery) Tick(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	d.mu.Lock()
	current := d.session
	if current == nil || current.terminal {
		repair := current != nil && !current.repairAfter.IsZero() && !now.Before(current.repairAfter)
		d.mu.Unlock()
		if repair {
			d.host.armCatchupTowardTargetWithPeer(0)
		}
		return
	}
	if current.attempts >= headerDiscoveryMaxRequests {
		current.markUnavailable(now)
		d.mu.Unlock()
		return
	}
	if !current.deadline.IsZero() && !now.Before(current.deadline) {
		current.markUnavailable(now)
		d.mu.Unlock()
		return
	}
	if !current.lastSentAt.IsZero() && now.Sub(current.lastSentAt) < headerDiscoveryRetryInterval {
		d.mu.Unlock()
		return
	}
	if current.pending {
		if current.peerID != 0 {
			current.excludedPeers[current.peerID] = struct{}{}
		}
		current.peerID = 0
		current.pending = false
	}
	generation := current.generation
	d.mu.Unlock()

	if err := d.issueRequest(generation); err != nil {
		d.requestFailed(generation, err)
	}
}

func (d *headerDiscovery) Cancel() {
	d.mu.Lock()
	d.rememberRequestsLocked(d.session)
	d.generation++
	d.session = nil
	d.mu.Unlock()
}

func (d *headerDiscovery) rememberRequestsLocked(current *headerDiscoverySession) {
	if current == nil {
		return
	}
	if d.retired == nil {
		d.retired = make(map[[32]byte]time.Time)
	}
	expires := time.Now().Add(time.Minute)
	d.retired[current.nextHash] = expires
	for _, h := range current.headers {
		d.retired[h.Hash] = expires
	}
	for len(d.retired) > headerDiscoveryMaxRequests {
		var oldest [32]byte
		oldestExpiry := expires
		for hash, expiry := range d.retired {
			if !expiry.After(oldestExpiry) {
				oldest, oldestExpiry = hash, expiry
			}
		}
		delete(d.retired, oldest)
	}
}

func (d *headerDiscovery) retiredRequestLocked(hash [32]byte) bool {
	expires, known := d.retired[hash]
	if known && !time.Now().Before(expires) {
		delete(d.retired, hash)
		return false
	}
	return known
}

func (d *headerDiscovery) PeerGone(peerID uint64) {
	if peerID == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if current := d.session; current != nil && current.peerID == peerID {
		current.excludedPeers[peerID] = struct{}{}
		current.peerID = 0
		current.pending = false
		current.lastSentAt = time.Time{}
	}
}

// RepairPending reports whether a walk or its bounded repair budget may still
// prove the linkage. A verified replay base must not be discarded meanwhile.
func (d *headerDiscovery) RepairPending(now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.session
	if s == nil {
		return false
	}
	if !s.terminal {
		return now.Before(s.deadline)
	}
	return !s.repairAfter.IsZero() && now.Before(s.repairAfter.Add(headerDiscoveryDeadline))
}

// HandleReply consumes a ledger-base reply that belongs to a header walk and
// reports whether it did.
func (d *headerDiscovery) HandleReply(ld *message.LedgerData, peerID uint64) bool {
	if ld == nil || ld.HasRequestCookie() || ld.InfoType != message.LedgerInfoBase || len(ld.LedgerHash) != 32 {
		return false
	}
	var responseHash [32]byte
	copy(responseHash[:], ld.LedgerHash)
	activeAcquisition := d.host.findAcquisition(responseHash) != nil

	d.mu.Lock()
	current := d.session
	if current == nil || current.terminal {
		known := d.retiredRequestLocked(responseHash) ||
			current != nil && (current.nextHash == responseHash || current.headerHashSeen(responseHash))
		d.mu.Unlock()
		return known && !activeAcquisition
	}
	expected := current.nextHash
	expectedPeer := current.peerID
	pending := current.pending
	expectedSeq := current.nextSeq
	generation := current.generation
	baseSeq := current.baseSeq
	baseHash := current.baseHash
	seen := current.headerHashSeen(responseHash) || responseHash != expected && d.retiredRequestLocked(responseHash) && !activeAcquisition
	expired := !current.deadline.IsZero() && !time.Now().Before(current.deadline)
	current.pending = current.pending && !expired
	if expired {
		current.terminal = true
	}
	d.mu.Unlock()
	if expired {
		d.fail(generation, errHeaderDiscoveryUnavailable, peerID, errors.New("header ancestry deadline expired"))
		return true
	}
	if seen {
		// Header replies have no request identifier. A duplicate from a prior
		// step can arrive after the walk has advanced; consume known buffered
		// hashes without penalizing a healthy peer.
		return true
	}
	if !pending || expectedPeer == 0 || expectedPeer != peerID {
		return responseHash == expected && !activeAcquisition
	}
	if responseHash != expected {
		return false
	}

	h, err := decodeHeaderDiscoveryHeader(ld)
	if err != nil {
		d.retryPeer(generation, peerID, err)
		return true
	}
	if ld.LedgerSeq != expectedSeq || header.CalculateHash(*h) != expected {
		d.retryPeer(generation, peerID,
			fmt.Errorf("header does not match requested sequence/hash: requested %d/%x, got %d/%x", expectedSeq, expected[:8], h.LedgerIndex, h.Hash[:8]))
		return true
	}
	if h.LedgerIndex != expectedSeq {
		d.fail(generation, errHeaderDiscoveryConflict, peerID,
			fmt.Errorf("header sequence %d conflicts with requested sequence %d", h.LedgerIndex, expectedSeq))
		return true
	}
	if h.ParentHash == ([32]byte{}) {
		d.retryPeer(generation, peerID,
			fmt.Errorf("header %d has no parent hash", expectedSeq))
		return true
	}
	if expectedSeq == baseSeq+1 && h.ParentHash != baseHash {
		d.fail(generation, errHeaderDiscoveryConflict, peerID,
			fmt.Errorf("header parent %x does not reach replay base %x", h.ParentHash[:8], baseHash[:8]))
		return true
	}
	if d.entryConflicts(expectedSeq, expected, h.ParentHash) {
		d.fail(generation, errHeaderDiscoveryConflict, peerID,
			fmt.Errorf("header conflicts with trusted sequence evidence at %d", expectedSeq))
		return true
	}

	d.mu.Lock()
	current = d.session
	if current == nil || current.generation != generation || current.terminal || current.nextHash != expected {
		d.mu.Unlock()
		return true
	}
	h.Hash = expected
	current.headers[expectedSeq] = *h
	current.pending = false
	current.lastSentAt = time.Time{}
	complete := expectedSeq == current.baseSeq+1 && h.ParentHash == current.baseHash
	if !complete {
		if expectedSeq <= current.baseSeq+1 {
			d.mu.Unlock()
			d.fail(generation, errHeaderDiscoveryConflict, peerID, errors.New("header sequence walked below replay base"))
			return true
		}
		current.nextSeq = expectedSeq - 1
		current.nextHash = h.ParentHash
	}
	d.mu.Unlock()

	if complete {
		d.finish(generation, peerID, baseSeq, baseHash)
		return true
	}
	if err := d.issueRequest(generation); err != nil {
		d.requestFailed(generation, err)
	}
	return true
}

func (d *headerDiscovery) retryPeer(generation, peerID uint64, detail error) {
	d.requestFailed(generation, detail)
	d.network.IncPeerBadData(peerID, "ledger-header-ancestry")
	d.retry(generation)
}

func (d *headerDiscovery) retry(generation uint64) {
	d.mu.Lock()
	current := d.session
	active := current != nil && current.generation == generation && !current.terminal
	d.mu.Unlock()
	if !active {
		return
	}
	if err := d.issueRequest(generation); err != nil {
		d.requestFailed(generation, err)
	}
}

func decodeHeaderDiscoveryHeader(ld *message.LedgerData) (*header.LedgerHeader, error) {
	if len(ld.Nodes) == 0 || len(ld.Nodes[0].NodeData) == 0 {
		return nil, errors.New("header reply has no header node")
	}
	return decodePeerLedgerHeader(ld.Nodes[0].NodeData)
}

func decodePeerLedgerHeader(data []byte) (*header.LedgerHeader, error) {
	if len(data) < header.SizeBase {
		return nil, fmt.Errorf("invalid header node size: %d", len(data))
	}
	h, err := header.DeserializeHeader(data[:header.SizeBase], false)
	if err != nil {
		return nil, err
	}
	h.Hash = header.CalculateHash(*h)
	return h, nil
}

func (d *headerDiscovery) entryConflicts(seq uint32, hash, parentHash [32]byte) bool {
	entry, ok := d.view.SeqHash(seq)
	if ok && entry.hash != ([32]byte{}) && entry.hash != hash && entry.source >= seqHashSourceValidation {
		return true
	}
	if ok && entry.haveParent && entry.parentHash != parentHash && entry.parentFrom >= seqHashSourceValidation {
		return true
	}
	return false
}

func (d *headerDiscovery) fail(generation uint64, kind error, peerID uint64, detail error) {
	d.mu.Lock()
	current := d.session
	if current == nil || current.generation != generation {
		d.mu.Unlock()
		return
	}
	current.pending = false
	current.terminal = true
	if kind == errHeaderDiscoveryUnavailable {
		current.markUnavailable(time.Now())
	} else {
		current.repairAfter = time.Time{}
	}
	baseSeq := current.baseSeq
	baseHash := current.baseHash
	targetSeq := current.targetSeq
	targetHash := current.targetHash
	seq := current.nextSeq
	hash := current.nextHash
	repairRound, repairAfter := current.repairRound, current.repairAfter
	d.mu.Unlock()

	d.logger.Warn("header ancestry discovery failed",
		"kind", kind,
		"error", detail,
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
		"base_seq", baseSeq, "target_seq", targetSeq,
		"repair_round", repairRound, "retry_at", repairAfter,
	)
	if kind == errHeaderDiscoveryConflict {
		d.host.cancelFrozenPivotForHeaderDiscovery(baseSeq, baseHash, targetSeq, targetHash)
	}
	d.host.armCatchupTowardTargetWithPeer(peerID)
}

// finish publishes a walk that reached its base. The base and the local
// anchor are read before mu is taken; both name immutable walk state.
func (d *headerDiscovery) finish(generation, peerID uint64, baseSeq uint32, baseHash [32]byte) {
	baseErr := d.host.heldReplayBase(baseSeq, baseHash)
	localAnchor := d.host.localSeqHashAnchor()

	d.mu.Lock()
	current := d.session
	if current == nil || current.generation != generation || current.terminal {
		d.mu.Unlock()
		return
	}
	if !current.deadline.IsZero() && !time.Now().Before(current.deadline) {
		current.pending = false
		current.terminal = true
		d.mu.Unlock()
		d.fail(generation, errHeaderDiscoveryUnavailable, peerID, errors.New("header ancestry deadline expired"))
		return
	}
	if baseErr != nil {
		current.pending = false
		current.terminal = true
		d.mu.Unlock()
		d.fail(generation, errHeaderDiscoveryUnavailable, peerID, baseErr)
		return
	}

	// Validate the entire buffered chain before publishing any sequence hash.
	// This catches a late branch conflict without leaving a prefix visible to
	// replay policy.
	chain := make([]header.LedgerHeader, 0, current.targetSeq-current.baseSeq)
	parentHash := current.baseHash
	for seq := current.baseSeq + 1; ; seq++ {
		h, ok := current.headers[seq]
		if !ok || h.LedgerIndex != seq || h.Hash == ([32]byte{}) ||
			header.CalculateHash(h) != h.Hash || h.ParentHash != parentHash {
			current.pending = false
			current.terminal = true
			d.mu.Unlock()
			d.fail(generation, errHeaderDiscoveryConflict, peerID, errors.New("header walk is not contiguous"))
			return
		}
		if d.entryConflicts(seq, h.Hash, h.ParentHash) {
			current.pending = false
			current.terminal = true
			d.mu.Unlock()
			d.fail(generation, errHeaderDiscoveryConflict, peerID, fmt.Errorf("header walk conflicts at %d", seq))
			return
		}
		chain = append(chain, h)
		parentHash = h.Hash
		if seq == current.targetSeq {
			break
		}
	}

	// The target trust check and the sequence-map commit are one view
	// transaction. Once publication starts, target movement is handled by the
	// next arm rather than reported as a failed partially-published walk.
	trusted, committed := false, false
	if !d.stopped.Load() && (current.deadline.IsZero() || time.Now().Before(current.deadline)) {
		trusted, committed = d.view.CommitHeaderChain(current.target(), chain, localAnchor)
	}
	if !trusted || !committed {
		current.pending = false
		current.terminal = true
		d.mu.Unlock()
		if !trusted {
			d.fail(generation, errHeaderDiscoveryUnavailable, peerID, errors.New("trusted catch-up target changed during commit"))
		} else {
			d.fail(generation, errHeaderDiscoveryConflict, peerID, errors.New("sequence evidence changed during commit"))
		}
		return
	}

	targetSeq := current.targetSeq
	targetHash := current.targetHash
	d.rememberRequestsLocked(current)
	d.session = nil
	d.mu.Unlock()

	d.logger.Info("header ancestry discovery complete",
		"base_seq", baseSeq,
		"target_seq", targetSeq,
		"peer", peerID,
	)
	d.host.headerChainCommitted(baseSeq, baseHash, targetSeq, targetHash, chain, peerID)
}
