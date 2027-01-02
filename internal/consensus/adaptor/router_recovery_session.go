package adaptor

import (
	"context"
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
)

type frozenPivotRetargetReason string

const frozenPivotRetargetStalled frozenPivotRetargetReason = "replay_stalled"

type frozenPivotPendingIntent struct {
	seq    uint32
	hash   [32]byte
	peerID uint64
}

func (r *acquisitionRecovery) rememberFrozenPivotPendingLocked(seq uint32, hash [32]byte, peerID uint64) {
	if seq < r.pendingFrozenPivot.seq {
		return
	}
	if r.pendingFrozenPivot.seq == seq && r.pendingFrozenPivot.hash == hash {
		if r.pendingFrozenPivot.peerID == 0 && peerID != 0 {
			r.pendingFrozenPivot.peerID = peerID
		}
		return
	}
	r.pendingFrozenPivot = frozenPivotPendingIntent{seq: seq, hash: hash, peerID: peerID}
}

func (r *acquisitionRecovery) clearFrozenPivotPendingLocked(seq uint32, hash [32]byte) {
	if r.pendingFrozenPivot.seq == seq && r.pendingFrozenPivot.hash == hash {
		r.pendingFrozenPivot = frozenPivotPendingIntent{}
	}
}

func (r *acquisitionRecovery) retryPendingFrozenPivot() bool {
	r.acquisitionMu.Lock()
	intent := r.pendingFrozenPivot
	r.acquisitionMu.Unlock()
	if intent.seq == 0 || intent.hash == ([32]byte{}) {
		return false
	}
	if target := r.host.credibleCatchupFrontier(); target.source != catchupSourcePeer &&
		target.seq != 0 &&
		(target.seq != intent.seq || target.hash != intent.hash) {
		if target.peerID == 0 {
			target.peerID = intent.peerID
		}
		r.acquisitionMu.Lock()
		if r.pendingFrozenPivot == intent {
			r.pendingFrozenPivot = frozenPivotPendingIntent{
				seq:    target.seq,
				hash:   target.hash,
				peerID: target.peerID,
			}
			intent = r.pendingFrozenPivot
		} else {
			intent = r.pendingFrozenPivot
		}
		r.acquisitionMu.Unlock()
	}
	return r.beginFrozenPivotRecovery(intent.seq, intent.hash, intent.peerID)
}

func (r *acquisitionRecovery) knownFrozenPivotCandidate(targetSeq uint32, targetHash [32]byte) (*inbound.Ledger, bool) {
	if !r.view.TrustsTarget(targetSeq, targetHash) {
		return nil, false
	}
	if r.ledgers == nil {
		return nil, false
	}
	closedSeq := r.ledgers.GetClosedLedgerIndex()
	var best *inbound.Ledger
	missingAncestry := false
	for _, candidate := range r.registry.Active() {
		if candidate.TransactionOnly() || candidate.Reason() != inbound.ReasonConsensus ||
			candidate.Seq() <= closedSeq || candidate.Seq() >= targetSeq {
			continue
		}
		if !r.view.AcquiredChainReaches(candidate.Seq(), candidate.Hash(), targetSeq, targetHash) {
			missingAncestry = true
			continue
		}
		if best == nil || candidate.Seq() > best.Seq() {
			best = candidate
		}
	}
	return best, missingAncestry
}

func (r *acquisitionRecovery) beginFrozenPivotRecovery(seq uint32, hash [32]byte, peerID uint64) bool {
	if r.stoppedForShutdown() || seq == 0 || hash == ([32]byte{}) {
		return false
	}
	if r.deferFrozenPivotForReplayFault(seq, hash) {
		return false
	}
	if r.retireLocallySatisfiedFrozenPivot("local_frontier") {
		return false
	}
	if r.host.localForwardReplayOwnsRecovery(seq, hash) {
		// A growing gap while our verifier is busy is not peer failure.
		// Keep the next-ledger owner instead of starting a competing full
		// state walk. Completion/failure releases ownership normally.
		return true
	}

	r.acquisitionMu.Lock()
	if r.replay.phase.isActive() {
		r.acquisitionMu.Unlock()
		return r.continueFrozenPivotRecovery(seq, hash, peerID)
	}
	r.acquisitionMu.Unlock()
	if r.locallySatisfiesLedger(seq, hash) {
		r.acquisitionMu.Lock()
		r.clearFrozenPivotPendingLocked(seq, hash)
		r.acquisitionMu.Unlock()
		return false
	}
	survivor, missingAncestry := r.knownFrozenPivotCandidate(seq, hash)

	var baseRoot [32]byte
	var baseRelease func()
	baseCtx, cancelBase := context.WithTimeout(r.lifecycleContext(), time.Second)
	defer cancelBase()
	if svc := r.ledgers; r.adaptor != nil && svc != nil {
		root, release, ok, err := svc.AcquireValidatedStateBase(baseCtx)
		if err != nil {
			r.logger.Warn("checkpoint-relative pivot discovery unavailable", "error", err)
		} else if ok {
			baseRoot = root
			baseRelease = release
		}
	}
	if survivor == nil && missingAncestry && r.adaptor != nil {
		if svc := r.ledgers; svc != nil {
			if base := svc.GetValidatedLedger(); base != nil {
				if target := r.view.Target(); target.seq == seq && target.hash == hash && target.source != catchupSourcePeer {
					r.headerDiscovery.Start(base.Sequence(), base.Hash(), target, peerID)
				}
			}
		}
	}
	if r.locallySatisfiesLedger(seq, hash) {
		r.acquisitionMu.Lock()
		r.clearFrozenPivotPendingLocked(seq, hash)
		r.acquisitionMu.Unlock()
		if baseRelease != nil {
			baseRelease()
		}
		return false
	}

	r.acquisitionMu.Lock()
	if r.stoppedForShutdown() {
		r.acquisitionMu.Unlock()
		if baseRelease != nil {
			baseRelease()
		}
		return false
	}
	if r.replay.phase.isActive() {
		r.acquisitionMu.Unlock()
		if baseRelease != nil {
			baseRelease()
		}
		return r.continueFrozenPivotRecovery(seq, hash, peerID)
	}
	pivotSeq, pivotHash, pivotPeerID := seq, hash, peerID
	var il *inbound.Ledger
	if survivor != nil && r.registry.Find(survivor.Hash()) == survivor {
		if r.view.TrustsTarget(seq, hash) {
			pivotSeq, pivotHash, pivotPeerID = survivor.Seq(), survivor.Hash(), survivor.PeerID()
			admission := r.admission.admitFullStateLocked(pivotSeq, pivotHash, pivotPeerID, fullStateAdmissionCatchup)
			if admission.outcome == fullStateAdmissionJoined && admission.acquisition == survivor {
				il = survivor
			}
		}
	} else {
		admission := r.admission.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionCatchup)
		if admission.outcome != fullStateAdmissionStarted && admission.outcome != fullStateAdmissionJoined {
			if admission.outcome == fullStateAdmissionDeferred {
				r.rememberFrozenPivotPendingLocked(seq, hash, peerID)
			}
			r.unlockAcquisition()
			if baseRelease != nil {
				baseRelease()
			}
			return false
		}
		il = admission.acquisition
	}
	if il == nil || il.TransactionOnly() {
		r.unlockAcquisition()
		if baseRelease != nil {
			baseRelease()
		}
		return false
	}
	r.replay.beginLocked(syncAcquiringPivot, pivotSeq, pivotHash)
	r.replay.targetSeq, r.replay.targetHash = seq, hash
	r.replay.placePivotLocked(il)
	r.replay.baseRelease = baseRelease
	if r.consensus.targetHash != ([32]byte{}) {
		r.consensus.stepHash = pivotHash
	}
	if baseRoot != ([32]byte{}) {
		if err := il.SetVerifiedStateBaseContext(baseCtx, baseRoot); err != nil {
			r.logger.Warn("checkpoint-relative pivot discovery unavailable", "error", err)
			r.replay.releaseBaseLocked()
		} else {
			r.replay.baseLedger = il
		}
	}
	r.clearFrozenPivotPendingLocked(seq, hash)
	r.unlockAcquisition()
	if pivotSeq < seq {
		r.replay.refill(pivotPeerID)
	}
	return true
}

// promoteResolvedFrozenPivot applies the sequence that a hash-only consensus
// acquisition got from its header and makes it the frozen pivot of a fast load.
func (r *acquisitionRecovery) promoteResolvedFrozenPivot(il *inbound.Ledger, peerID uint64) bool {
	if il == nil || !il.SequenceInitiallyUnknown() || il.Reason() != inbound.ReasonConsensus || il.Seq() == 0 {
		return false
	}
	r.view.RecordHeaderSeq(il.Seq(), il.Hash(), r.localSeqHashAnchor())
	if r.replay.releaseMisplaced(il) || il.TransactionOnly() {
		return false
	}
	r.acquisitionMu.Lock()
	pivot := r.replay.placePivotLocked(il)
	r.acquisitionMu.Unlock()
	if pivot {
		return r.continueFrozenPivotRecovery(il.Seq(), il.Hash(), peerID)
	}
	svc := r.ledgers
	if svc == nil || !svc.IsFastLoadProvisional() || il.Seq() <= svc.GetClosedLedgerIndex() ||
		r.registry.Find(il.Hash()) != il {
		return false
	}

	r.acquisitionMu.Lock()
	active := r.replay.phase.isActive()
	eligible := r.consensus.targetHash == il.Hash() || r.consensus.stepHash == il.Hash()
	r.acquisitionMu.Unlock()
	if active {
		return r.continueFrozenPivotRecovery(il.Seq(), il.Hash(), peerID)
	}
	if !eligible || !r.beginFrozenPivotRecovery(il.Seq(), il.Hash(), peerID) {
		return false
	}
	hash := il.Hash()
	r.logger.Info("promoted resolved hash-only acquisition to frozen recovery pivot",
		"seq", il.Seq(),
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
	)
	return true
}

func (r *acquisitionRecovery) continueFrozenPivotRecovery(seq uint32, hash [32]byte, peerID uint64) bool {
	if seq == 0 || hash == ([32]byte{}) {
		return false
	}
	if r.retireLocallySatisfiedFrozenPivot("local_frontier") {
		return false
	}

	trustedReplacement := r.view.TrustsTarget(seq, hash)

	r.acquisitionMu.Lock()
	if !r.replay.phase.isActive() {
		r.acquisitionMu.Unlock()
		return false
	}
	if hash == r.replay.pivotHash {
		seq = r.replay.pivotSeq
	}

	conflict := (seq == r.replay.pivotSeq && hash != r.replay.pivotHash) ||
		(seq == r.replay.anchorSeq && hash != r.replay.anchorHash) ||
		(seq == r.replay.targetSeq && hash != r.replay.targetHash)
	if entry := r.replay.entries[seq]; entry != nil && entry.hash != hash {
		conflict = true
	}
	if conflict {
		identity := r.replay.identityLocked()
		r.acquisitionMu.Unlock()
		r.replay.cancelIfCurrent(identity, "pivot_conflict")
		return false
	}
	if seq > r.replay.targetSeq {
		r.replay.targetSeq = seq
		r.replay.targetHash = hash
		if trustedReplacement && r.consensus.targetHash != ([32]byte{}) {
			r.consensus.targetHash = hash
		}
	}
	r.acquisitionMu.Unlock()

	return r.replay.refill(peerID)
}

func (r *acquisitionRecovery) locallySatisfiesLedger(seq uint32, hash [32]byte) bool {
	if seq == 0 || hash == ([32]byte{}) {
		return false
	}
	svc := r.ledgers
	if svc == nil {
		return false
	}
	if closed := svc.GetClosedLedger(); closed != nil && closed.Sequence() == seq && closed.Hash() == hash {
		return true
	}
	if validated := svc.GetValidatedLedger(); validated != nil {
		if validated.Sequence() > seq || validated.Sequence() == seq && validated.Hash() == hash {
			return true
		}
	}
	// This is a scheduling shortcut, including on the validation router. Do
	// not query SQLite for an unknown hash; acquisition can reuse stored nodes
	// and the detached admission path still checks completeness before install.
	if _, held := svc.GetCachedLedgerByHash(hash); !held {
		return false
	}
	_, _, _, err := r.localReplayReplacementCandidate(seq, hash)
	return err == nil
}

func (r *acquisitionRecovery) consensusHandoffComplete(seq uint32, hash [32]byte) bool {
	if seq == 0 || hash == ([32]byte{}) {
		return false
	}
	svc := r.ledgers
	if svc == nil {
		return false
	}
	if closed := svc.GetClosedLedger(); closed != nil && closed.Sequence() == seq && closed.Hash() == hash {
		return true
	}
	validated := svc.GetValidatedLedger()
	return validated != nil && validated.Sequence() > seq
}

func (r *acquisitionRecovery) retireLocallySatisfiedFrozenPivot(reason string) bool {
	r.acquisitionMu.Lock()
	if r.replay.phase != syncAcquiringPivot || r.replay.pivotHandoff != nil {
		r.acquisitionMu.Unlock()
		return false
	}
	seq := r.replay.pivotSeq
	hash := r.replay.pivotHash
	r.acquisitionMu.Unlock()
	if !r.locallySatisfiesLedger(seq, hash) {
		return false
	}
	return r.retireLocallySatisfiedLedger(seq, hash, reason)
}

func (r *acquisitionRecovery) retireLocallySatisfiedLedger(seq uint32, hash [32]byte, reason string) bool {
	if seq == 0 || hash == ([32]byte{}) {
		return false
	}
	handoffComplete := r.consensusHandoffComplete(seq, hash)

	r.lockCommit()
	r.clearFrozenPivotPendingLocked(seq, hash)
	if r.replay.phase.isActive() && r.replay.pivotHandoff != nil &&
		r.replay.pivotSeq == seq && r.replay.pivotHash == hash {
		r.unlockCommit()
		return false
	}
	retirement := standardReplayRetirement{}
	retiredPipeline := r.replay.phase == syncAcquiringPivot && r.replay.pivotSeq == seq &&
		r.replay.pivotHash == hash
	if retiredPipeline {
		retirement = r.replay.cancelLocked(reason)
	}
	if acquisition := r.registry.Find(hash); acquisition != nil &&
		r.registry.discardInboundAcquisitionLocked(acquisition) {
		retirement.ledgers = append(retirement.ledgers, acquisition)
	}
	retiredReplay := r.registry.deltas.Has(hash)
	if retiredReplay {
		r.registry.deltas.Abandon(hash)
	}
	releasedRecovery := false
	if r.consensus.targetHash == hash {
		if handoffComplete {
			r.consensus = consensusRecovery{}
		} else {
			r.consensus.stepHash = [32]byte{}
		}
		releasedRecovery = true
	} else if r.consensus.stepHash == hash {
		r.consensus.stepHash = [32]byte{}
		releasedRecovery = true
	}
	r.unlockCommit()

	retiredLegacy := len(retirement.ledgers)
	r.replay.retire(retirement)
	if retiredPipeline || retiredLegacy != 0 || retiredReplay {
		r.recoveryLocallySatisfied.Add(1)
	}
	retired := retiredPipeline || retiredLegacy != 0 || retiredReplay || releasedRecovery
	if retired {
		r.logger.Info("retired locally satisfied recovery work",
			"reason", reason,
			"seq", seq,
			"hash", fmt.Sprintf("%x", hash[:8]),
			"pipeline", retiredPipeline,
			"legacy", retiredLegacy,
			"replay", retiredReplay,
		)
	}
	return retired
}

func (r *acquisitionRecovery) completeFrozenPivotAcquisitionOwned(
	h *header.LedgerHeader,
	initialCandidate bool,
	handoff standardReplayPivotHandoff,
) bool {
	if h == nil {
		return false
	}

	r.acquisitionMu.Lock()
	if r.replay.phase != syncAcquiringPivot ||
		r.replay.pivotSeq != h.LedgerIndex || r.replay.pivotHash != h.Hash {
		r.acquisitionMu.Unlock()
		return false
	}
	if !r.replay.matchesHandoffLocked(handoff) {
		r.acquisitionMu.Unlock()
		return false
	}
	r.replay.setPhaseLocked(syncPivotReady)
	r.replay.initialCandidate = initialCandidate
	now := time.Now()
	r.replay.progressSampleAt = now
	r.replay.sampleAnchorSeq = h.LedgerIndex
	r.replay.stalledSamples = 0
	generation := r.replay.generation
	r.replay.clearHandoffLocked(handoff)
	reachedTarget := r.replay.targetSeq == h.LedgerIndex && r.replay.targetHash == h.Hash
	startDrain := r.replay.reserveReadyDrainLocked()
	r.acquisitionMu.Unlock()

	r.logger.Info("verified frozen recovery pivot",
		"seq", h.LedgerIndex,
		"hash", fmt.Sprintf("%x", h.Hash[:8]),
		"initial_candidate", initialCandidate,
	)
	if !reachedTarget {
		_, result := r.adaptor.recheckFullyValidated(h.LedgerIndex, h.Hash)
		r.recordCompletionRecheck(result)
		r.host.recordAcquiredSeqHash(h.LedgerIndex, h.Hash, h.ParentHash)
		if result == validationRecheckAccepted {
			r.host.promoteCompletedLedger(h.LedgerIndex, h.Hash)
		}
	}
	r.acquisitionMu.Lock()
	current := r.replay.phase.canReplay() && r.replay.generation == generation && r.replay.pivotSeq == h.LedgerIndex &&
		r.replay.pivotHash == h.Hash
	if current {
		r.consensus.clearStepLocked(h.Hash)
		if r.consensus.targetHash != ([32]byte{}) {
			r.consensus.anchorSeq = h.LedgerIndex
			r.consensus.anchorHash = h.Hash
		}
	}
	r.acquisitionMu.Unlock()
	if !current {
		return true
	}
	if reachedTarget {
		r.host.completeStoredConsensusRecovery(h.LedgerIndex, h.Hash, h.ParentHash, initialCandidate)
		r.acquisitionMu.Lock()
		current = r.replay.phase.canReplay() && r.replay.generation == generation && r.replay.pivotSeq == h.LedgerIndex &&
			r.replay.pivotHash == h.Hash
		if current && r.replay.targetSeq == h.LedgerIndex && r.replay.targetHash == h.Hash {
			r.replay.completeLocked(r.replay.phase.deactivated())
		}
		r.acquisitionMu.Unlock()
		if !current {
			return true
		}
	}
	r.replay.refill(0)
	if startDrain {
		r.replay.startDrain()
	}
	return true
}

func (r *acquisitionRecovery) rearmFrozenPivotAcquisition(
	generation uint64,
	seq uint32,
	hash [32]byte,
	now time.Time,
) bool {
	if seq == 0 || hash == ([32]byte{}) || r.adaptor == nil ||
		r.admission.belowFloor(seq) || r.admission.catchupRetryBlocked(hash, now) {
		return false
	}
	peerID, ok := r.admission.resolveAcquisitionPeer(seq, hash, 0)
	if !ok {
		return false
	}

	r.lockCommit()
	if r.replay.phase != syncAcquiringPivot || r.replay.generation != generation || r.replay.pivotHandoff != nil ||
		r.replay.pivotSeq != seq || r.replay.pivotHash != hash ||
		r.registry.Find(hash) != nil || r.registry.deltas.Has(hash) ||
		!r.admission.canAdmitCatchupLocked(hash, maxConcurrentSpeculativeCatchup) {
		r.unlockCommit()
		return false
	}
	admission := r.admission.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionReplacement)
	acquisition := admission.acquisition
	if admission.outcome != fullStateAdmissionStarted && admission.outcome != fullStateAdmissionJoined {
		acquisition = nil
	}
	if acquisition != nil {
		r.replay.placePivotLocked(acquisition)
		r.replay.pivotStartedAt = now
		r.replay.backpressured = false
		if r.consensus.targetHash != ([32]byte{}) {
			r.consensus.stepHash = hash
		}
	}
	r.unlockCommit()
	if acquisition == nil {
		return false
	}
	r.logger.Info("re-armed orphaned frozen recovery pivot",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"generation", generation,
		"peer", peerID,
	)
	return true
}

func (r *acquisitionRecovery) rebootstrapFrozenPivotIfStalled(now time.Time) bool {
	if r.headerDiscovery.RepairPending(now) {
		return false
	}
	r.acquisitionMu.Lock()
	if !r.replay.phase.isActive() || r.replay.replacement != nil {
		r.acquisitionMu.Unlock()
		return false
	}

	if !r.replay.phase.isPivotReady() {
		if r.replay.pivotHandoff != nil {
			r.acquisitionMu.Unlock()
			return false
		}
		generation := r.replay.generation
		pivotSeq := r.replay.pivotSeq
		pivotHash := r.replay.pivotHash
		if pivotHash == ([32]byte{}) || r.registry.Find(pivotHash) != nil || r.registry.deltas.Has(pivotHash) {
			r.acquisitionMu.Unlock()
			return false
		}
		r.acquisitionMu.Unlock()
		return r.rearmFrozenPivotAcquisition(generation, pivotSeq, pivotHash, now)
	}

	if r.replay.drainOwner != nil {
		r.acquisitionMu.Unlock()
		return false
	}
	if r.replay.scheduleReadyDrainLocked() {
		r.acquisitionMu.Unlock()
		return true
	}
	if r.availabilityRetryActiveLocked(now) {
		r.acquisitionMu.Unlock()
		return false
	}
	// A flag without an executing owner or a ready head is not progress.
	// Clear it so a missing-head stall can still reach normal recovery.
	r.replay.releaseDrainLocked()
	if r.replay.targetSeq <= r.replay.anchorSeq {
		r.acquisitionMu.Unlock()
		return false
	}
	if r.replay.progressSampleAt.IsZero() {
		r.replay.progressSampleAt = now
		r.replay.sampleAnchorSeq = r.replay.anchorSeq
		r.acquisitionMu.Unlock()
		return false
	}
	if now.Sub(r.replay.progressSampleAt) < standardReplayProgressWindow {
		r.acquisitionMu.Unlock()
		return false
	}

	if r.replay.anchorSeq > r.replay.sampleAnchorSeq {
		r.replay.stalledSamples = 0
		r.replay.retargetAttemptAt = time.Time{}
	} else if r.replay.stalledSamples < ^uint8(0) {
		r.replay.stalledSamples++
	}
	r.replay.progressSampleAt = now
	r.replay.sampleAnchorSeq = r.replay.anchorSeq
	if r.replay.stalledSamples < standardReplayStallWindows {
		r.acquisitionMu.Unlock()
		return false
	}

	if !r.replay.retargetAttemptAt.IsZero() &&
		now.Sub(r.replay.retargetAttemptAt) < standardReplayProgressWindow {
		r.acquisitionMu.Unlock()
		return false
	}
	r.replay.retargetAttemptAt = now
	generation := r.replay.generation
	frontierSeq := r.replay.anchorSeq
	pivotSeq := r.replay.pivotSeq
	r.acquisitionMu.Unlock()

	return r.retargetFrozenPivot(generation, frontierSeq, pivotSeq, frozenPivotRetargetStalled, now)
}

func (r *acquisitionRecovery) retargetFrozenPivot(
	generation uint64,
	frontierSeq uint32,
	pivotSeq uint32,
	reason frozenPivotRetargetReason,
	now time.Time,
) bool {
	target := r.view.Target()
	if target.source != catchupSourceQuorum || target.seq <= frontierSeq || target.hash == ([32]byte{}) {
		r.replayPipelineRetargetFailures.Add(1)
		r.logger.Warn("cannot retarget frozen recovery pivot without a newer quorum target",
			"reason", string(reason),
			"pivot_seq", pivotSeq,
			"frontier_seq", frontierSeq,
			"trusted_head_seq", target.seq,
		)
		return false
	}

	peerID, ok := r.admission.resolveAcquisitionPeer(target.seq, target.hash, target.peerID)
	if !ok {
		r.replayPipelineRetargetFailures.Add(1)
		r.logger.Warn("cannot retarget frozen recovery pivot without an acquisition peer",
			"reason", string(reason),
			"pivot_seq", pivotSeq,
			"frontier_seq", frontierSeq,
			"trusted_head_seq", target.seq,
		)
		return false
	}
	if r.admission.belowFloor(target.seq) || r.admission.catchupRetryBlocked(target.hash, now) {
		r.replayPipelineRetargetFailures.Add(1)
		r.logger.Warn("cannot retarget frozen recovery pivot while the quorum target is not admissible",
			"reason", string(reason),
			"pivot_seq", pivotSeq,
			"frontier_seq", frontierSeq,
			"trusted_head_seq", target.seq,
		)
		return false
	}

	r.lockCommit()
	stallCurrent := reason == frozenPivotRetargetStalled && r.replay.phase == syncPivotReady && r.replay.stalledSamples >= standardReplayStallWindows
	if !r.replay.phase.isActive() || r.replay.generation != generation ||
		r.replay.anchorSeq != frontierSeq || !stallCurrent {
		r.unlockCommit()
		return false
	}
	r.unlockCommit()
	return r.reserveReplacement(generation, target.seq, target.hash, peerID, now)
}

func (r *acquisitionRecovery) failFrozenPivotHandoff(handoff standardReplayPivotHandoff) bool {
	r.lockCommit()
	if !r.replay.matchesHandoffLocked(handoff) || r.replay.phase.isPivotReady() {
		r.unlockCommit()
		return false
	}
	retired := r.replay.cancelLocked("pivot_handoff_failed")
	r.consensus.clearStepLocked(handoff.hash)
	r.unlockCommit()
	r.replay.retire(retired)
	return true
}
