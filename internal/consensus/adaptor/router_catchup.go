package adaptor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/shamap"
)

func (r *Router) handleStatusChange(msg *peermanagement.InboundMessage) {
	decoded, err := message.Decode(message.TypeStatusChange, msg.Payload)
	if err != nil {
		r.logger.Warn("failed to decode status_change", "error", err, "peer", msg.PeerID)
		return
	}
	sc, ok := decoded.(*message.StatusChange)
	if !ok {
		return
	}

	r.catchupReplay.handleStatusChange(sc, msg.PeerID)
}

func (c *catchupReplayCoordinator) handleStatusChange(sc *message.StatusChange, peerID peermanagement.PeerID) {
	if c.stoppedForShutdown() {
		return
	}
	svc := c.ledgers
	fastLoadProvisional := svc != nil && svc.IsFastLoadProvisional()
	c.logger.Info("peer status change",
		"peer", peerID,
		"status", sc.NewStatus,
		"event", sc.NewEvent,
		"ledger_seq", sc.LedgerSeq,
		"needs_sync", c.adaptor.NeedsInitialSync(),
		"fast_load_provisional", fastLoadProvisional,
	)

	if sc.NewEvent == message.NodeEventLostSync {
		c.view.ForgetStatus(peerID)
		c.historyBackfill.PeerGone(uint64(peerID))
		c.adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID{})
		return
	}

	if sc.LedgerSeq > 0 {
		var peerHash [32]byte
		if len(sc.LedgerHash) == 32 {
			copy(peerHash[:], sc.LedgerHash)
		}
		if peerHash == ([32]byte{}) {
			c.view.ForgetStatus(peerID)
			c.adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID{})
			return
		}
		var parentHash [32]byte
		haveParent := len(sc.LedgerHashPrevious) == 32
		if haveParent {
			copy(parentHash[:], sc.LedgerHashPrevious)
		}

		admitted := c.view.AdmitStatus(peerStatus{
			peerLedgerState: peerLedgerState{
				LedgerSeq:  sc.LedgerSeq,
				LedgerHash: peerHash,
				parentHash: parentHash,
				haveParent: haveParent,
			},
			peerID: peerID,
		}, c.localSeqHashAnchor())
		if len(admitted) == 0 {
			return
		}
		for _, status := range admitted {
			c.adaptor.UpdatePeerLCL(uint64(status.peerID), consensus.LedgerID(status.LedgerHash))
		}
		for _, status := range admitted {
			c.reconcilePeerSeqHash(status.LedgerSeq)
		}

		// During network startup or fast-load confirmation, acquire the
		// peer-preferred ledger. Don't adopt with synthetic headers — wait for
		// real state data.
		if c.needsStartupLedgerConfirmation() && sc.LedgerSeq > 1 {
			if c.peerLedgerIsPreferred(peerHash) ||
				c.view.TrustsTarget(sc.LedgerSeq, peerHash) {
				c.ensureCatchupAcquisition(sc.LedgerSeq, peerHash, uint64(peerID))
			}
			return
		}

		// A node materially behind the peer-preferred network tip must stop
		// advertising Full before it starts catch-up. Remaining Full would let a
		// validator keep proposing and issuing full validations on its stale LCL.
		if c.adaptor.GetOperatingMode() == consensus.OpModeFull && sc.LedgerSeq > 1 {
			svc := c.ledgers
			if svc != nil {
				ourSeq := svc.GetClosedLedgerIndex()
				if aheadByMoreThan(sc.LedgerSeq, ourSeq, 2) {
					if !c.peerLedgerIsPreferred(peerHash) {
						return
					}
					leftFull := false
					if lcl, err := c.adaptor.GetLastClosedLedger(); err == nil && lcl != nil &&
						c.adaptor.networkLedgerDiffers(lcl, consensus.OpModeFull) {
						c.adaptor.SetOperatingMode(consensus.OpModeConnected)
						leftFull = true
					}
					c.logger.Warn("behind network; catching up",
						"our_seq", ourSeq,
						"peer_seq", sc.LedgerSeq,
						"gap", sc.LedgerSeq-ourSeq,
						"left_full", leftFull,
					)
					c.notePeerStatusEvidence(sc.LedgerSeq, peerHash)
					c.ensureCatchupAcquisition(sc.LedgerSeq, peerHash, uint64(peerID))
					return
				}
			}
		}

		// While not in Full mode, keep catching up until we're within 1 ledger
		// of the network.
		if c.adaptor.GetOperatingMode() != consensus.OpModeFull && sc.LedgerSeq > 1 {
			svc := c.ledgers
			if svc != nil {
				ourSeq := svc.GetClosedLedgerIndex()
				if aheadByMoreThan(sc.LedgerSeq, ourSeq, 1) {
					if c.peerLedgerIsPreferred(peerHash) {
						c.notePeerStatusEvidence(sc.LedgerSeq, peerHash)
						c.ensureCatchupAcquisition(sc.LedgerSeq, peerHash, uint64(peerID))
					}
					return
				}
			}
		}

		c.checkBehind(sc.LedgerSeq, peerHash, uint64(peerID))
	}
}

func (c *catchupReplayCoordinator) peerLedgerIsPreferred(hash [32]byte) bool {
	closed, err := c.adaptor.GetLastClosedLedger()
	if err != nil || closed == nil {
		return false
	}
	preferred := c.adaptor.preferredLCL(closed, c.adaptor.GetOperatingMode())
	return preferred != closed.ID() && preferred == consensus.LedgerID(hash)
}

func (c *catchupReplayCoordinator) needsStartupLedgerConfirmation() bool {
	svc := c.ledgers
	return svc != nil && (svc.NeedsInitialSync() || svc.IsFastLoadProvisional())
}

// maxConcurrentCatchup bounds the hash-keyed current-ledger acquisition set.
// Separate target hashes share the NodeStore and remain independently useful
// when the preferred ledger moves during a long state walk.
const maxConcurrentCatchup = 3

// Gossip-driven acquisition leaves one slot available for the exact ledger
// requested by consensus wrong-ledger recovery.
const maxConcurrentSpeculativeCatchup = maxConcurrentCatchup - 1

// A provisional fast-loaded ledger has a cold in-memory full-below cache. A
// second full-state acquisition would duplicate the same durable SHAMap scan
// and compete for storage bandwidth. Keep one pinned full-state jump in flight;
// newer trusted targets remain queued and are armed when it completes.
const maxConcurrentProvisionalFullStateCatchup = 1

// maxForwardDeltaGap bounds the initial recovery strategy and peer ancestry
// hints. A healthy frozen-pivot replay is governed by measured progress instead
// of its absolute distance from the moving tip.
const maxForwardDeltaGap = 128

const catchupLinkageGracePeriod = 2 * time.Second

// seqHashRetain bounds the ancestry retained behind the local or trusted
// frontier. Peer gossip is admitted only through maxForwardDeltaGap ahead.
const seqHashRetain = 2048

func (c *catchupReplayCoordinator) recordSeqHash(seq uint32, hash, parentHash [32]byte, haveParent bool) {
	c.recordSeqHashFrom(seq, hash, parentHash, haveParent, seqHashSourceQuorum)
}

func (c *catchupReplayCoordinator) recordValidationSeqHash(seq uint32, hash [32]byte) {
	c.recordSeqHashFrom(seq, hash, [32]byte{}, false, seqHashSourceValidation)
}

func (c *catchupReplayCoordinator) recordAcquiredSeqHash(seq uint32, hash, parentHash [32]byte) {
	c.recordSeqHashFrom(seq, hash, parentHash, true, seqHashSourceAcquired)
}

func (c *catchupReplayCoordinator) reconcilePeerSeqHash(seq uint32) {
	var peers []peerStatus
	hashSupport := make(map[[32]byte]int)
	for _, peer := range c.view.Peers() {
		if peer.LedgerSeq == seq {
			peers = append(peers, peer)
			hashSupport[peer.LedgerHash]++
		}
	}
	if len(peers) == 0 {
		return
	}

	entry, known := c.view.SeqHash(seq)
	chosenHash := entry.hash
	chosenPreferred := false
	if !known || entry.source < seqHashSourceValidation {
		chosenHash = [32]byte{}
		for _, peer := range peers {
			if c.peerLedgerIsPreferred(peer.LedgerHash) {
				chosenHash = peer.LedgerHash
				chosenPreferred = true
				break
			}
		}
		if chosenHash == ([32]byte{}) {
			best := 0
			for hash, count := range hashSupport {
				if count > best || (count == best && bytes.Compare(hash[:], chosenHash[:]) > 0) {
					chosenHash, best = hash, count
				}
			}
		}
	}
	if chosenHash == ([32]byte{}) {
		return
	}

	parents := make(map[[32]byte]int)
	var peerID uint64
	for _, peer := range peers {
		if peer.LedgerHash != chosenHash {
			continue
		}
		if peerID == 0 || uint64(peer.peerID) < peerID {
			peerID = uint64(peer.peerID)
		}
		if peer.haveParent {
			parents[peer.parentHash]++
		}
	}
	if peerID == 0 {
		return
	}
	parentHash, haveParent := c.preferredPeerParent(seq, parents)
	c.view.Reconcile(peerSeqHashVote{
		seq:         seq,
		hash:        chosenHash,
		peerID:      peerID,
		preferred:   chosenPreferred,
		parentHash:  parentHash,
		haveParent:  haveParent,
		splitParent: len(parents) > 1,
	}, c.localSeqHashAnchor())
}

func (c *catchupReplayCoordinator) preferredPeerParent(seq uint32, support map[[32]byte]int) ([32]byte, bool) {
	if seq > 1 && c.adaptor != nil {
		if svc := c.ledgers; svc != nil {
			if parent, err := svc.GetLedgerBySequence(seq - 1); err == nil && parent != nil {
				if support[parent.Hash()] > 0 {
					return parent.Hash(), true
				}
			}
		}
	}
	if len(support) == 1 {
		for parent := range support {
			return parent, true
		}
	}

	var chosen [32]byte
	best, second := 0, 0
	for parent, count := range support {
		if count > best || (count == best && bytes.Compare(parent[:], chosen[:]) > 0) {
			second = best
			best = count
			chosen = parent
		} else if count > second {
			second = count
		}
	}
	return chosen, best >= 2 && best > second
}

func (c *catchupReplayCoordinator) recordSeqHashFrom(
	seq uint32,
	hash, parentHash [32]byte,
	haveParent bool,
	source seqHashSource,
) {
	c.view.RecordSeqHash(seq, hash, parentHash, haveParent, source, c.localSeqHashAnchor())
}

func (c *acquisitionRuntime) localSeqHashAnchor() uint32 {
	svc := c.ledgers
	if svc == nil {
		return 0
	}
	anchor := svc.GetClosedLedgerIndex()
	if validated := svc.GetValidatedLedgerIndex(); validated > anchor {
		anchor = validated
	}
	return anchor
}

func (c *catchupReplayCoordinator) recordCatchupTarget(seq uint32, hash [32]byte, peerID uint64) {
	c.view.RecordTarget(seq, hash, peerID, catchupSourcePeer)
}

func (c *catchupReplayCoordinator) recordValidationCatchupTarget(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	source catchupTargetSource,
) {
	target, superseded := c.view.RecordTarget(seq, hash, peerID, source)
	if superseded {
		c.targetSuperseded.Add(1)
	}
	if target.source != catchupSourcePeer {
		c.promotePeerStatusCandidates(target.seq, target.hash)
	}
}

func (c *catchupReplayCoordinator) promotePeerStatusCandidates(seq uint32, hash [32]byte) {
	matching := c.view.PromoteCandidates(seq, hash)
	for _, candidate := range matching {
		c.adaptor.UpdatePeerLCL(uint64(candidate.peerID), consensus.LedgerID(hash))
	}
	if len(matching) > 0 {
		c.reconcilePeerSeqHash(seq)
		c.recordCatchupTarget(seq, hash, uint64(matching[0].peerID))
	}
}

func (c *catchupReplayCoordinator) armCatchupTowardTarget() {
	c.armCatchupTowardTargetWithPeer(0)
}

func (c *catchupReplayCoordinator) armConsensusCatchup() {
	if c.replayFaultBlocked() {
		return
	}
	c.recovery.retireLocallySatisfiedFrozenPivot("local_frontier")
	if c.recovery.retryPendingFrozenPivot() {
		return
	}
	if c.armPendingConsensusLedger() {
		return
	}
	c.armCatchupTowardTarget()
}

func (c *catchupReplayCoordinator) armPendingConsensusLedger() bool {
	for {
		c.acquisitionMu.Lock()
		recovery := c.recovery.consensus
		if recovery.stepHash != ([32]byte{}) && c.registry.isAcquiringLocked(recovery.stepHash) {
			c.acquisitionMu.Unlock()
			return true
		}
		if recovery.targetHash != ([32]byte{}) && c.registry.isAcquiringLocked(recovery.targetHash) {
			c.recovery.consensus.stepHash = recovery.targetHash
			c.acquisitionMu.Unlock()
			return true
		}
		if recovery.stepHash != recovery.targetHash {
			c.recovery.consensus.stepHash = [32]byte{}
			recovery.stepHash = [32]byte{}
		}
		c.acquisitionMu.Unlock()

		hash := recovery.targetHash
		if hash == ([32]byte{}) {
			return false
		}
		svc := c.ledgers
		if svc != nil {
			if held, ok := svc.GetCachedLedgerByHash(hash); ok {
				if svc.NeedsInitialSync() || svc.IsFastLoadProvisional() {
					accepted, rearm := c.tryInitialLedgerSwitch(held.Sequence(), held.Hash())
					if accepted || !rearm {
						return true
					}
					return false
				}
				accepted, rearm := c.tryConsensusLedgerSwitch(held.Sequence(), held.Hash())
				if accepted || !rearm {
					return true
				}
				return false
			}
		}
		seq, known := c.view.SeqFor(hash)
		var nextSeq uint32
		var nextHash [32]byte
		var parent *ledger.Ledger
		var replay bool
		var discardAnchor bool
		if known {
			nextSeq, nextHash, parent, replay, discardAnchor = c.recovery.recoveryForwardStep(svc, seq, hash, recovery)
		}
		if discardAnchor {
			c.acquisitionMu.Lock()
			if c.recovery.consensus.targetHash == hash &&
				c.recovery.consensus.anchorHash == recovery.anchorHash &&
				c.recovery.consensus.anchorSeq == recovery.anchorSeq {
				c.recovery.consensus.anchorHash = [32]byte{}
				c.recovery.consensus.anchorSeq = 0
				recovery.anchorHash = [32]byte{}
				recovery.anchorSeq = 0
			}
			c.acquisitionMu.Unlock()
		}
		if replay && parent != nil {
			if _, replayPeerFound := c.admission.resolveReplayPeer(parent.Sequence()+1, nextHash, 0); !replayPeerFound &&
				c.replay.tryArm(svc, parent, seq, hash, 0) {
				return true
			}
		}
		if svc != nil {
			target := c.credibleCatchupFrontier()
			if target.seq == seq && target.hash == hash &&
				c.maybeStartHeaderParentDiscovery(target, target.peerID) {
				return true
			}
		}

		c.acquisitionMu.Lock()
		if c.recovery.consensus.targetHash != hash {
			c.acquisitionMu.Unlock()
			continue
		}
		if c.recovery.consensus.stepHash != ([32]byte{}) && c.registry.isAcquiringLocked(c.recovery.consensus.stepHash) {
			c.acquisitionMu.Unlock()
			return true
		}
		if c.registry.isAcquiringLocked(hash) {
			c.recovery.consensus.stepHash = hash
			c.acquisitionMu.Unlock()
			return true
		}
		acquisitionSeq := seq
		acquisitionHash := hash
		if replay {
			acquisitionSeq = nextSeq
			acquisitionHash = nextHash
		}
		if c.registry.isAcquiringLocked(acquisitionHash) {
			c.recovery.consensus.stepHash = acquisitionHash
			c.acquisitionMu.Unlock()
			return true
		}
		if !c.admission.canAdmitCatchupLocked(acquisitionHash, maxConcurrentCatchup) {
			c.acquisitionMu.Unlock()
			return true
		}
		if replay {
			peer, found := c.admission.resolveReplayPeer(nextSeq, nextHash, 0)
			if found && c.admission.startReplayDeltaAcquisition(nextSeq, nextHash, peer, parent) == nil {
				c.recovery.consensus.stepHash = nextHash
				c.acquisitionMu.Unlock()
				return true
			}
		}

		peerID, _ := c.admission.resolveAcquisitionPeer(acquisitionSeq, acquisitionHash, 0)
		if replay && parent != nil {
			c.admission.startTransactionOnlyLocked(acquisitionSeq, acquisitionHash, peerID)
		} else {
			c.admission.admitFullStateLocked(acquisitionSeq, acquisitionHash, peerID, fullStateAdmissionCatchup)
		}
		started := c.registry.Find(acquisitionHash) != nil
		if started {
			c.recovery.consensus.stepHash = acquisitionHash
		}
		c.unlockAcquisition()
		return started
	}
}

// catchupReplayBase keeps recovery on the verified branch even when an observer
// has closed newer, noncanonical ledgers. A speculative close is not replay
// progress. Prefer it only when the recorded network chain agrees with it.
func (c *acquisitionRuntime) catchupReplayBase(svc catchupLedgers) *ledger.Ledger {
	closed := svc.GetClosedLedger()
	validated := svc.GetValidatedLedger()
	if validated == nil || closed == nil {
		if validated != nil {
			return validated
		}
		return closed
	}
	if validated.Sequence() >= closed.Sequence() {
		return validated
	}
	if entry, ok := c.view.SeqHash(closed.Sequence()); ok && entry.hash == closed.Hash() {
		return closed
	}
	return validated
}

func (c *catchupReplayCoordinator) armCatchupTowardTargetWithPeer(peerHint uint64) {
	svc := c.ledgers
	if svc == nil {
		return
	}
	target := c.credibleCatchupFrontier()
	if peerHint == 0 && target.source == catchupSourceQuorum {
		peerHint = target.peerID
	}
	tSeq, tHash := target.seq, target.hash
	if tSeq == 0 {
		return
	}
	base := c.catchupReplayBase(svc)
	if base == nil {
		return
	}
	if c.maybeStartHeaderParentDiscovery(target, peerHint) {
		return
	}
	if c.recovery.continueFrozenPivotRecovery(tSeq, tHash, peerHint) {
		return
	}
	c.replay.reconcileTarget(tSeq, tHash)
	actualClosed := svc.GetClosedLedgerIndex()
	closed := base.Sequence()
	closedLedger := base
	if target.source == catchupSourcePeer || svc.IsFastLoadProvisional() {
		// Peer status is a liveness hint. Keep its established forward-delta
		// policy rooted at the observed closed ledger; only trusted targets use
		// the validated anchor below when speculative closes have run ahead.
		closedLedger = svc.GetClosedLedger()
		if closedLedger == nil {
			return
		}
		closed = actualClosed
	}
	if tSeq <= closed {
		if target.source != catchupSourceQuorum {
			return
		}
		if _, held := svc.GetCachedLedgerByHash(tHash); held {
			return
		}
		if c.registry.protectedCatchupInFlight() >= maxConcurrentSpeculativeCatchup {
			return
		}
		peer, found := c.admission.resolveAcquisitionPeer(tSeq, tHash, peerHint)
		if !found || c.isBuildingLedger(tSeq) {
			return
		}
		c.startLedgerAcquisition(tSeq, tHash, peer)
		return
	}
	if target.source == catchupSourcePeer &&
		!svc.NeedsInitialSync() && !svc.IsFastLoadProvisional() &&
		!aheadByMoreThan(tSeq, actualClosed, 1) {
		return
	}
	if closedLedger != nil && tSeq-closed <= maxForwardDeltaGap &&
		c.view.Reaches(closedLedger.Sequence(), closedLedger.Hash(), tHash) {
		if _, replayPeerFound := c.admission.resolveReplayPeer(closedLedger.Sequence()+1, [32]byte{}, peerHint); !replayPeerFound &&
			c.replay.tryArm(svc, closedLedger, tSeq, tHash, peerHint) {
			return
		}
	}
	if c.registry.protectedCatchupInFlight() >= maxConcurrentSpeculativeCatchup {
		return
	}

	if target.source == catchupSourcePeer || svc.IsFastLoadProvisional() {
		if seq, hash, ok := c.forwardDeltaStep(svc, actualClosed, tSeq); ok &&
			!c.recovery.locallySatisfiesLedger(seq, hash) {
			c.view.ClearPeerStatusEvidence(actualClosed, tSeq, tHash)
			peer, found := c.admission.resolveAcquisitionPeer(seq, hash, peerHint)
			if !found {
				return
			}
			if c.isBuildingLedger(seq) {
				return
			}
			c.startLedgerAcquisition(seq, hash, peer)
			return
		}
	}
	if target.source == catchupSourcePeer && !svc.NeedsInitialSync() &&
		!svc.IsFastLoadProvisional() && c.view.PeerStatusEvidencePending(actualClosed, tSeq, tHash) {
		if c.forwardLinkagePending(svc, actualClosed, tSeq) {
			if c.view.WithinLinkageGrace(actualClosed, tSeq, tHash, time.Now()) {
				return
			}
		}
		c.view.ClearPeerStatusEvidence(actualClosed, tSeq, tHash)
	}

	c.acquisitionMu.Lock()
	recovery := c.recovery.consensus
	if recovery.targetHash != tHash {
		// A moving network tip is not a new recovery session. Keep the
		// committed anchor; recoveryForwardStep independently authenticates
		// its linkage to the new target before using the extended window.
		recovery.targetHash = tHash
		recovery.stepHash = [32]byte{}
	}
	c.acquisitionMu.Unlock()
	if seq, hash, parent, replay, _ := c.recovery.recoveryForwardStep(svc, tSeq, tHash, recovery); replay && parent != nil {
		peer, found := c.admission.resolveAcquisitionPeer(seq, hash, peerHint)
		if !found {
			return
		}
		if c.isBuildingLedger(seq) {
			return
		}
		c.startLedgerAcquisitionFromParent(seq, hash, peer, parent)
		return
	}
	if svc.IsFastLoadProvisional() && c.forwardLinkagePending(svc, actualClosed, tSeq) {
		if c.view.WithinLinkageGrace(actualClosed, tSeq, tHash, time.Now()) {
			return
		}
	}
	peer, found := c.admission.resolveAcquisitionPeer(tSeq, tHash, peerHint)
	if !found {
		return
	}
	if c.isBuildingLedger(tSeq) {
		return
	}
	c.recovery.beginFrozenPivotRecovery(tSeq, tHash, peer)
}

// forwardDeltaStep returns the next ledger only when the peer's advertised
// branch is linked directly to the local closed ledger. A missing or
// conflicting parent link remains unknown ancestry and is handled by the
// bounded header walk after trusted evidence arrives.
func (c *catchupReplayCoordinator) forwardDeltaStep(svc catchupLedgers, closed, tipSeq uint32) (seq uint32, hash [32]byte, ok bool) {
	if svc == nil || tipSeq < closed || tipSeq-closed > maxForwardDeltaGap {
		return 0, [32]byte{}, false
	}
	next := closed + 1
	entry, known := c.view.SeqHash(next)
	if !known || entry.hash == ([32]byte{}) {
		return 0, [32]byte{}, false
	}
	closedLedger := svc.GetClosedLedger()
	if closedLedger == nil {
		return 0, [32]byte{}, false
	}
	closedHash := closedLedger.Hash()

	sameBranch := false
	if entry.haveParent {
		sameBranch = entry.parentHash == closedHash
	} else if svc.IsFastLoadProvisional() {
		sameBranch = true
	} else if cEntry, okC := c.view.SeqHash(closed); okC && cEntry.hash != ([32]byte{}) {
		sameBranch = cEntry.hash == closedHash
	}
	if !sameBranch {
		return 0, [32]byte{}, false
	}
	return next, entry.hash, true
}

func (c *catchupReplayCoordinator) notePeerStatusEvidence(seq uint32, hash [32]byte) {
	if seq == 0 || hash == ([32]byte{}) {
		return
	}
	svc := c.ledgers
	if svc == nil {
		return
	}
	c.view.NotePeerStatusEvidence(svc.GetClosedLedgerIndex(), seq, hash, time.Now())
}

func (c *catchupReplayCoordinator) forwardLinkagePending(svc catchupLedgers, closed, tipSeq uint32) bool {
	if tipSeq <= closed+1 || tipSeq-closed > maxForwardDeltaGap {
		return false
	}
	next, known := c.view.SeqHash(closed + 1)
	if !known || next.hash == ([32]byte{}) {
		tip, tipKnown := c.view.SeqHash(tipSeq)
		return !tipKnown || !tip.haveParent
	}
	closedLedger := svc.GetClosedLedger()
	if closedLedger == nil {
		return true
	}
	if next.haveParent {
		return false
	}
	current, known := c.view.SeqHash(closed)
	return !known || current.hash == ([32]byte{})
}

// ensureCatchupAcquisition is the single funnel for gossip-driven consensus
// catch-up: record the best target, then arm one acquisition under the
// maxConcurrentCatchup cap. At the cap it only retargets, so a stream of
// ever-higher tips no longer fans out one acquisition per event; the completion
// path re-arms toward the latest target. Bounds CONCURRENCY only — callers do
// their own eligibility gating first.
func (c *catchupReplayCoordinator) ensureCatchupAcquisition(seq uint32, hash [32]byte, peerID uint64) {
	c.ensureCatchupAcquisitionWithPriority(seq, hash, peerID, catchupSourcePeer)
}

// ensureValidationCatchupAcquisition acquires each trusted-validation ledger
// without allowing a lagging validator to lower the preferred catch-up frontier.
func (c *catchupReplayCoordinator) ensureValidationCatchupAcquisition(seq uint32, hash [32]byte, peerID uint64) {
	c.ensureCatchupAcquisitionWithPriority(seq, hash, peerID, catchupSourceValidation)
}

func (c *catchupReplayCoordinator) ensureCatchupAcquisitionWithPriority(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	source catchupTargetSource,
) {
	svc := c.ledgers
	if svc == nil {
		return
	}
	if seq == 0 || seq <= svc.GetClosedLedgerIndex() {
		return
	}
	if _, held := svc.GetCachedLedgerByHash(hash); held {
		return
	}
	peerID, _ = c.admission.resolveAcquisitionPeer(seq, hash, peerID)
	if source == catchupSourcePeer {
		c.recordCatchupTarget(seq, hash, peerID)
	} else {
		c.recordValidationCatchupTarget(seq, hash, peerID, source)
	}
	if il := c.registry.Find(hash); il != nil && il.Reason() == inbound.ReasonConsensus {
		c.refreshCatchupAcquisitionPeer(il, peerID)
		return
	}
	c.armCatchupTowardTargetWithPeer(peerID)
}

func (c *catchupReplayCoordinator) refreshCatchupAcquisitionPeer(il *inbound.Ledger, peerID uint64) {
	if peerID == 0 || il.State() != inbound.StateWantBase || slices.Contains(il.Peers(), peerID) {
		return
	}
	c.admission.requestLedgerBase(il, peerID, "failed to request ledger base from replacement peer")
}

// Prefer a replay delta with a local parent, then a transaction-only
// fetch. Without a local parent the ledger needs a full-state walk.
func (c *catchupReplayCoordinator) startLedgerAcquisition(seq uint32, hash [32]byte, peerID uint64) bool {
	return c.startLedgerAcquisitionFromParent(seq, hash, peerID, nil)
}

func (c *catchupReplayCoordinator) startLedgerAcquisitionFromParent(seq uint32, hash [32]byte, peerID uint64, parent *ledger.Ledger) bool {
	if c.stoppedForShutdown() {
		return false
	}
	if seq != 0 && c.admission.belowFloor(seq) {
		return false
	}
	if c.isBuildingLedger(seq) {
		return false
	}
	if target := c.credibleCatchupFrontier(); target.seq == seq && target.hash == hash &&
		c.maybeStartHeaderParentDiscovery(target, peerID) {
		return true
	}
	c.acquisitionMu.Lock()
	defer c.unlockAcquisition()
	if step := c.recovery.consensus.stepHash; step != ([32]byte{}) && step != hash && c.registry.isAcquiringLocked(step) {
		return false
	}
	if !c.admission.canAdmitCatchupLocked(hash, maxConcurrentSpeculativeCatchup) {
		return false
	}
	c.admission.startWithParentLocked(seq, hash, peerID, parent)
	return c.registry.isAcquiringLocked(hash)
}

func (c *catchupReplayCoordinator) requestConsensusLedger(id consensus.LedgerID) error {
	if c.stoppedForShutdown() {
		return context.Canceled
	}
	hash := [32]byte(id)
	if hash == ([32]byte{}) {
		return nil
	}

	c.acquisitionMu.Lock()
	c.recovery.consensus.targetHash = hash
	recovery := c.recovery.consensus
	step := c.recovery.consensus.stepHash
	pipelineStep := c.replay.ownsLocked(step)
	if step != ([32]byte{}) && c.registry.isAcquiringLocked(step) && !pipelineStep {
		c.acquisitionMu.Unlock()
		return nil
	}
	pipelineTarget := c.replay.ownsLocked(hash)
	if c.registry.isAcquiringLocked(hash) && !pipelineTarget {
		c.recovery.consensus.stepHash = hash
		c.acquisitionMu.Unlock()
		return nil
	}
	if !pipelineTarget {
		c.recovery.consensus.stepHash = [32]byte{}
	}
	c.acquisitionMu.Unlock()
	seq, _ := c.view.SeqFor(hash)
	if c.recovery.continueFrozenPivotRecovery(seq, hash, 0) {
		return nil
	}
	if svc := c.ledgers; svc != nil && seq > svc.GetClosedLedgerIndex() {
		held, _ := svc.GetCachedLedgerByHash(hash)
		provenReplay := held != nil && held.Sequence() == seq && held.Hash() == hash
		_, _, _, forwardReplay, discardAnchor := c.recovery.recoveryForwardStep(svc, seq, hash, recovery)
		provenReplay = provenReplay || forwardReplay
		if discardAnchor {
			c.acquisitionMu.Lock()
			if c.recovery.consensus.anchorSeq == recovery.anchorSeq &&
				c.recovery.consensus.anchorHash == recovery.anchorHash {
				c.recovery.consensus.anchorSeq = 0
				c.recovery.consensus.anchorHash = [32]byte{}
			}
			c.acquisitionMu.Unlock()
		}
		if !provenReplay {
			peerID, found := c.admission.resolveAcquisitionPeer(seq, hash, 0)
			if found && c.recovery.beginFrozenPivotRecovery(seq, hash, peerID) {
				return nil
			}
		}
	}
	c.replay.reconcileTarget(seq, hash)
	c.armConsensusCatchup()
	return nil
}

// Caller holds acquisitionMu and releases it through unlockAcquisition.
func (c *acquisitionRuntime) deferPeerDisconnectLocked(peerID peermanagement.PeerID) {
	c.disconnectedPeers = append(c.disconnectedPeers, peerID)
}

// unlockAcquisition releases acquisitionMu, then outer, and only then reports the
// peers queued by deferPeerDisconnectLocked: the disconnect handler takes router,
// coordinator and adaptor locks.
func (c *acquisitionRuntime) unlockAcquisition(outer ...*sync.Mutex) {
	disconnected := c.disconnectedPeers
	c.disconnectedPeers = nil
	c.acquisitionMu.Unlock()
	for _, mu := range outer {
		mu.Unlock()
	}
	for _, peerID := range disconnected {
		c.onPeerDisconnect(peerID)
	}
}

// lockCommit takes replayCommitMu, then acquisitionMu: the only order in which
// both are held.
func (c *acquisitionRuntime) lockCommit() {
	c.replayCommitMu.Lock()
	c.acquisitionMu.Lock()
}

func (c *acquisitionRuntime) unlockCommit() {
	c.unlockAcquisition(&c.replayCommitMu)
}

// lockCommitContext takes replayCommitMu alone, polling so that a canceled
// publication stops waiting.
func (c *acquisitionRuntime) lockCommitContext(ctx context.Context) bool {
	for {
		if c.replayCommitMu.TryLock() {
			return true
		}
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return false
		case <-timer.C:
		}
	}
}

func isAcquisitionDisconnectError(err error) bool {
	return errors.Is(err, peermanagement.ErrPeerNotFound) ||
		errors.Is(err, peermanagement.ErrConnectionClosed)
}

func isReplayAvailabilityError(err message.ReplyError) bool {
	return err == message.ReplyErrorNoNode || err == message.ReplyErrorNoLedger
}

func (c *catchupReplayCoordinator) onLedgerSwitched(seq uint32, _ [32]byte, parentHash [32]byte, historyFloor uint32) {
	if seq == 0 {
		return
	}
	c.historyBackfill.Start(seq-1, parentHash, 0, historyFloor)
}

func (c *catchupReplayCoordinator) onLedgerFullyValidated(seq uint32, hash [32]byte) {
	// This callback also observes remote quorums before their ledger is local.
	// Retention follows our installed validated state, not an uninstalled head.
	if c.ledgers != nil {
		c.pruneHistoryBackfill(c.ledgers.GetValidatedLedgerIndex())
	}
	c.recordSeqHash(seq, hash, [32]byte{}, false)
	if c.recovery.locallySatisfiesLedger(seq, hash) {
		c.recovery.retireLocallySatisfiedLedger(seq, hash, "ledger_validated")
	}

	removed := make(map[[32]byte]struct{})
	var legacy []*inbound.Ledger

	c.lockCommit()
	for _, candidate := range c.registry.Active() {
		if candidate.Reason() != inbound.ReasonConsensus ||
			candidate.Seq() != seq || candidate.Hash() == hash {
			continue
		}
		if c.registry.discardInboundAcquisitionLocked(candidate) {
			legacy = append(legacy, candidate)
			removed[candidate.Hash()] = struct{}{}
		}
	}
	for _, replayHash := range c.registry.deltas.AbandonOtherAtSequence(seq, hash) {
		removed[replayHash] = struct{}{}
	}
	pipelineConflict := c.replay.phase.isActive() &&
		((seq == c.replay.anchorSeq && hash != c.replay.anchorHash) ||
			(seq == c.replay.targetSeq && hash != c.replay.targetHash))
	if entry := c.replay.entries[seq]; entry != nil && entry.hash != hash {
		pipelineConflict = true
	}
	var pipelineRetirement standardReplayRetirement
	if pipelineConflict {
		for _, pipelineEntry := range c.replay.entries {
			removed[pipelineEntry.hash] = struct{}{}
		}
		pipelineRetirement = c.replay.cancelLocked("validation_conflict")
		legacy = append(legacy, pipelineRetirement.ledgers...)
		pipelineRetirement.ledgers = nil
	}
	if victim := c.recovery.obsoleteCatchupVictimLocked(seq); victim != nil && c.registry.discardInboundAcquisitionLocked(victim) {
		legacy = append(legacy, victim)
		removed[victim.Hash()] = struct{}{}
	}
	if _, ok := removed[c.recovery.consensus.stepHash]; ok {
		c.recovery.consensus.stepHash = [32]byte{}
	}
	if _, ok := removed[c.recovery.consensus.targetHash]; ok {
		c.recovery.consensus = consensusRecovery{}
	}
	c.unlockCommit()

	c.recordValidationCatchupTarget(seq, hash, 0, catchupSourceQuorum)

	c.retireLegacyAcquisitions(legacy)
	c.replay.retire(pipelineRetirement)
	if len(removed) > 0 {
		c.logger.Info("canceled acquisitions superseded by trusted validation quorum",
			"seq", seq,
			"hash", fmt.Sprintf("%x", hash[:8]),
			"canceled", len(removed),
		)
	}
	c.armValidatedLedgerAcquisition(seq, hash)
}

// FetchInfo returns the inbound-ledger acquisition snapshot served by the
// fetch_info RPC. Safe to call from any goroutine.
func (c *catchupReplayCoordinator) FetchInfo() map[string]any {
	return c.registry.Info()
}

// FastSyncMetrics returns the current bounded outcome counters.
func (c *catchupReplayCoordinator) FastSyncMetrics() FastSyncMetrics {
	c.acquisitionMu.Lock()
	depth := len(c.replay.entries)
	readyDepth := 0
	for _, entry := range c.replay.entries {
		if !entry.readyAt.IsZero() {
			readyDepth++
		}
	}
	headSeq := uint32(0)
	blockedUs := uint64(0)
	if c.replay.phase.isActive() {
		headSeq = c.replay.anchorSeq + 1
		if !c.replay.headBlockedAt.IsZero() {
			blockedUs = durationMicros(time.Since(c.replay.headBlockedAt))
		}
	}
	targetSeq := c.replay.targetSeq
	pivotSeq := c.replay.pivotSeq
	preparedTailSeq := c.replay.collectSeq
	generation := c.replay.generation
	pivotHash := c.replay.pivotHash
	pivotStartedAt := c.replay.pivotStartedAt
	c.acquisitionMu.Unlock()
	pivotStateRate := uint64(0)
	if pivot := c.registry.Find(pivotHash); pivot != nil && !pivotStartedAt.IsZero() {
		if elapsed := time.Since(pivotStartedAt); elapsed > 0 {
			pivotStateRate = uint64(float64(pivot.Snapshot().StateUseful) / elapsed.Seconds())
		}
	}
	trustedHeadSeq := uint32(0)
	if target := c.view.Target(); target.source == catchupSourceQuorum {
		trustedHeadSeq = target.seq
	}
	return FastSyncMetrics{
		CompletionRecheckAccepted:            c.completionRecheckAccepted.Load(),
		CompletionRecheckRejectedNoEvidence:  c.completionRecheckRejectedNoEvidence.Load(),
		CompletionRecheckRejectedBelowQuorum: c.completionRecheckRejectedBelowQuorum.Load(),
		CompletionRecheckRejectedUnavailable: c.completionRecheckRejectedUnavailable.Load(),
		TargetSuperseded:                     c.targetSuperseded.Load(),
		ObsoleteAcquisitionCompleted:         c.obsoleteAcquisitionCompleted.Load(),
		ReplayDeltaRequested:                 c.replayDeltaRequested.Load(),
		ReplayDeltaNoLedger:                  c.replayDeltaNoLedger.Load(),
		ReplayDeltaNoNode:                    c.replayDeltaNoNode.Load(),
		ReplayDeltaAvailabilityFallbacks:     c.replayDeltaAvailabilityFallbacks.Load(),
		RecoveryLocallySatisfied:             c.recoveryLocallySatisfied.Load(),
		ReplayPipelineRequested:              c.replayPipelineRequested.Load(),
		ReplayPipelineReady:                  c.replayPipelineReady.Load(),
		ReplayPipelineApplied:                c.replayPipelineApplied.Load(),
		ReplayPipelineDiscarded:              c.replayPipelineDiscarded.Load(),
		ReplayPipelineRetried:                c.replayPipelineRetried.Load(),
		ReplayPipelineFallbacks:              c.replayPipelineFallbacks.Load(),
		ReplayPipelineBackpressureEvents:     c.replayPipelineBackpressureEvents.Load(),
		ReplayPipelineRetargetFailures:       c.replayPipelineRetargetFailures.Load(),
		ReplayPipelineAcquireUs:              c.replayPipelineAcquireUs.Load(),
		ReplayPipelineReadyWaitUs:            c.replayPipelineReadyWaitUs.Load(),
		ReplayPipelineApplyUs:                c.replayPipelineApplyUs.Load(),
		ReplayPipelinePersistUs:              c.replayPipelinePersistUs.Load(),
		ReplayPipelineWindow:                 standardReplayPipelineWindow,
		ReplayPipelinePreparedLimit:          standardReplayPreparedLimit,
		ReplayPipelineDepth:                  uint32(depth),
		ReplayPipelineReadyDepth:             uint32(readyDepth),
		ReplayPipelinePivotSeq:               pivotSeq,
		ReplayPipelinePreparedTailSeq:        preparedTailSeq,
		ReplayPipelineTrustedHeadSeq:         trustedHeadSeq,
		ReplayPipelineGeneration:             generation,
		ReplayPipelinePivotStateNodesPerSec:  pivotStateRate,
		ReplayPipelineHeadSeq:                headSeq,
		ReplayPipelineTargetSeq:              targetSeq,
		ReplayPipelineHeadBlockedUs:          blockedUs,
	}
}

func (c *acquisitionRuntime) recordCompletionRecheck(result validationRecheckResult) {
	switch result {
	case validationRecheckAccepted:
		c.completionRecheckAccepted.Add(1)
	case validationRecheckNoEvidence:
		c.completionRecheckRejectedNoEvidence.Add(1)
	case validationRecheckBelowQuorum:
		c.completionRecheckRejectedBelowQuorum.Add(1)
	case validationRecheckUnavailable:
		c.completionRecheckRejectedUnavailable.Add(1)
	}
}

// ClearFetchInfo resets the acquisition counters and recent-failure history,
// backing fetch_info's `clear` param.
func (c *catchupReplayCoordinator) ClearFetchInfo() {
	if c.stoppedForShutdown() {
		return
	}
	c.lockCommit()
	ledgers := c.registry.Clear()
	for _, il := range ledgers {
		c.registry.restoreReplayFallbackLocked(il)
	}
	retirement := c.replay.cancelLocked("fetch_info_clear")
	c.unlockCommit()
	c.retireLegacyAcquisitions(ledgers)
	c.replay.retire(retirement)
}

func (c *catchupReplayCoordinator) retireLegacyAcquisitions(ledgers []*inbound.Ledger) {
	for _, ledger := range ledgers {
		if lane := c.currentAcquisitionWork(); lane != nil {
			lane.cancelLedger(ledger)
		}
		c.retireAcquisitionStore(c.lifecycleContext(), ledger)
	}
}

// RequestLedger triggers (or joins) a generic acquisition of a ledger from
// peers, backing the ledger_request RPC. When hash is zero the target is
// resolved from the validated ledger's skip list, and a ReasonGeneric
// acquisition is started (or the in-flight one reused). started=true while
// an acquisition is in flight; (nil,false,false) when the target can't be
// resolved or no peer is available.
//
// reference distinguishes the two acquiring shapes: false when the
// snapshot is the target ledger itself; true when it is a 256-aligned
// reference ledger being fetched only to learn the target's hash.
//
// Safe to call from an RPC goroutine: the registry and each acquisition guard
// their own state.
func (c *catchupReplayCoordinator) RequestLedger(hash [32]byte, seq uint32) (acquiring map[string]any, started, reference bool) {
	if c.stoppedForShutdown() {
		return nil, false, false
	}
	// Don't acquire history online-delete has reclaimed: rippled's
	// LedgerMaster::shouldAcquire refuses to fetch a missing ledger below
	// minimumOnline. Re-fetching it would only feed the rotator another
	// delete. Forward catch-up / validation acquisitions are above the
	// validated tip (≥ floor) so they never hit this gate.
	if seq != 0 && c.admission.belowFloor(seq) {
		c.logger.Debug("ledger_request declined: below online-delete floor",
			"seq", seq, "floor", c.admission.floor.MinimumOnline())
		return nil, false, false
	}
	if hash == ([32]byte{}) {
		if seq == 0 {
			return nil, false, false
		}
		svc := c.ledgers
		if svc == nil {
			return nil, false, false
		}
		vl := svc.GetValidatedLedger()
		if vl == nil {
			return nil, false, false
		}
		h, ok, err := vl.HashOfSeq(seq)
		if err != nil {
			return nil, false, false
		}
		if !ok {
			// seq is past the rolling window and not 256-aligned, so its hash
			// isn't directly in the validated ledger. Resolve it through a
			// 256-aligned reference ledger whose hash IS enshrined in the skip
			// list.
			refIndex := getCandidateLedger(seq)
			refHash, refOK, err := vl.HashOfSeq(refIndex)
			if err != nil || !refOK {
				return nil, false, false
			}
			refLedger, err := svc.GetLedgerByHash(refHash)
			if err != nil || refLedger == nil {
				// We lack the reference ledger needed to learn the target's
				// hash — acquire it and report it as the in-flight reference.
				if snap, ok := c.admission.startGenericAcquisition(refHash, refIndex); ok {
					return snap, true, true
				}
				return nil, false, false
			}
			h, ok, err = refLedger.HashOfSeq(seq)
			if err != nil || !ok {
				return nil, false, false
			}
		}
		hash = h
	}

	if snap, ok := c.admission.startGenericAcquisition(hash, seq); ok {
		return snap, true, false
	}
	return nil, false, false
}

// getCandidateLedger rounds seq up to the next multiple of 256 — the nearest
// ancestor whose hash is enshrined in the historical skip list and is therefore
// easy to resolve, then close enough (within 256) to hold seq's hash in its own
// rolling list.
func getCandidateLedger(seq uint32) uint32 {
	return (seq + 255) &^ 255
}

func (c *catchupReplayCoordinator) completeStoredConsensusRecovery(seq uint32, hash, parentHash [32]byte, initialCandidate bool) bool {
	if c.stoppedForShutdown() {
		return false
	}
	if c.replayFaultBlocked() {
		return false
	}
	c.acquisitionMu.Lock()
	delete(c.registry.replayFallbackRequired, hash)
	c.acquisitionMu.Unlock()
	_, result := c.adaptor.recheckFullyValidated(seq, hash)
	c.recordCompletionRecheck(result)
	obsolete := c.isObsoleteRecoveryCompletion(seq, hash)
	if result == validationRecheckAccepted {
		c.recordAcquiredSeqHash(seq, hash, parentHash)
		c.promoteCompletedLedger(seq, hash)
	} else if !obsolete {
		c.recordAcquiredSeqHash(seq, hash, parentHash)
	}
	if obsolete {
		c.obsoleteAcquisitionCompleted.Add(1)
		c.armConsensusCatchup()
		return false
	}
	if initialCandidate {
		accepted, rearm := c.tryInitialLedgerSwitch(seq, hash)
		if rearm {
			c.armConsensusCatchup()
		}
		return accepted
	}

	if !c.shouldSwitchConsensusLedger(seq, hash) {
		_, rearm := c.finishConsensusRecoveryStep(seq, hash)
		if rearm {
			c.armConsensusCatchup()
		}
		return false
	}

	accepted, rearm := c.tryConsensusLedgerSwitch(seq, hash)
	if rearm {
		c.armConsensusCatchup()
	}
	return accepted
}

func (c *catchupReplayCoordinator) isObsoleteRecoveryCompletion(seq uint32, hash [32]byte) bool {
	c.acquisitionMu.Lock()
	target := c.recovery.consensus.targetHash
	step := c.recovery.consensus.stepHash
	c.acquisitionMu.Unlock()
	if target != ([32]byte{}) {
		return target != hash && step != hash
	}
	frontier := c.credibleCatchupFrontier()
	if frontier.source == catchupSourcePeer {
		return frontier.seq == seq && frontier.hash != hash
	}
	return frontier.hash != ([32]byte{}) &&
		frontier.hash != hash && frontier.seq >= seq
}

func (c *catchupReplayCoordinator) promoteCompletedLedger(seq uint32, hash [32]byte) {
	if c.engine == nil {
		return
	}
	acceptable, err := c.engine.CanAcceptLedger(consensus.LedgerID(hash))
	if err != nil {
		c.logger.Debug("validated ledger acceptance check failed", "error", err, "seq", seq)
		return
	}
	if !acceptable {
		return
	}
	signTime, result := c.adaptor.recheckFullyValidated(seq, hash)
	if result != validationRecheckAccepted {
		return
	}
	if svc := c.ledgers; svc != nil {
		svc.PromoteStoredValidatedLedgerAtContext(c.lifecycleContext(), seq, hash, signTime)
	}
}

func (c *catchupReplayCoordinator) shouldSwitchConsensusLedger(seq uint32, hash [32]byte) bool {
	frontier := c.credibleCatchupFrontier()

	c.acquisitionMu.Lock()
	defer c.acquisitionMu.Unlock()

	target := c.recovery.consensus.targetHash
	if target != ([32]byte{}) {
		return target == hash
	}
	if frontier.seq == seq && frontier.hash != ([32]byte{}) && frontier.hash != hash {
		return false
	}
	return !aheadByMoreThan(frontier.seq, seq, 1) && seq > c.lastHandoffSeq
}

func (c *catchupReplayCoordinator) tryConsensusLedgerSwitch(seq uint32, hash [32]byte) (accepted, rearm bool) {
	result := consensus.LedgerSwitchIrrelevant
	if c.engine != nil {
		var err error
		result, err = c.engine.TrySwitchToLedger(consensus.LedgerID(hash))
		if err != nil {
			c.logger.Debug("consensus ledger switch failed", "error", err, "seq", seq)
			result = consensus.LedgerSwitchIrrelevant
		}
	}
	if result != consensus.LedgerSwitchAccepted {
		c.retainConsensusLedgerSwitch(hash)
		return false, false
	}

	_, rearm = c.finishConsensusRecoveryStep(seq, hash)
	if c.adaptor.GetOperatingMode() < consensus.OpModeTracking {
		c.adaptor.SetOperatingMode(consensus.OpModeTracking)
	}
	return true, rearm
}

func (c *catchupReplayCoordinator) retainConsensusLedgerSwitch(hash [32]byte) {
	c.acquisitionMu.Lock()
	defer c.acquisitionMu.Unlock()

	if c.recovery.consensus.targetHash == ([32]byte{}) {
		c.recovery.consensus.targetHash = hash
	}
}

func (c *catchupReplayCoordinator) finishConsensusRecoveryStep(seq uint32, hash [32]byte) (notify, rearm bool) {
	frontierSeq := c.credibleCatchupFrontier().seq

	c.acquisitionMu.Lock()
	defer c.acquisitionMu.Unlock()

	target := c.recovery.consensus.targetHash
	if target != ([32]byte{}) {
		c.recovery.consensus.clearStepLocked(hash)
		if target != hash {
			currentAnchorUsable := c.recovery.consensus.anchorHash != ([32]byte{}) &&
				c.view.Reaches(
					c.recovery.consensus.anchorSeq,
					c.recovery.consensus.anchorHash,
					target,
				)
			if c.view.Reaches(seq, hash, target) &&
				(!currentAnchorUsable || seq > c.recovery.consensus.anchorSeq) {
				c.recovery.consensus.anchorSeq = seq
				c.recovery.consensus.anchorHash = hash
			}
			return false, true
		}
		c.recovery.consensus.anchorSeq = seq
		c.recovery.consensus.anchorHash = hash
		c.recovery.consensus.targetHash = [32]byte{}
		c.recovery.consensus.stepHash = [32]byte{}
		c.recordConsensusHandoffLocked(seq)
		return true, false
	}

	if aheadByMoreThan(frontierSeq, seq, 1) {
		return false, true
	}
	if seq <= c.lastHandoffSeq {
		return false, aheadByMoreThan(frontierSeq, seq, 0)
	}
	c.lastHandoffSeq = seq
	return true, false
}

func (c *catchupReplayCoordinator) tryInitialLedgerSwitch(seq uint32, hash [32]byte) (accepted, rearm bool) {
	result := consensus.LedgerSwitchIrrelevant
	if c.engine != nil {
		var err error
		result, err = c.engine.TrySwitchToLedger(consensus.LedgerID(hash))
		if err != nil {
			c.logger.Debug("initial ledger switch failed", "error", err, "seq", seq)
			result = consensus.LedgerSwitchIrrelevant
		}
	}

	rearm = c.finishInitialLedgerSwitch(seq, hash, result)
	if result == consensus.LedgerSwitchAccepted {
		if c.adaptor.GetOperatingMode() < consensus.OpModeTracking {
			c.adaptor.SetOperatingMode(consensus.OpModeTracking)
		}
		return true, rearm
	}
	return false, rearm
}

func (c *catchupReplayCoordinator) finishInitialLedgerSwitch(
	seq uint32,
	hash [32]byte,
	result consensus.LedgerSwitchResult,
) bool {
	frontierSeq := c.credibleCatchupFrontier().seq

	c.acquisitionMu.Lock()
	defer c.acquisitionMu.Unlock()

	c.recovery.consensus.clearStepLocked(hash)
	target := c.recovery.consensus.targetHash
	if result == consensus.LedgerSwitchBusy {
		if target == ([32]byte{}) {
			c.recovery.consensus.targetHash = hash
		}
		return false
	}

	if target == hash {
		c.recovery.consensus.anchorSeq = seq
		c.recovery.consensus.anchorHash = hash
		c.recovery.consensus.targetHash = [32]byte{}
	}
	if target != ([32]byte{}) && target != hash &&
		c.view.Reaches(seq, hash, target) {
		currentAnchorUsable := c.recovery.consensus.anchorHash != ([32]byte{}) &&
			c.view.Reaches(
				c.recovery.consensus.anchorSeq,
				c.recovery.consensus.anchorHash,
				target,
			)
		if !currentAnchorUsable || seq > c.recovery.consensus.anchorSeq {
			c.recovery.consensus.anchorSeq = seq
			c.recovery.consensus.anchorHash = hash
		}
	}

	if result == consensus.LedgerSwitchAccepted {
		c.recordConsensusHandoffLocked(seq)
	}
	return (target != ([32]byte{}) && target != hash) ||
		aheadByMoreThan(frontierSeq, seq, 0)
}

func (c *catchupReplayCoordinator) recordConsensusHandoffLocked(seq uint32) {
	if seq > c.lastHandoffSeq {
		c.lastHandoffSeq = seq
	}
}

func (c *catchupReplayCoordinator) failConsensusRecoveryStep(hash [32]byte) {
	c.acquisitionMu.Lock()
	defer c.acquisitionMu.Unlock()
	if c.recovery.consensus.stepHash != hash {
		return
	}
	if c.recovery.consensus.targetHash == hash {
		c.recovery.consensus = consensusRecovery{
			anchorHash: c.recovery.consensus.anchorHash,
			anchorSeq:  c.recovery.consensus.anchorSeq,
		}
		return
	}
	c.recovery.consensus.stepHash = [32]byte{}
}

// maybeAcquireFromValidation arms inbound acquisition for a ledger attested
// by a single TRUSTED validation, before the hash reaches quorum. It is the
// non-quorum counterpart to armValidatedLedgerAcquisition, acquiring the
// ledger on EVERY trusted current validation when we don't already have it
// — quorum is not required. With only the quorum-gated path, a node below
// quorum (3 of 4 trusted validators on the network tip) never fetched that
// tip and stalled in the wrongLedger chase loop.
//
// This only ACQUIRES. Advancing validatedLedger still flows through the
// quorum gate (onFullyValidated → SetValidatedLedger), so a sub-quorum
// fetch cannot move our validated tip and carries no state-divergence
// risk; it just makes the ledger locally available so the node can rejoin
// consensus on the network's chain instead of holding no position.
func (c *catchupReplayCoordinator) maybeAcquireFromValidation(v *consensus.Validation, originPeer uint64) {
	if v == nil || v.LedgerSeq == 0 {
		return
	}
	// Only trusted validators steer chain selection.
	if !c.adaptor.IsTrusted(v.NodeID) {
		return
	}
	// Record the hash for this seq regardless of the acquire gate below: the
	// forward-delta decision needs it for closed+1 and for our own closed seq
	// (same-branch check). Validations carry no parent hash.
	c.recordValidationSeqHash(v.LedgerSeq, [32]byte(v.LedgerID))

	svc := c.ledgers
	if svc == nil {
		return
	}
	ourSeq := svc.GetClosedLedgerIndex()
	if c.adaptor.GetOperatingMode() == consensus.OpModeFull && aheadByMoreThan(v.LedgerSeq, ourSeq, 2) {
		c.adaptor.SetOperatingMode(consensus.OpModeConnected)
		c.logger.Warn("trusted validation is ahead; leaving Full mode",
			"our_seq", ourSeq,
			"validated_seq", v.LedgerSeq,
		)
	}
	// Gate on the VALIDATED tip, never the closed/built tip. The equal-sequence
	// exception retains the validating peer only while a fast-loaded ledger is
	// provisional; promotion still requires quorum.
	validated := svc.GetValidatedLedgerIndex()
	if v.LedgerSeq < validated ||
		(v.LedgerSeq == validated && !svc.IsFastLoadProvisional()) {
		return
	}
	hash := [32]byte(v.LedgerID)
	c.recordValidationCatchupTarget(
		v.LedgerSeq,
		hash,
		originPeer,
		catchupSourceValidation,
	)
	// This runs on the validation router. Never probe SQLite synchronously:
	// pruning can own its single connection for multiple consensus rounds.
	// Storage-only candidates are resolved by detached acquisition/admission.
	if _, held := svc.GetCachedLedgerByHash(hash); held {
		return
	}
	// A trusted tip AT OR BELOW our closed tip on a chain we don't hold is a
	// consensus-island signature: we ran ahead on our own branch while the
	// majority validated another. The forward funnel below never fetches behind
	// closed, so acquire it directly — without it the validation trie can never
	// place the majority branch (rippled RCLValidationsAdaptor::acquire).
	if v.LedgerSeq <= svc.GetClosedLedgerIndex() {
		if c.isBuildingLedger(v.LedgerSeq) {
			return
		}
		c.startLedgerAcquisition(v.LedgerSeq, hash, originPeer)
		return
	}
	c.ensureValidationCatchupAcquisition(v.LedgerSeq, hash, originPeer)
}

func (c *catchupReplayCoordinator) armValidatedLedgerAcquisition(seq uint32, hash [32]byte) {
	defer func() {
		if rv := recover(); rv != nil {
			c.logger.Error("armValidatedLedgerAcquisition panic recovered",
				"seq", seq,
				"hash", fmt.Sprintf("%x", hash[:8]),
				"panic", rv,
			)
		}
	}()
	if seq == 0 {
		return
	}
	svc := c.ledgers
	if svc == nil {
		return
	}
	// Ordinary validated history stays monotonic. The equal-sequence exception
	// is limited to replacing a provisional fast-loaded ledger after quorum;
	// gating on the closed-ledger index would also swallow recovery from a
	// private chain whose closed frontier ran ahead of its validated frontier.
	validated := svc.GetValidatedLedgerIndex()
	if seq < validated ||
		(seq == validated && !svc.IsFastLoadProvisional()) {
		return
	}
	if held, ok := svc.GetCachedLedgerByHash(hash); ok && held.Sequence() == seq {
		c.acquisitionMu.Lock()
		c.recovery.consensus.targetHash = hash
		c.acquisitionMu.Unlock()
		c.runLifecycleTask(func(context.Context) {
			c.promoteCompletedLedger(seq, hash)
			c.armConsensusCatchup()
		})
		return
	}

	// Walk peers in ID order so the chosen peer (and the emitted log)
	// is reproducible across runs. Any peer with the hash can serve it.
	var (
		preferredPeerID uint64
		fallbackPeerID  uint64
	)
	for _, peer := range c.view.Peers() {
		if fallbackPeerID == 0 {
			fallbackPeerID = uint64(peer.peerID)
		}
		if peer.LedgerSeq >= seq {
			preferredPeerID = uint64(peer.peerID)
			break
		}
	}
	if preferredPeerID == 0 {
		preferredPeerID = fallbackPeerID
	}
	if preferredPeerID == 0 {
		return
	}

	// Keep the newest target even when the speculative slots are full; completion
	// or maintenance will re-arm it when capacity becomes available.
	c.recordValidationCatchupTarget(
		seq,
		hash,
		preferredPeerID,
		catchupSourceQuorum,
	)
	if c.isBuildingLedger(seq) {
		return
	}
	c.logger.Info("arming acquisition for stashed validation",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"preferred_peer", preferredPeerID,
	)
	c.armCatchupTowardTargetWithPeer(preferredPeerID)
}

type buildingLedgerEngine interface {
	BuildingLedgerSeq() uint32
}

func (c *catchupReplayCoordinator) isBuildingLedger(seq uint32) bool {
	engine, ok := c.engine.(buildingLedgerEngine)
	return ok && seq != 0 && engine.BuildingLedgerSeq() == seq
}

func (c *catchupReplayCoordinator) onLedgerBuilt(seq uint32, hash [32]byte) {
	c.recovery.retireLocallySatisfiedLedger(seq, hash, "ledger_built")
	c.armCatchupTowardTarget()
}

// checkBehind decides what to do based on how far behind a peer
// reports. Two outcomes:
//
//   - peerSeq <= ourSeq+1: we're caught up. If still in Tracking and
//     our LCL hash matches peers' majority, transition to Full.
//     Otherwise stay in Tracking until network preference is established.
//   - peerSeq > ourSeq+1: we're behind by more than one ledger. If the
//     peer's tip is network-preferred, arm one acquisition. Subsequent
//     status changes chain acquisitions forward as we adopt each ledger
//     and ourSeq advances.
//
// Only one acquisition fires per call. A faster "range walk" that
// issues concurrent requests for every seq between ourLCL+1 and
// peerSeq would need the intermediate ledger hashes, which we don't
// know until each acquired header reveals its ParentHash; we rely on
// forward status gossip instead. Replayer already supports concurrent
// in-flight acquisitions, so switching to backward-walk later is a
// localized change in this function.
func (c *catchupReplayCoordinator) checkBehind(peerSeq uint32, peerHash [32]byte, peerID uint64) {
	svc := c.ledgers
	if svc == nil {
		return
	}

	ourSeq := svc.GetClosedLedgerIndex()
	networkSeq := ourSeq
	if validatedSeq := svc.GetValidatedLedgerIndex(); validatedSeq > networkSeq {
		networkSeq = validatedSeq
	}
	if validatedSeq := c.adaptor.networkValidatedSeq.Load(); validatedSeq > networkSeq {
		networkSeq = validatedSeq
	}
	frontier := c.credibleCatchupFrontier()
	if frontier.seq > networkSeq {
		networkSeq = frontier.seq
	}
	peerPreferred := c.peerLedgerIsPreferred(peerHash)
	if peerPreferred && peerSeq > networkSeq {
		networkSeq = peerSeq
	}

	// If we're caught up (gap ≤ 1) and not yet Full, transition to Full
	// only if our LCL hash matches what the majority of peers report.
	if !aheadByMoreThan(networkSeq, ourSeq, 1) {
		if c.adaptor.GetOperatingMode() == consensus.OpModeTracking {
			validatedSeq := svc.GetValidatedLedgerIndex()
			if !aheadByMoreThan(networkSeq, validatedSeq, 1) && c.ourLCLMatchesPeers() {
				c.logger.Info("caught up with network, transitioning to Full",
					"our_seq", ourSeq,
					"peer_seq", networkSeq,
				)
				c.adaptor.SetOperatingMode(consensus.OpModeFull)
			} else {
				c.logger.Info("caught up but validated LCL is not aligned, staying in Tracking",
					"our_seq", ourSeq,
					"validated_seq", validatedSeq,
					"peer_seq", networkSeq,
				)
			}
		}
		return
	}
	if !aheadByMoreThan(peerSeq, ourSeq, 1) {
		return
	}
	if !peerPreferred {
		return
	}

	c.logger.Info("behind network, driving catch-up toward peer tip",
		"our_seq", ourSeq,
		"peer_seq", peerSeq,
		"gap", peerSeq-ourSeq,
		"peer", peerID,
	)

	// Funnel through the bounded catch-up. Both acquisition paths install their
	// own state machines, so responses have a live consumer; a bare mtGET_LEDGER
	// broadcast would arrive with none and drop.
	c.ensureCatchupAcquisition(peerSeq, peerHash, peerID)
}

func aheadByMoreThan(seq, base, distance uint32) bool {
	return seq > base && seq-base > distance
}

func (c *catchupReplayCoordinator) catchupFrontierIsCredible(target catchupTarget) bool {
	if target.hash == ([32]byte{}) {
		return false
	}
	if target.source != catchupSourcePeer {
		return true
	}

	found := slices.ContainsFunc(c.view.Peers(), func(peer peerStatus) bool {
		return peer.LedgerSeq == target.seq && peer.LedgerHash == target.hash
	})
	return found && c.peerLedgerIsPreferred(target.hash)
}

func (c *catchupReplayCoordinator) credibleCatchupFrontier() catchupTarget {
	target := c.view.Target()
	if !c.catchupFrontierIsCredible(target) {
		return catchupTarget{}
	}
	return target
}

// ourLCLMatchesPeers checks if our closed ledger hash matches what the
// majority of tracked peers report. Returns true if we have no peer data
// (to avoid blocking startup).
func (c *catchupReplayCoordinator) ourLCLMatchesPeers() bool {
	svc := c.ledgers
	if svc == nil {
		return true
	}
	closedLedger := svc.GetClosedLedger()
	if closedLedger == nil {
		return true
	}
	ourHash := closedLedger.Hash()
	ourSeq := svc.GetClosedLedgerIndex()

	peers := c.view.Peers()
	if len(peers) == 0 {
		return true
	}

	matching := 0
	total := 0
	for _, ps := range peers {
		if ps.LedgerSeq == ourSeq {
			total++
			if ps.LedgerHash == ourHash {
				matching++
			}
		}
	}

	// If no peers at our seq, allow transition (they may have advanced)
	if total == 0 {
		return true
	}

	return matching > total/2
}

func (r *Router) handleLedgerData(msg *peermanagement.InboundMessage) bool {
	if r.catchupReplay != nil && r.catchupReplay.stoppedForShutdown() {
		return false
	}
	decoded, err := message.Decode(message.TypeLedgerData, msg.Payload)
	if err != nil {
		r.logger.Warn("failed to decode ledger_data", "error", err, "peer", msg.PeerID)
		if !msg.SelectPeerCharge(resource.FeeMalformedRequest(), "ledger-data-decode") {
			r.acquisition.IncPeerBadData(uint64(msg.PeerID), "ledger-data-decode")
		}
		return false
	}
	ld, ok := decoded.(*message.LedgerData)
	if !ok {
		return false
	}
	if len(ld.LedgerHash) != 32 {
		r.logger.Warn("invalid ledger_data ledger hash", "peer", msg.PeerID, "length", len(ld.LedgerHash))
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), "ledger-data-hash") {
			r.acquisition.IncPeerBadData(uint64(msg.PeerID), "ledger-data-hash")
		}
		return false
	}
	if ld.InfoType < message.LedgerInfoBase || ld.InfoType > message.LedgerInfoTsCandidate {
		r.logger.Warn("invalid ledger_data info type", "peer", msg.PeerID, "info_type", ld.InfoType)
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), "ledger-data-type") {
			r.acquisition.IncPeerBadData(uint64(msg.PeerID), "ledger-data-type")
		}
		return false
	}
	if ld.InfoType == message.LedgerInfoTsCandidate && ld.LedgerSeq != 0 {
		r.logger.Warn("invalid ledger_data ledger sequence", "peer", msg.PeerID, "seq", ld.LedgerSeq)
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), "ledger-data-sequence") {
			r.acquisition.IncPeerBadData(uint64(msg.PeerID), "ledger-data-sequence")
		}
		return false
	}
	if ld.InfoType != message.LedgerInfoTsCandidate && r.invalidFutureLedgerSequence(ld.LedgerSeq) {
		// A relay may pass data outside this node's validation window. Rippled
		// drops that reply without charging the peer because the relay's view may
		// legitimately be ahead of ours.
		r.logger.Debug("dropping out-of-range ledger_data", "peer", msg.PeerID, "seq", ld.LedgerSeq)
		return false
	}
	if ld.HasError() &&
		(ld.Error < message.ReplyErrorNoLedger || ld.Error > message.ReplyErrorBadRequest) {
		r.logger.Warn("invalid ledger_data reply error", "peer", msg.PeerID, "error", ld.Error)
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), "ledger-data-error") {
			r.acquisition.IncPeerBadData(uint64(msg.PeerID), "ledger-data-error")
		}
		return false
	}
	if ld.HasError() {
		r.logger.Warn("inbound ledger: peer returned reply error",
			"peer", msg.PeerID,
			"seq", ld.LedgerSeq,
			"info_type", ld.InfoType,
			"reply_error", ld.Error,
			"nodes", len(ld.Nodes),
		)
	}
	if err := inbound.ValidateReplyNodeCount(ld.Nodes); err != nil {
		r.logger.Warn("invalid ledger_data node count",
			"error", err,
			"peer", msg.PeerID,
			"seq", ld.LedgerSeq,
			"info_type", ld.InfoType,
			"reply_error", ld.Error,
			"nodes", len(ld.Nodes),
		)
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), "ledger-data-count") {
			r.acquisition.IncPeerBadData(uint64(msg.PeerID), "ledger-data-count")
		}
		return false
	}
	if r.catchupReplay.headerDiscovery.HandleReply(ld, uint64(msg.PeerID)) {
		return false
	}

	// A reply carrying a request_cookie answers a GetLedger we relayed on
	// another peer's behalf. Route it back to the original requester named
	// by the cookie and do not consume it locally. Mirrors rippled
	// onMessage(TMLedgerData).
	if ld.HasRequestCookie() {
		r.routeRelayedLedgerData(ld, msg.PeerID, msg)
		return false
	}

	var il *inbound.Ledger
	if len(ld.LedgerHash) == 32 {
		var h [32]byte
		copy(h[:], ld.LedgerHash)
		if r.catchupReplay != nil {
			il = r.catchupReplay.registry.findAcquisition(h)
		}
	}

	r.logger.Debug("received ledger data",
		"peer", msg.PeerID,
		"seq", ld.LedgerSeq,
		"nodes", len(ld.Nodes),
		"itype", ld.InfoType,
		"has_inbound", il != nil,
	)

	// liTS_CANDIDATE response — feeds the engine via the tx-set path
	// (consensus-time only).
	if ld.InfoType == message.LedgerInfoTsCandidate {
		r.txSetAcquirer.HandleData(ld, uint64(msg.PeerID))
		return false
	}

	if il != nil {
		if consumed, transferred := r.catchupReplay.handleInboundLedgerDataOwned(il, ld, uint64(msg.PeerID), msg); consumed {
			return transferred
		}
	}
	return false
}

func (c *catchupReplayCoordinator) handleInboundLedgerDataOwned(
	il *inbound.Ledger,
	ld *message.LedgerData,
	peerID uint64,
	owner *peermanagement.InboundMessage,
) (bool, bool) {
	if c.stoppedForShutdown() {
		return false, false
	}
	if il == nil {
		return false, false
	}
	if lane := c.currentAcquisitionWork(); lane != nil {
		switch ld.InfoType {
		case message.LedgerInfoBase, message.LedgerInfoAsNode, message.LedgerInfoTxNode:
			if lane.submit(il, acquisitionWorkEvent{
				kind: acquisitionWorkData, data: ld, owner: owner, peerID: peerID,
			}) {
				return true, owner != nil
			}
			c.logger.Warn("inbound ledger reply deferred: acquisition worker saturated",
				"peer", peerID, "seq", il.Seq(), "info_type", ld.InfoType)
			return true, false
		}
	}

	switch ld.InfoType {
	case message.LedgerInfoBase:
		useful, remove, complete, err := applyAcquisitionData(c.lifecycleContext(), il, ld)
		if err != nil {
			c.logger.Warn("inbound ledger: GotBase failed", "error", err)
			if errors.Is(err, inbound.ErrPersistence) {
				c.discardFailedInboundAcquisition(il, err, standardReplayFailurePersistence)
			} else if errors.Is(err, inbound.ErrHeaderRejected) {
				c.failInboundAcquisitionWithSnapshot(il, il.Snapshot(), err)
			} else if remove {
				c.discardFailedInboundAcquisitionWithSnapshot(il, il.Snapshot(), err)
			}
			return true, false
		}
		c.recovery.promoteResolvedFrozenPivot(il, peerID)

		if complete {
			c.completeInboundLedger(il)
			return true, false
		}

		if il.State() == inbound.StateWantBase {
			if useful > 0 {
				c.requestAcquisitionBase(il)
			}
			return true, false
		}

		// Re-request the missing state and transaction nodes from the peer
		// that answered, mirroring rippled trigger(peer) on a reply.
		c.requestMissingAcquisitionNodes(il, peerID)
		return true, false

	case message.LedgerInfoAsNode, message.LedgerInfoTxNode:
		if c.submitAcquisitionWork(il, acquisitionWorkEvent{
			kind: acquisitionWorkData, data: ld, owner: owner, peerID: peerID,
		}) {
			return true, owner != nil
		}
		return true, false
	}

	return false, false
}

// requestMissingAcquisitionNodes asks for the acquisition's outstanding nodes,
// finishing account state before requesting the transaction tree.
// When target is non-zero (the reply path) the re-request goes to just that
// peer — the one that answered — mirroring rippled's trigger(peer) on a reply;
// when target is zero (the no-progress timeout path) it fans out to every peer
// in the (possibly broadened) set, mirroring trigger(nullptr). Each call is a
// no-op for a tree already complete.
//
// Once the acquisition has timed out at least once we mark the requests
// indirect (query_type=qtINDIRECT) so peers relay them on our behalf,
// mirroring rippled's InboundLedger::trigger timeouts_ != 0 gate.
func (c *catchupReplayCoordinator) requestMissingAcquisitionNodes(il *inbound.Ledger, target uint64) {
	if target != 0 {
		requests, complete, err := il.CollectMissingReplyRequestsContext(context.Background(), []uint64{target})
		if c.failInvalidMapAcquisition(il, err) {
			return
		}
		if err != nil && !errors.Is(err, shamap.ErrAcquisitionMemory) && !errors.Is(err, shamap.ErrTraversalBudget) {
			c.logger.Warn("inbound ledger: failed to collect missing nodes", "error", err)
			return
		}
		if complete {
			c.completeInboundLedger(il)
			return
		}
		released := 0
		for _, request := range requests {
			if c.sendMissingReplyRequest(il, request) {
				released++
			}
		}
		c.retryMissingAcquisitionNodes(il, missingNodeRetry{}, released)
		return
	}

	stateIDs, txIDs, complete, err := il.CollectMissingRequestContext(context.Background(), false)
	if c.failInvalidMapAcquisition(il, err) {
		return
	}
	if err != nil && !errors.Is(err, shamap.ErrAcquisitionMemory) && !errors.Is(err, shamap.ErrTraversalBudget) {
		c.logger.Warn("inbound ledger: failed to collect missing nodes", "error", err)
		return
	}
	if complete {
		c.completeInboundLedger(il)
		return
	}
	if len(stateIDs) == 0 && len(txIDs) == 0 {
		return
	}
	peers := il.Peers()
	retry := c.sendMissingAcquisitionNodes(il, peers, stateIDs, txIDs, 0)
	c.retryMissingAcquisitionNodes(il, retry, 0)
}

// failInvalidMapAcquisition fails an acquisition whose map turned out to hold
// an inner node at leaf depth, reporting whether it did. Such a root hash names
// a tree no peer can supply, so waiting for a timeout is futile.
func (c *catchupReplayCoordinator) failInvalidMapAcquisition(il *inbound.Ledger, err error) bool {
	if !errors.Is(err, shamap.ErrMapInvalid) {
		return false
	}
	c.failInboundAcquisitionWithSnapshot(il, il.Snapshot(), err)
	return true
}

func (c *catchupReplayCoordinator) requestMissingAcquisitionNodesFromAddedPeer(il *inbound.Ledger, peerID uint64) {
	requests, complete, err := il.CollectMissingAddedRequestsContext(context.Background(), []uint64{peerID})
	if c.failInvalidMapAcquisition(il, err) {
		return
	}
	if err != nil && !errors.Is(err, shamap.ErrAcquisitionMemory) && !errors.Is(err, shamap.ErrTraversalBudget) {
		c.logger.Warn("inbound ledger: failed to collect missing nodes for added peer", "error", err)
		return
	}
	if complete {
		c.completeInboundLedger(il)
		return
	}
	released := 0
	for _, request := range requests {
		if c.sendMissingReplyRequest(il, request) {
			released++
		}
	}
	c.retryMissingAcquisitionNodes(il, missingNodeRetry{}, released)
}

func (c *catchupReplayCoordinator) handleMissingNodeSendFailure(
	il *inbound.Ledger,
	peerID uint64,
	transaction bool,
	err error,
) bool {
	hash := il.Hash()
	c.logger.Warn(
		"inbound ledger: failed to request missing nodes",
		"peer", peerID,
		"ledger_seq", il.Seq(),
		"ledger_hash", fmt.Sprintf("%x", hash[:8]),
		"transaction", transaction,
		"error", err,
	)
	if !isAcquisitionDisconnectError(err) {
		return false
	}
	il.RemovePeer(peerID)
	c.onPeerDisconnect(peermanagement.PeerID(peerID))
	return true
}

func (c *catchupReplayCoordinator) retryMissingAcquisitionNodes(
	il *inbound.Ledger,
	retry missingNodeRetry,
	released int,
) {
	if len(retry.stateIDs) == 0 && len(retry.txIDs) == 0 && released == 0 {
		return
	}

	peers := il.Peers()
	replacements := released
	if len(retry.stateIDs) > 0 || len(retry.txIDs) > 0 {
		replacements++
	}
	replacements = min(max(replacements, 1), acquisitionMaxUsefulPeers)
	added := make([]uint64, 0, replacements)
	for _, peerID := range c.acquisition.SelectLedgerPeers(il.Hash(), il.Seq(), peers, replacements) {
		if il.AddPeer(peerID) {
			added = append(added, peerID)
		}
	}
	candidates := acquisitionRequestCandidates(added, il.Peers())
	if len(candidates) > acquisitionMaxUsefulPeers {
		candidates = candidates[:acquisitionMaxUsefulPeers]
	}
	if len(candidates) == 0 {
		if len(retry.stateIDs) > 0 || len(retry.txIDs) > 0 {
			il.ReleaseUnreservedMissingNodes()
		}
		return
	}

	queued := c.submitAcquisitionWork(il, acquisitionWorkEvent{
		kind:       acquisitionWorkRetarget,
		peers:      candidates,
		stateIDs:   append([][]byte(nil), retry.stateIDs...),
		txIDs:      append([][]byte(nil), retry.txIDs...),
		queryDepth: retry.queryDepth,
		collect:    released > 0,
	})
	if !queued {
		if len(retry.stateIDs) > 0 || len(retry.txIDs) > 0 {
			il.ReleaseUnreservedMissingNodes()
		}
		hash := il.Hash()
		c.logger.Warn(
			"inbound ledger: missing-node retarget deferred; acquisition worker saturated",
			"ledger_seq", il.Seq(),
			"ledger_hash", fmt.Sprintf("%x", hash[:8]),
		)
	}
}

// escalateAcquisition runs one no-progress escalation rung for a stalled
// acquisition, mirroring rippled InboundLedger::onTimer's !wasProgress branch:
// try to complete locally from the fetch-pack cache, broaden the source-peer
// set, re-request the missing nodes (timer-driven, so a silent peer cannot
// stall it), arm a one-shot fetch-pack, and once aggressive ask the peer set
// for the missing nodes by content hash.
func (c *catchupReplayCoordinator) escalateAcquisition(il *inbound.Ledger) bool {
	if il.State() == inbound.StateWantBase {
		c.broadenAcquisitionPeers(il)
		c.requestAcquisitionBase(il)
		return false
	}
	fetch := func(h [32]byte) ([]byte, bool) { return c.fetchPacks.get(h, time.Now()) }
	if c.currentAcquisitionWork() != nil {
		existingPeers := il.Peers()
		addedPeers := c.broadenAcquisitionPeers(il)
		c.tryFetchPackEscalation(il)
		queued := c.submitAcquisitionWork(il, acquisitionWorkEvent{
			kind: acquisitionWorkTimer, fetch: fetch, peers: existingPeers, added: addedPeers,
		})
		if !queued {
			c.logger.Warn("inbound ledger: timeout traversal deferred; acquisition worker saturated", "seq", il.Seq())
		}
		return queued
	}
	if il.CheckLocal(fetch) && il.IsComplete() {
		c.completeInboundLedger(il)
		return false
	}
	c.requestMissingAcquisitionNodes(il, 0)
	for _, peerID := range c.broadenAcquisitionPeers(il) {
		c.requestMissingAcquisitionNodesFromAddedPeer(il, peerID)
	}
	c.tryFetchPackEscalation(il)
	c.requestAcquisitionNodesByHash(il)
	return false
}

func (c *catchupReplayCoordinator) requestAcquisitionBase(il *inbound.Ledger) {
	requested := false
	for _, peerID := range il.Peers() {
		if c.admission.requestLedgerBaseFromPeer(il, peerID, "failed to retry ledger base request", c.onPeerDisconnect) {
			requested = true
		}
	}
	if requested {
		return
	}
	peerID, ok := c.admission.resolveAcquisitionPeer(il.Seq(), il.Hash(), 0)
	if !ok {
		return
	}
	c.admission.requestLedgerBase(il, peerID, "failed to retry ledger base request")
}

const acquisitionPeerBroaden = 3

// broadenAcquisitionPeers adds up to acquisitionPeerBroaden fresh peers to a
// stalled acquisition's source set. Known holders rank ahead of fallbacks.
func (c *catchupReplayCoordinator) broadenAcquisitionPeers(il *inbound.Ledger) []uint64 {
	peers := il.Peers()
	limit := acquisitionPeerBroaden
	if len(peers) == 0 {
		limit = acquisitionPeerStart
	}
	var added []uint64
	for _, peerID := range c.acquisition.SelectLedgerPeers(il.Hash(), il.Seq(), peers, limit) {
		if il.AddPeer(peerID) {
			added = append(added, peerID)
		}
	}
	return added
}

func inboundAcquisitionTimerFailure(il *inbound.Ledger) error {
	if il == nil {
		return errors.New("inbound ledger acquisition timer expired")
	}
	return fmt.Errorf("inbound ledger acquisition timer expired after %d timeouts", il.Timeouts())
}

func inboundAcquisitionFailureCause(cause error) error {
	if cause != nil {
		return cause
	}
	return errors.New("inbound ledger acquisition failed")
}

func (c *catchupReplayCoordinator) removeInboundAcquisitionWithSession(
	il *inbound.Ledger,
	snapshot inbound.Snapshot,
	discard bool,
) (standardReplayRetirement, bool, bool) {
	if il == nil {
		return standardReplayRetirement{}, false, false
	}
	c.lockCommit()
	owned := c.replay.ownsFrozenPivotAcquisitionLocked(il)
	removed := false
	if discard {
		removed = c.registry.DiscardExpected(il)
	} else {
		removed = c.registry.RemoveExpectedWithSnapshot(il, snapshot, false)
	}
	if removed {
		c.registry.restoreReplayFallbackLocked(il)
	}
	retirement := standardReplayRetirement{}
	if removed && owned {
		retirement = c.replay.cancelLocked("pivot_acquisition_failed")
		c.recovery.consensus.clearStepLocked(il.Hash())
	}
	c.unlockCommit()
	return retirement, owned, removed
}

func (c *catchupReplayCoordinator) failInboundAcquisitionWithSnapshot(
	il *inbound.Ledger,
	snapshot inbound.Snapshot,
	cause error,
	failureClass ...standardReplayFailureClass,
) {
	if il == nil {
		return
	}
	hash := il.Hash()
	reason := il.Reason()
	retirement, _, removed := c.removeInboundAcquisitionWithSession(il, snapshot, false)
	if !removed {
		return
	}
	if c.recovery.failReplacement(il, cause) {
		c.replay.retire(retirement)
		c.retireAcquisitionStore(c.lifecycleContext(), il)
		return
	}
	c.recovery.recordReplayAcquisitionFailure(il, inboundAcquisitionFailureCause(cause))
	c.replay.retire(retirement)
	c.retireAcquisitionStore(c.lifecycleContext(), il)
	c.logger.Warn("inbound ledger acquisition failed",
		"seq", il.Seq(),
		"hash", fmt.Sprintf("%x", hash[:8]),
		"timeouts", il.Timeouts(),
	)
	class := standardReplayFailureInvalidData
	if len(failureClass) > 0 {
		class = failureClass[0]
	}
	if reason == inbound.ReasonConsensus && il.TransactionOnly() && c.replay.failEntry(il, class) {
		return
	}
	if reason == inbound.ReasonConsensus {
		c.admission.markFailedCatchupAcquisition(hash)
		c.failConsensusRecoveryStep(hash)
	}
	if reason == inbound.ReasonConsensus && c.engine != nil {
		c.engine.OnLedgerAcquireFailed(consensus.LedgerID(hash))
	}
	if reason == inbound.ReasonConsensus {
		c.armConsensusCatchup()
	}
}

func (c *catchupReplayCoordinator) discardFailedInboundAcquisition(
	il *inbound.Ledger,
	cause error,
	failureClass ...standardReplayFailureClass,
) {
	if il == nil {
		return
	}
	if cause == nil {
		cause = errors.New("transient parent-state acquisition failure")
	}
	retirement, pivotRetired, removed := c.removeInboundAcquisitionWithSession(il, inbound.Snapshot{}, true)
	if !removed {
		return
	}
	c.recovery.recordReplayAcquisitionFailure(il, inboundAcquisitionFailureCause(cause))
	c.recovery.failReplacement(il, cause)
	c.finishDiscardedInboundAcquisitionOwned(il, retirement, pivotRetired, failureClass...)
}

func (c *catchupReplayCoordinator) discardFailedInboundAcquisitionWithSnapshot(
	il *inbound.Ledger,
	snapshot inbound.Snapshot,
	cause error,
	failureClass ...standardReplayFailureClass,
) {
	if il == nil {
		return
	}
	retirement, pivotRetired, removed := c.removeInboundAcquisitionWithSession(il, snapshot, false)
	if !removed {
		return
	}
	c.recovery.recordReplayAcquisitionFailure(il, inboundAcquisitionFailureCause(cause))
	c.recovery.failReplacement(il, cause)
	c.finishDiscardedInboundAcquisitionOwned(il, retirement, pivotRetired, failureClass...)
}

func (c *catchupReplayCoordinator) finishDiscardedInboundAcquisitionOwned(
	il *inbound.Ledger,
	retirement standardReplayRetirement,
	pivotRetired bool,
	failureClass ...standardReplayFailureClass,
) {
	c.replay.retire(retirement)
	c.retireAcquisitionStore(c.lifecycleContext(), il)
	if il.Reason() != inbound.ReasonConsensus {
		return
	}
	if il.TransactionOnly() {
		class := standardReplayFailureInvalidData
		if len(failureClass) > 0 {
			class = failureClass[0]
		}
		c.replay.failEntry(il, class)
		return
	}
	if pivotRetired {
		c.failConsensusRecoveryStep(il.Hash())
		c.armConsensusCatchup()
	}
}

// inboundByHashBatch bounds how many missing-node content hashes a single
// by-hash escalation requests per tree. By-hash is a targeted divergent-path
// fallback, not a bulk-transfer path, so the set is kept small — matching
// rippled's getNeededHashes cap of 4 per tree (InboundLedger::neededStateHashes/
// neededTxHashes).
const inboundByHashBatch = 4

// requestAcquisitionNodesByHash performs the by-hash escalation rung: once the
// acquisition has gone aggressive it asks the peer set for the missing
// state/tx nodes by content hash (TMGetObjectByHash), the unambiguous fallback
// for a node on a divergent path that path-based requests cannot place. Replies
// are served from peers' node stores and routed back through the fetch-pack
// cache + CheckLocal placement.
func (c *catchupReplayCoordinator) requestAcquisitionNodesByHash(il *inbound.Ledger) {
	state, tx := il.TakeByHashRequest(inboundByHashBatch)
	if len(state) == 0 && len(tx) == 0 {
		return
	}
	peers := il.Peers()
	hash := il.Hash()
	seq := il.Seq()
	c.sendNodesByHash(peers, hash, seq, state, message.ObjectTypeStateNode)
	c.sendNodesByHash(peers, hash, seq, tx, message.ObjectTypeTransactionNode)
}

// sendNodesByHash issues a TMGetObjectByHash query for the given node content
// hashes to every peer in the set.
func (c *catchupReplayCoordinator) sendNodesByHash(peers []uint64, ledgerHash [32]byte, seq uint32, hashes [][32]byte, objType message.ObjectType) {
	if len(hashes) == 0 || len(peers) == 0 {
		return
	}
	for _, peerID := range peers {
		if err := c.sendObjectQueries(peerID, ledgerHash, seq, hashes, objType); err != nil {
			c.logger.Debug("inbound ledger: by-hash request send failed", "peer", peerID, "error", err)
		}
	}
	c.logger.Info("inbound ledger: requesting nodes by hash",
		"seq", seq,
		"hash", fmt.Sprintf("%x", ledgerHash[:4]),
		"count", len(hashes),
		"obj_type", objType,
		"peers", len(peers),
	)
}

func (c *catchupReplayCoordinator) sendObjectQueries(peer uint64, ledger [32]byte, seq uint32, hashes [][32]byte, kind message.ObjectType) error {
	for len(hashes) > 0 {
		n := min(len(hashes), maxByHashReplyObjects)
		group := hashes[:n]
		frame, err := encodeNodesByHash(ledger, seq, group, kind)
		if err != nil {
			return err
		}
		if err := c.objectRequests.send(peer, kind, group, func() error { return c.acquisition.SendPriorityToPeer(peer, frame) }); err != nil {
			return err
		}
		hashes = hashes[n:]
	}
	return nil
}

func encodeNodesByHash(ledgerHash [32]byte, seq uint32, hashes [][32]byte, objType message.ObjectType) ([]byte, error) {
	objs := make([]message.IndexedObject, 0, len(hashes))
	for i := range hashes {
		h := hashes[i]
		objs = append(objs, message.IndexedObject{Hash: h[:], LedgerSeq: seq})
	}
	req := &message.GetObjectByHash{
		ObjType:    objType,
		Query:      true,
		LedgerHash: ledgerHash[:],
		Objects:    objs,
	}
	return message.EncodeFrame(req)
}

// completeInboundLedger finalizes an InboundLedger acquisition and adopts the
// ledger. A ReasonGeneric acquisition (RPC-driven, ledger_request) is persisted
// for querying but does not flip operating mode or notify consensus, so an
// arbitrary historical fetch can't disturb the active chain.
func (c *catchupReplayCoordinator) completeInboundLedger(il *inbound.Ledger) {
	c.completeInboundLedgerReady(il)
}

// publishInboundLedger runs only after worker-side persistence and verification.
// The result owns its generation pin through publication and consensus handoff.
func (c *catchupReplayCoordinator) publishInboundLedger(result *acquisitionCompletionResult) {
	il := result.ledger
	if il.IsRetired() || c.stoppedForShutdown() {
		return
	}
	if il.Reason() == inbound.ReasonHistory && !c.historySequenceAllowed(il.Seq()) {
		c.discardHistoryAcquisition(il, "outside_history_window")
		return
	}
	h, txMap := &result.header, result.txMap
	var err error
	svc := c.ledgers
	peerID := il.PeerID()

	// A forward child fetched from a standard rippled peer contains only its
	// header and transaction SHAMap. Rebuild the state from the locally-held
	// parent, verify the derived roots against the peer header, then feed the
	// same adoption path as the optional replay-delta protocol.
	if il.TransactionOnly() {
		c.acquisitionMu.Lock()
		if !result.legacy && !c.replay.ownsEntryLocked(h.Hash) {
			// Pipeline ownership changed while the worker verified the tx map.
			// Leave the acquisition registered so its next completion prepares
			// the legacy replay off-router instead of falling through inline.
			c.acquisitionMu.Unlock()
			return
		}
		if il.IsRetired() || !c.registry.RemoveExpectedWithSnapshot(il, il.Snapshot(), true) {
			c.acquisitionMu.Unlock()
			c.retireAcquisitionStore(c.lifecycleContext(), il)
			return
		}
		handled, startDrain, retainAcquisition := c.replay.completeEntryLocked(il, h, txMap, peerID)
		c.acquisitionMu.Unlock()
		// The tracker handoff transfers the verified transaction map to the
		// replay pipeline, regardless of whether the entry was already in its
		// prepared window. Retire the acquisition scope after releasing the
		// coordinator lock so its request and SHAMap charges cannot plateau.
		if handled {
			if !retainAcquisition {
				c.retireAcquisitionStore(c.lifecycleContext(), il)
			}
			c.replay.refill(peerID)
			if startDrain {
				c.replay.startDrain()
			}
			return
		}
		c.replay.finishLegacyTransactionReplay(result, peerID)
		c.acquisitionMu.Lock()
		legacyMemoryWait := c.replay.retainsStandardReplayLegacyLocked(il)
		c.acquisitionMu.Unlock()
		if !legacyMemoryWait {
			c.retireAcquisitionStore(c.lifecycleContext(), il)
		}
		return
	}
	if c.recovery.completeReplacement(il, h, result.prepared) {
		return
	}
	var handoff standardReplayPivotHandoff
	pivotHandoff := false
	c.replayCommitMu.Lock()
	if il.IsRetired() || c.stoppedForShutdown() {
		c.replayCommitMu.Unlock()
		return
	}
	c.acquisitionMu.Lock()
	if il.Reason() == inbound.ReasonConsensus {
		handoff, pivotHandoff = c.replay.claimHandoffLocked(il)
	}
	removed := c.registry.RemoveExpectedWithSnapshot(il, il.Snapshot(), true)
	if removed {
		c.registry.restoreReplayFallbackLocked(il)
	}
	if !removed && pivotHandoff {
		c.replay.clearHandoffLocked(handoff)
	}
	recoveryTarget := c.recovery.consensus.targetHash == h.Hash
	c.acquisitionMu.Unlock()
	if !removed {
		c.replayCommitMu.Unlock()
		c.retireAcquisitionStore(c.lifecycleContext(), il)
		return
	}
	// The service takes detached snapshots, not ownership of the inbound
	// request window. Release that accounting even on a publication failure.
	defer il.ReleaseAcquisitionMemory()

	// A history backfill installs validated sequence history below the closed tip,
	// then advances the backward walk to its parent. It never touches operating
	// mode or the consensus engine.
	if il.Reason() == inbound.ReasonHistory {
		c.replayCommitMu.Unlock()
		if err = svc.IngestHistoricalPreparedLedger(c.lifecycleContext(), result.prepared); err != nil {
			c.logger.Warn("inbound ledger: history backfill ingest failed",
				"error", err, "seq", h.LedgerIndex)
			return
		}
		if recoveryTarget {
			c.completeStoredConsensusRecovery(h.LedgerIndex, h.Hash, h.ParentHash, false)
		} else {
			c.historyBackfill.Complete(h.LedgerIndex, h.Hash, h.ParentHash, peerID)
		}
		return
	}

	// The acquisition fetches the header, state map, and transaction map; txMap
	// is nil only when the ledger has no transactions (empty tx tree), in which
	// case the service installs the genesis-shaped empty tx map.
	//
	// Generic acquisitions are queryable by hash but never mutate the service's
	// canonical frontier or feed consensus.
	if il.Reason() == inbound.ReasonGeneric {
		c.replayCommitMu.Unlock()
		if err = svc.StorePreparedLedger(c.lifecycleContext(), result.prepared); err != nil {
			c.logger.Warn("inbound ledger: generic store failed", "error", err, "seq", h.LedgerIndex)
			return
		}
		c.logger.Info("acquired ledger (generic) with full state from peer",
			"seq", h.LedgerIndex,
			"hash", fmt.Sprintf("%x", h.Hash[:8]),
		)
		if recoveryTarget {
			c.completeStoredConsensusRecovery(h.LedgerIndex, h.Hash, h.ParentHash, false)
		}
		return
	}

	initialCandidate, err := svc.BootstrapPreparedLedger(c.lifecycleContext(), result.prepared)
	c.replayCommitMu.Unlock()
	if err != nil {
		c.logger.Warn("inbound ledger: failed to store consensus ledger", "error", err, "seq", h.LedgerIndex)
		c.recovery.recordReplayAcquisitionFailure(il, fmt.Errorf("store consensus ledger: %w", err))
		frozenPivot := c.recovery.failFrozenPivotHandoff(handoff)
		c.retireAcquisitionStore(c.lifecycleContext(), il)
		if frozenPivot {
			c.armConsensusCatchup()
		}
		return
	}

	c.logger.Info("acquired ledger with full state from peer",
		"seq", h.LedgerIndex,
		"hash", fmt.Sprintf("%x", h.Hash[:8]),
		"account_hash", fmt.Sprintf("%x", h.AccountHash[:8]),
		"initial_candidate", initialCandidate,
	)
	if pivotHandoff {
		c.recovery.completeFrozenPivotAcquisitionOwned(h, initialCandidate, handoff)
		return
	}
	c.completeStoredConsensusRecovery(h.LedgerIndex, h.Hash, h.ParentHash, initialCandidate)
}

func (r *Router) FetchInfo() map[string]any {
	return r.catchupReplay.FetchInfo()
}

func (r *Router) FastSyncMetrics() FastSyncMetrics {
	return r.catchupReplay.FastSyncMetrics()
}

func (r *Router) ClearFetchInfo() {
	r.catchupReplay.ClearFetchInfo()
}

func (r *Router) RequestLedger(hash [32]byte, seq uint32) (acquiring map[string]any, started, reference bool) {
	return r.catchupReplay.RequestLedger(hash, seq)
}
