package adaptor

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// networkView is what peers and validations report about the network: peer
// ledger tips, the sequence-to-hash ancestry and the catch-up target. It holds
// no callbacks, so mu is a leaf: it may be taken under any coordinator lock and
// never calls out while held.
type networkView struct {
	mu                     sync.RWMutex
	peerStates             map[peermanagement.PeerID]peerLedgerState
	peerAvailabilityMisses map[uint64]peerAvailabilityMiss
	peerStatusCandidates   map[peermanagement.PeerID]peerStatus
	seqHash                map[uint32]ledgerHashEntry
	seqHashAnchor          uint32
	catchup                catchupTarget
	linkageWait            catchupLinkageWait
	peerStatusEvidence     bool
}

// peerLedgerState tracks the latest ledger info reported by a peer.
type peerLedgerState struct {
	LedgerSeq  uint32
	LedgerHash [32]byte
	parentHash [32]byte
	haveParent bool
}

type peerStatus struct {
	peerLedgerState
	peerID peermanagement.PeerID
}

// catchupTarget is the highest (seq,hash) the router is driving a bounded
// consensus catch-up toward, plus the peer that last advertised it.
type catchupTarget struct {
	seq    uint32
	hash   [32]byte
	peerID uint64
	source catchupTargetSource
}

type catchupLinkageWait struct {
	closed uint32
	seq    uint32
	hash   [32]byte
	since  time.Time
}

type catchupTargetSource uint8

const (
	catchupSourcePeer catchupTargetSource = iota
	catchupSourceValidation
	catchupSourceQuorum
)

// ledgerHashEntry is the network's view of one ledger sequence: its hash and,
// when a status_change revealed it, its parent's hash. Trusted validations carry
// no parent link (hash only); status_change gossip populates both. haveParent
// distinguishes a real zero parent hash from "not yet learned".
type ledgerHashEntry struct {
	hash       [32]byte
	parentHash [32]byte
	haveParent bool
	source     seqHashSource
	parentFrom seqHashSource
}

type seqHashSource uint8

const (
	seqHashSourcePeer seqHashSource = iota
	seqHashSourceAcquired
	seqHashSourceValidation
	seqHashSourceQuorum
)

// peerSeqHashVote is the peers' choice for one sequence. It is made outside
// the view because preference comes from validations.
type peerSeqHashVote struct {
	seq        uint32
	hash       [32]byte
	peerID     uint64
	preferred  bool
	parentHash [32]byte
	haveParent bool
	// splitParent reports that peers disagree on the parent.
	splitParent bool
}

func newNetworkView() *networkView {
	return &networkView{
		peerStates:           make(map[peermanagement.PeerID]peerLedgerState),
		peerStatusCandidates: make(map[peermanagement.PeerID]peerStatus),
		seqHash:              make(map[uint32]ledgerHashEntry),
	}
}

// AdmitStatus records a peer's advertised tip when it matches the trusted
// target, lies within the ancestry window, or is corroborated by a second
// peer. It returns the statuses admitted by this call.
func (v *networkView) AdmitStatus(status peerStatus, localAnchor uint32) []peerStatus {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.trustsTargetLocked(status.LedgerSeq, status.LedgerHash) ||
		v.statusWithinAnchorLocked(status.LedgerSeq, localAnchor) {
		delete(v.peerStatusCandidates, status.peerID)
		v.peerStates[status.peerID] = status.peerLedgerState
		return []peerStatus{status}
	}

	v.peerStatusCandidates[status.peerID] = status
	matching := make([]peerStatus, 0, 2)
	for _, candidate := range v.peerStatusCandidates {
		if candidate.LedgerSeq == status.LedgerSeq && candidate.LedgerHash == status.LedgerHash {
			matching = append(matching, candidate)
		}
	}
	if len(matching) < 2 {
		return nil
	}
	for _, candidate := range matching {
		delete(v.peerStatusCandidates, candidate.peerID)
		v.peerStates[candidate.peerID] = candidate.peerLedgerState
	}
	return matching
}

// PromoteCandidates admits every staged status naming the trusted target.
func (v *networkView) PromoteCandidates(seq uint32, hash [32]byte) []peerStatus {
	v.mu.Lock()
	defer v.mu.Unlock()
	matching := make([]peerStatus, 0, 1)
	for peerID, candidate := range v.peerStatusCandidates {
		if candidate.LedgerSeq != seq || candidate.LedgerHash != hash {
			continue
		}
		matching = append(matching, candidate)
		delete(v.peerStatusCandidates, peerID)
		v.peerStates[peerID] = candidate.peerLedgerState
	}
	return matching
}

func (v *networkView) statusWithinAnchorLocked(seq, localAnchor uint32) bool {
	if localAnchor > v.seqHashAnchor {
		v.seqHashAnchor = localAnchor
	}
	v.pruneSeqHashLocked()
	anchor := v.seqHashAnchor
	if anchor == 0 {
		return false
	}
	if seq >= anchor {
		return seq-anchor <= maxForwardDeltaGap
	}
	return anchor-seq <= maxForwardDeltaGap
}

// ForgetStatus withdraws a peer's advertised tip.
func (v *networkView) ForgetStatus(peerID peermanagement.PeerID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.forgetStatusLocked(peerID)
}

// ForgetPeer drops everything learned from a disconnected peer.
func (v *networkView) ForgetPeer(peerID peermanagement.PeerID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.peerAvailabilityMisses, uint64(peerID))
	v.forgetStatusLocked(peerID)
}

// forgetStatusLocked hands a peer-derived target to another peer advertising
// it, or drops the target when none does.
func (v *networkView) forgetStatusLocked(peerID peermanagement.PeerID) {
	delete(v.peerStates, peerID)
	delete(v.peerStatusCandidates, peerID)
	if v.catchup.peerID != uint64(peerID) {
		return
	}
	if v.catchup.source != catchupSourcePeer {
		v.catchup.peerID = 0
		return
	}
	for id, state := range v.peerStates {
		if state.LedgerSeq == v.catchup.seq && state.LedgerHash == v.catchup.hash {
			v.catchup.peerID = uint64(id)
			return
		}
	}
	v.catchup = catchupTarget{}
}

// Peers returns the admitted peer tips ordered by peer ID.
func (v *networkView) Peers() []peerStatus {
	v.mu.RLock()
	peers := make([]peerStatus, 0, len(v.peerStates))
	for id, state := range v.peerStates {
		peers = append(peers, peerStatus{peerLedgerState: state, peerID: id})
	}
	v.mu.RUnlock()
	slices.SortFunc(peers, func(a, b peerStatus) int { return cmp.Compare(a.peerID, b.peerID) })
	return peers
}

// RankPeer ranks a peer for acquiring seq/hash from the overlay's availability
// report (has, first, last) and the peer's status, expiring stale misses.
func (v *networkView) RankPeer(peerID uint64, seq uint32, hash [32]byte, now time.Time, has bool, first, last uint32) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	state := v.peerStates[peermanagement.PeerID(peerID)]
	advertised := has || hash != ([32]byte{}) && (hash == state.LedgerHash || state.haveParent && hash == state.parentHash)
	if miss, ok := v.peerAvailabilityMisses[peerID]; ok {
		newAdvertisement := advertised &&
			(hash == miss.hash && !miss.advertised || miss.newer && seq > miss.seq)
		advanced := last > miss.last || state.LedgerSeq > miss.closed || newAdvertisement
		if !now.Before(miss.expiresAt) || advanced {
			delete(v.peerAvailabilityMisses, peerID)
		} else if hash == miss.hash || seq != 0 && (seq == miss.seq || miss.newer && seq > miss.seq) {
			return peerUnavailable
		}
	}
	if advertised {
		return peerAdvertised
	}
	if seq != 0 && first != 0 && last != 0 {
		if seq < first || seq > last {
			return peerBehind
		}
		return peerUnknown
	}
	if seq != 0 && state.LedgerSeq != 0 && state.LedgerSeq < seq {
		return peerBehind
	}
	return peerUnknown
}

func (v *networkView) RecordAvailabilityMiss(peerID uint64, seq uint32, hash [32]byte, reply message.ReplyError, now time.Time, advertised bool, last uint32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.peerAvailabilityMisses == nil {
		v.peerAvailabilityMisses = make(map[uint64]peerAvailabilityMiss)
	}
	var oldest uint64
	var oldestExpiry time.Time
	for id, miss := range v.peerAvailabilityMisses {
		if !now.Before(miss.expiresAt) {
			delete(v.peerAvailabilityMisses, id)
			continue
		}
		if oldest == 0 || miss.expiresAt.Before(oldestExpiry) {
			oldest, oldestExpiry = id, miss.expiresAt
		}
	}
	if _, exists := v.peerAvailabilityMisses[peerID]; !exists && len(v.peerAvailabilityMisses) >= peerAvailabilityLimit {
		delete(v.peerAvailabilityMisses, oldest)
	}
	var closed uint32
	if st, ok := v.peerStates[peermanagement.PeerID(peerID)]; ok {
		closed = st.LedgerSeq
		advertised = advertised || hash == st.LedgerHash || st.haveParent && hash == st.parentHash
	}
	if prior, ok := v.peerAvailabilityMisses[peerID]; ok && prior.newer && seq < prior.seq &&
		last <= prior.last && closed <= prior.closed {
		return
	}
	v.peerAvailabilityMisses[peerID] = peerAvailabilityMiss{
		hash: hash, seq: seq, last: last, closed: closed, advertised: advertised,
		newer:     reply == message.ReplyErrorNoLedger && seq >= last && seq >= closed,
		expiresAt: now.Add(peerAvailabilityTTL),
	}
}

// RecordSeqHash records evidence that seq has hash and, when haveParent, that
// its parent is parentHash. Stronger sources override weaker ones.
func (v *networkView) RecordSeqHash(seq uint32, hash, parentHash [32]byte, haveParent bool, source seqHashSource, localAnchor uint32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.recordSeqHashLocked(seq, hash, parentHash, haveParent, source, localAnchor)
}

func (v *networkView) recordSeqHashLocked(seq uint32, hash, parentHash [32]byte, haveParent bool, source seqHashSource, localAnchor uint32) {
	if seq == 0 || hash == ([32]byte{}) {
		return
	}
	if source != seqHashSourcePeer {
		v.dropPeerSeqsLocked(seq, hash)
	}
	if localAnchor > v.seqHashAnchor {
		v.seqHashAnchor = localAnchor
	}
	if source >= seqHashSourceValidation && seq > v.seqHashAnchor {
		v.seqHashAnchor = seq
	}
	v.pruneSeqHashLocked()
	if source < seqHashSourceValidation && !seqHashWithinAnchor(seq, v.seqHashAnchor) {
		return
	}

	e := v.seqHash[seq]
	if e.hash != ([32]byte{}) && e.hash != hash {
		if source < e.source ||
			(source == e.source && source != seqHashSourcePeer && source != seqHashSourceQuorum) {
			return
		}
		e = ledgerHashEntry{}
	}
	e.hash = hash
	if source > e.source {
		e.source = source
	}
	if haveParent && (!e.haveParent || source > e.parentFrom ||
		(source == seqHashSourcePeer && e.parentFrom == seqHashSourcePeer)) {
		e.parentHash = parentHash
		e.haveParent = true
		e.parentFrom = source
	}
	v.seqHash[seq] = e

	// The parent linkage also names seq-1's own hash; seed it (parentless) so a
	// same-branch check against our closed seq succeeds without a direct
	// validation for it.
	if haveParent && seq > 1 {
		pe := v.seqHash[seq-1]
		if pe.hash == ([32]byte{}) || pe.hash == parentHash || source > pe.source ||
			(source == seqHashSourcePeer && pe.source == seqHashSourcePeer) {
			if pe.hash != ([32]byte{}) && pe.hash != parentHash {
				pe = ledgerHashEntry{}
			}
			pe.hash = parentHash
			if source > pe.source {
				pe.source = source
			}
			v.seqHash[seq-1] = pe
		}
	}

	v.pruneSeqHashLocked()
}

// RecordHeaderSeq records the sequence of a verified header when peers announced another one.
func (v *networkView) RecordHeaderSeq(seq uint32, hash [32]byte, localAnchor uint32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.dropPeerSeqsLocked(seq, hash) {
		v.recordSeqHashLocked(seq, hash, [32]byte{}, false, seqHashSourceAcquired, localAnchor)
	}
}

func (v *networkView) dropPeerSeqsLocked(seq uint32, hash [32]byte) bool {
	dropped := false
	for announced, entry := range v.seqHash {
		if announced != seq && entry.hash == hash && entry.source == seqHashSourcePeer {
			delete(v.seqHash, announced)
			dropped = true
		}
	}
	if v.catchup.source == catchupSourcePeer && v.catchup.hash == hash && v.catchup.seq != seq {
		v.catchup.seq = seq
		dropped = true
	}
	return dropped
}

// Reconcile records the peers' choice for a sequence. Without an agreed parent
// it withdraws parent links learned only from peers, and a preferred choice
// moves a peer-derived target at that sequence onto it.
func (v *networkView) Reconcile(vote peerSeqHashVote, localAnchor uint32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	seq := vote.seq
	if v.knownElsewhereLocked(seq, vote.hash) {
		return
	}
	v.recordSeqHashLocked(seq, vote.hash, vote.parentHash, vote.haveParent, seqHashSourcePeer, localAnchor)
	if !vote.haveParent {
		entry := v.seqHash[seq]
		if entry.hash == vote.hash && entry.parentFrom == seqHashSourcePeer {
			entry.parentHash = [32]byte{}
			entry.haveParent = false
			entry.parentFrom = seqHashSourcePeer
			v.seqHash[seq] = entry
		}
		if vote.splitParent && seq > 1 {
			parent := v.seqHash[seq-1]
			if parent.source == seqHashSourcePeer {
				delete(v.seqHash, seq-1)
			}
		}
	}
	if vote.preferred && v.catchup.source == catchupSourcePeer && v.catchup.seq == seq {
		v.catchup.hash = vote.hash
		v.catchup.peerID = vote.peerID
	}
}

// CommitHeaderChain publishes an acquired header chain while want is still the
// trusted target. The whole chain is checked against stronger evidence first,
// so a conflict publishes nothing.
func (v *networkView) CommitHeaderChain(want catchupTarget, headers []header.LedgerHeader, localAnchor uint32) (trusted, committed bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.stillTrustsLocked(want) {
		return false, false
	}
	if len(headers) == 0 {
		return true, true
	}
	anchor := max(v.seqHashAnchor, localAnchor)
	for _, h := range headers {
		if !seqHashWithinAnchor(h.LedgerIndex, anchor) {
			return true, false
		}
		e := v.seqHash[h.LedgerIndex]
		if e.hash != ([32]byte{}) && e.hash != h.Hash && e.source >= seqHashSourceValidation {
			return true, false
		}
		if e.haveParent && e.parentHash != h.ParentHash && e.parentFrom >= seqHashSourceValidation {
			return true, false
		}
	}
	baseSeq := headers[0].LedgerIndex - 1
	baseHash := headers[0].ParentHash
	base := v.seqHash[baseSeq]
	if base.hash != ([32]byte{}) && base.hash != baseHash && base.source >= seqHashSourceValidation {
		return true, false
	}
	if base.hash != baseHash {
		base = ledgerHashEntry{hash: baseHash}
	}
	base.source = max(base.source, seqHashSourceAcquired)
	v.seqHash[baseSeq] = base
	for _, h := range headers {
		e := v.seqHash[h.LedgerIndex]
		if e.hash != h.Hash {
			e = ledgerHashEntry{hash: h.Hash}
		}
		e.source = max(e.source, seqHashSourceAcquired)
		e.parentHash = h.ParentHash
		e.haveParent = true
		e.parentFrom = max(e.parentFrom, seqHashSourceAcquired)
		v.seqHash[h.LedgerIndex] = e
	}
	v.seqHashAnchor = anchor
	v.pruneSeqHashLocked()
	return true, true
}

func seqHashWithinAnchor(seq, anchor uint32) bool {
	if anchor == 0 {
		return false
	}
	floor := uint32(0)
	if anchor > seqHashRetain {
		floor = anchor - seqHashRetain
	}
	ceiling := anchor + maxForwardDeltaGap
	if ceiling < anchor {
		ceiling = ^uint32(0)
	}
	return seq >= floor && seq <= ceiling
}

func (v *networkView) pruneSeqHashLocked() {
	for s := range v.seqHash {
		if !seqHashWithinAnchor(s, v.seqHashAnchor) {
			delete(v.seqHash, s)
		}
	}
}

func (v *networkView) SeqHash(seq uint32) (ledgerHashEntry, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	e, ok := v.seqHash[seq]
	return e, ok
}

func (v *networkView) SeqFor(hash [32]byte) (uint32, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.seqForLocked(hash)
}

func (v *networkView) seqForLocked(hash [32]byte) (uint32, bool) {
	var found uint32
	if v.catchup.source != catchupSourcePeer && v.catchup.hash == hash {
		found = v.catchup.seq
	}
	for seq, entry := range v.seqHash {
		if entry.hash != hash || entry.source == seqHashSourcePeer || seq == found {
			continue
		}
		if found != 0 {
			return 0, false
		}
		found = seq
	}
	return found, found != 0
}

func (v *networkView) knownElsewhereLocked(seq uint32, hash [32]byte) bool {
	known, ok := v.seqForLocked(hash)
	return ok && known != seq
}

// Reaches proves that anchor is on the recorded parent chain of target.
// Missing linkage is treated as unknown rather than ancestry.
func (v *networkView) Reaches(anchorSeq uint32, anchorHash, targetHash [32]byte) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for targetSeq, entry := range v.seqHash {
		if entry.hash == targetHash && v.reachesFromLocked(anchorSeq, anchorHash, targetSeq, targetHash) {
			return true
		}
	}
	return false
}

func (v *networkView) reachesFromLocked(anchorSeq uint32, anchorHash [32]byte, targetSeq uint32, targetHash [32]byte) bool {
	if anchorSeq > targetSeq {
		return false
	}
	current := targetHash
	for seq := targetSeq; seq > anchorSeq; seq-- {
		entry, found := v.seqHash[seq]
		if !found || entry.hash != current || !entry.haveParent {
			return false
		}
		current = entry.parentHash
	}
	return current == anchorHash
}

// AcquiredChainReaches reports whether acquired headers link pivot to the
// trusted target seq/hash.
func (v *networkView) AcquiredChainReaches(pivotSeq uint32, pivotHash [32]byte, targetSeq uint32, targetHash [32]byte) bool {
	if pivotSeq == 0 || pivotHash == ([32]byte{}) || targetSeq <= pivotSeq || targetHash == ([32]byte{}) {
		return false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.trustsTargetLocked(targetSeq, targetHash) {
		return false
	}
	targetEntry, ok := v.seqHash[targetSeq]
	if !ok || targetEntry.hash != targetHash || targetEntry.source < seqHashSourceAcquired {
		return false
	}
	current := targetHash
	for seq := targetSeq; seq > pivotSeq; seq-- {
		entry, found := v.seqHash[seq]
		if !found || entry.hash != current || !entry.haveParent ||
			entry.source < seqHashSourceAcquired || entry.parentFrom < seqHashSourceAcquired {
			return false
		}
		current = entry.parentHash
	}
	return current == pivotHash
}

func (v *networkView) Target() catchupTarget {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.catchup
}

// TrustsTarget reports whether seq/hash is the validation-derived target.
func (v *networkView) TrustsTarget(seq uint32, hash [32]byte) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.trustsTargetLocked(seq, hash)
}

func (v *networkView) trustsTargetLocked(seq uint32, hash [32]byte) bool {
	return v.catchup.source != catchupSourcePeer && v.catchup.seq == seq && v.catchup.hash == hash
}

// StillTrusts reports whether a header walk admitted for want may still
// publish: the quorum target is unchanged or has moved forward.
func (v *networkView) StillTrusts(want catchupTarget) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.stillTrustsLocked(want)
}

func (v *networkView) stillTrustsLocked(want catchupTarget) bool {
	if !trustedHeaderDiscoverySource(want.source) {
		return false
	}
	target := v.catchup
	if !trustedHeaderDiscoverySource(target.source) || target.hash == ([32]byte{}) {
		return false
	}
	if target.seq < want.seq {
		return false
	}
	if target.seq == want.seq {
		return target.hash == want.hash
	}
	return true
}

// RecordTarget moves the catch-up target. A peer source raises a peer-derived
// target or refreshes the peer of the same ledger. A validation source
// replaces a peer-derived target at any sequence; once validation-driven, only
// a higher sequence or same-sequence quorum moves the frontier. superseded
// reports that one trusted target replaced another.
func (v *networkView) RecordTarget(seq uint32, hash [32]byte, peerID uint64, source catchupTargetSource) (target catchupTarget, superseded bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if source == catchupSourcePeer {
		if v.catchup.source != catchupSourcePeer {
			if v.catchup.hash == hash {
				v.catchup.peerID = peerID
			}
		} else if seq >= v.catchup.seq && !v.knownElsewhereLocked(seq, hash) {
			v.catchup = catchupTarget{seq: seq, hash: hash, peerID: peerID}
		}
		return v.catchup, false
	}

	previous := v.catchup
	if v.catchup.source == catchupSourcePeer ||
		(source == catchupSourceQuorum && seq == v.catchup.seq) ||
		seq > v.catchup.seq {
		if peerID == 0 && previous.seq == seq && previous.hash == hash {
			peerID = previous.peerID
		}
		v.catchup = catchupTarget{seq: seq, hash: hash, peerID: peerID, source: source}
	} else if seq == v.catchup.seq && hash == v.catchup.hash {
		if peerID != 0 {
			v.catchup.peerID = peerID
		}
	}
	if previous.seq != v.catchup.seq || previous.hash != v.catchup.hash {
		// Keep a status advertisement attached to the same target when quorum
		// evidence arrives. That evidence is what makes a header walk
		// actionable; a different trusted target must establish a fresh grace
		// window instead of inheriting an old peer hint.
		v.peerStatusEvidence = false
	}
	superseded = previous.hash != ([32]byte{}) && previous.hash != v.catchup.hash &&
		previous.source != catchupSourcePeer && v.catchup.source != catchupSourcePeer
	return v.catchup, superseded
}

func (v *networkView) ClearTarget() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.catchup = catchupTarget{}
	v.linkageWait = catchupLinkageWait{}
	v.peerStatusEvidence = false
}

// observeLinkage copies the evidence for one decision under a single view lock.
func (v *networkView) observeLinkage(s *catchupState, now time.Time) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	t := s.target
	s.next = v.seqHash[s.base+1]
	s.recordedHash = v.seqHash[s.base].hash
	s.tipHasParent = v.seqHash[t.seq].haveParent
	wait := v.linkageWait
	if wait.closed == s.base && !wait.since.IsZero() {
		s.linkageAge = now.Sub(wait.since)
		s.peerEvidence = v.peerStatusEvidence && v.catchup.source == catchupSourcePeer &&
			v.catchup.seq == t.seq && v.catchup.hash == t.hash && wait.seq == t.seq && wait.hash == t.hash
	}
}

// A moving tip shares the original deadline until the local close advances.
func (v *networkView) NoteLinkageWait(closed, seq uint32, hash [32]byte, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.linkageWait.closed != closed || v.linkageWait.since.IsZero() {
		v.linkageWait = catchupLinkageWait{closed: closed, since: now}
	}
	v.linkageWait.seq = seq
	v.linkageWait.hash = hash
}

// NotePeerStatusEvidence marks seq/hash as advertised by peer status above
// closed, starting a fresh linkage wait unless one for it is running.
func (v *networkView) NotePeerStatusEvidence(closed, seq uint32, hash [32]byte, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.peerStatusEvidence || v.linkageWait.closed != closed ||
		v.linkageWait.seq != seq || v.linkageWait.hash != hash || v.linkageWait.since.IsZero() {
		v.linkageWait = catchupLinkageWait{closed: closed, seq: seq, hash: hash, since: now}
	}
	v.peerStatusEvidence = true
}

// ClearPeerStatusEvidence drops the status evidence for seq/hash above closed.
func (v *networkView) ClearPeerStatusEvidence(closed, seq uint32, hash [32]byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.peerStatusEvidence && v.linkageWait.closed == closed &&
		v.linkageWait.seq == seq && v.linkageWait.hash == hash {
		v.peerStatusEvidence = false
	}
}
