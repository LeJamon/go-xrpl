package adaptor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/shamap"
)

type standardReplayReplacement struct {
	generation  uint64
	seq         uint32
	hash        [32]byte
	peerID      uint64
	acquisition *inbound.Ledger
	retryAt     time.Time
	installing  bool
}

const (
	standardReplayLocalCandidateCheckTimeout = time.Second
	standardReplayLocalCandidateCheckNodes   = 4096
	maxLocalReplayCandidates                 = 4
)

// Candidates retain traversal cursors, but never a storage-generation pin.
type localReplayCandidate struct {
	ledger       *ledger.Ledger
	header       header.LedgerHeader
	state, txs   *shamap.SHAMap
	verification *service.DetachedMapVerification
}

var errLocalReplayCandidateUnavailable = errors.New("local replay candidate unavailable")

// localReplayReplacementCandidate returns a complete, root-checked local
// ledger suitable for the replacement install path. A hash lookup alone is
// insufficient: the service may retain an unvalidated or partially materialized
// ledger by hash, so callers must receive usable state and transaction maps.
func (r *acquisitionRecovery) localReplayReplacementCandidate(
	seq uint32,
	hash [32]byte,
) (*header.LedgerHeader, *shamap.SHAMap, *shamap.SHAMap, error) {
	if seq == 0 || hash == ([32]byte{}) || r.stoppedForShutdown() {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	svc := r.ledgers
	if svc == nil {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	// A concurrent probe must not queue another full interval behind this one.
	if !r.localReplayMu.TryLock() {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	defer r.localReplayMu.Unlock()
	if r.stoppedForShutdown() {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	ctx, cancel := context.WithTimeout(r.lifecycleContext(), standardReplayLocalCandidateCheckTimeout)
	defer cancel()
	ctx = shamap.WithTraversalBudget(ctx, standardReplayLocalCandidateCheckNodes)
	local, err := svc.GetLedgerByHashContext(ctx, hash)
	if err != nil || local == nil || !local.IsClosed() || local.Sequence() != seq || local.Hash() != hash {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	h := local.Header()
	if h.LedgerIndex != seq || h.Hash != hash || header.CalculateHash(h) != hash {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	var candidate *localReplayCandidate
	for i, cached := range r.localReplayCandidates {
		if cached.ledger == local && cached.header == h {
			candidate = cached
			copy(r.localReplayCandidates[1:i+1], r.localReplayCandidates[:i])
			r.localReplayCandidates[0] = candidate
			break
		}
	}
	if candidate == nil {
		stateMap, err := local.StateMapSnapshot()
		if err != nil || stateMap == nil {
			return nil, nil, nil, errLocalReplayCandidateUnavailable
		}
		txMap, err := local.TxMapSnapshot()
		if err != nil || txMap == nil {
			return nil, nil, nil, errLocalReplayCandidateUnavailable
		}
		candidate = &localReplayCandidate{
			ledger: local, header: h, state: stateMap, txs: txMap,
			verification: svc.NewDetachedMapVerification(stateMap, txMap),
		}
		if len(r.localReplayCandidates) < maxLocalReplayCandidates {
			r.localReplayCandidates = append(r.localReplayCandidates, nil)
		}
		copy(r.localReplayCandidates[1:], r.localReplayCandidates)
		r.localReplayCandidates[0] = candidate
	}
	stateRoot, err := candidate.state.Hash()
	if err != nil || stateRoot != h.AccountHash {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	txRoot, err := candidate.txs.Hash()
	if err != nil || txRoot != h.TxHash {
		return nil, nil, nil, errLocalReplayCandidateUnavailable
	}
	if err := candidate.verification.Verify(ctx); err != nil {
		return nil, nil, nil, err
	}
	return &h, candidate.state, candidate.txs, nil
}

func (r *acquisitionRecovery) reserveReplacement(generation uint64, seq uint32, hash [32]byte, peerID uint64, now time.Time) bool {
	r.acquisitionMu.Lock()
	if r.stoppedForShutdown() || !r.replay.phase.canReplay() ||
		r.replay.generation != generation || seq <= r.replay.anchorSeq || hash == ([32]byte{}) {
		r.acquisitionMu.Unlock()
		return false
	}
	if r.replay.replacement != nil {
		r.acquisitionMu.Unlock()
		return false
	}
	if seq >= r.replay.targetSeq {
		r.replay.targetSeq, r.replay.targetHash = seq, hash
	}
	r.replay.replacement = &standardReplayReplacement{generation: generation, seq: seq, hash: hash, peerID: peerID}
	r.replayPipelineFallbacks.Add(1)
	r.logger.Info("retaining replay anchor while replacing unavailable replay", "generation", generation,
		"anchor_seq", r.replay.anchorSeq, "replacement_seq", seq, "replacement_hash", fmt.Sprintf("%x", hash[:8]),
		"retained_entries", len(r.replay.entries))
	r.acquisitionMu.Unlock()
	r.retryReplacement(now)
	return true
}

func (r *acquisitionRecovery) retryReplacement(now time.Time) {
	r.lockCommit()
	replacement := r.replay.replacement
	if r.stoppedForShutdown() || !r.replay.phase.isActive() || replacement == nil ||
		replacement.generation != r.replay.generation {
		r.unlockCommit()
		return
	}
	if replacement.seq <= r.replay.anchorSeq {
		retired := r.replay.discardObsoleteReplacementLocked()
		r.unlockCommit()
		if retired != nil {
			r.host.retireLegacyAcquisitions([]*inbound.Ledger{retired})
		}
		return
	}
	if replacement.installing || now.Before(replacement.retryAt) {
		r.unlockCommit()
		return
	}
	if replacement.acquisition != nil {
		if r.registry.Find(replacement.hash) == replacement.acquisition {
			r.unlockCommit()
			return
		}
		replacement.acquisition = nil
	}
	generation, seq, hash, hint := replacement.generation, replacement.seq, replacement.hash, replacement.peerID
	anchorSeq, targetSeq, targetHash := r.replay.anchorSeq, r.replay.targetSeq, r.replay.targetHash
	r.unlockCommit()
	localHeader, stateMap, txMap, err := r.localReplayReplacementCandidate(seq, hash)
	if errors.Is(err, shamap.ErrTraversalBudget) {
		return
	}
	if err == nil && r.completeLocalReplacement(generation, replacement, localHeader, stateMap, txMap) {
		return
	}
	var survivor *inbound.Ledger
	for _, candidate := range r.registry.Active() {
		if candidate.TransactionOnly() || candidate.Reason() != inbound.ReasonConsensus || candidate.Seq() <= anchorSeq {
			continue
		}
		if candidate.Hash() == hash && candidate.Seq() == seq ||
			r.view.AcquiredChainReaches(candidate.Seq(), candidate.Hash(), targetSeq, targetHash) {
			survivor = candidate
			seq, hash, hint = candidate.Seq(), candidate.Hash(), candidate.PeerID()
			break
		}
	}
	peerID := hint
	if survivor == nil {
		var ok bool
		peerID, ok = r.admission.resolveAcquisitionPeer(seq, hash, hint)
		if !ok {
			return
		}
	}
	r.acquisitionMu.Lock()
	if r.stoppedForShutdown() || !r.replay.phase.isActive() || r.replay.generation != generation ||
		r.replay.replacement != replacement || replacement.acquisition != nil ||
		r.replay.targetSeq != targetSeq || r.replay.targetHash != targetHash ||
		r.replay.anchorSeq >= seq ||
		(survivor != nil && r.registry.Find(hash) != survivor) {
		r.acquisitionMu.Unlock()
		return
	}
	var acquired *inbound.Ledger
	var retired []*inbound.Ledger
	if old := r.registry.Find(hash); old != nil && old.TransactionOnly() {
		if r.registry.discardInboundAcquisitionLocked(old) {
			retired = append(retired, old)
			if entry := r.replay.entries[seq]; entry != nil && entry.acquisition == old {
				entry.acquisition = nil
			}
		}
	}
	if r.admission.canAdmitCatchupLocked(hash, maxConcurrentCatchup) {
		admission := r.admission.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionReplacement)
		if il := admission.acquisition; (admission.outcome == fullStateAdmissionStarted || admission.outcome == fullStateAdmissionJoined) &&
			il != nil && !il.TransactionOnly() && il.Reason() == inbound.ReasonConsensus {
			replacement.seq, replacement.hash = seq, hash
			replacement.acquisition = il
			acquired = il
			replacement.peerID = peerID
			if r.consensus.targetHash != ([32]byte{}) {
				r.consensus.stepHash = hash
			}
		}
	}
	r.unlockAcquisition()
	r.host.retireLegacyAcquisitions(retired)
	if acquired != nil {
		r.replay.releaseMisplaced(acquired)
	}
}

// Caller holds replayCommitMu and acquisitionMu.
func (p *replayPipeline) discardObsoleteReplacementLocked() *inbound.Ledger {
	replacement := p.replacement
	if !p.phase.isActive() || replacement == nil || replacement.generation != p.generation ||
		replacement.seq > p.anchorSeq {
		return nil
	}
	var retired *inbound.Ledger
	if replacement.acquisition != nil && p.registry.discardInboundAcquisitionLocked(replacement.acquisition) {
		retired = replacement.acquisition
	}
	p.registry.consensus.clearStepLocked(replacement.hash)
	p.replacement = nil
	return retired
}

func (r *acquisitionRecovery) failReplacement(il *inbound.Ledger, cause error) bool {
	r.acquisitionMu.Lock()
	replacement := r.replay.replacement
	if replacement == nil || replacement.acquisition != il || replacement.generation != r.replay.generation {
		r.acquisitionMu.Unlock()
		return false
	}
	replacement.acquisition = nil
	replacement.installing = false
	replacement.retryAt = time.Now().Add(acquisitionFailureCooldown)
	r.logger.Warn("replacement acquisition failed; replay anchor retained", "seq", replacement.seq,
		"hash", fmt.Sprintf("%x", replacement.hash[:8]), "anchor_seq", r.replay.anchorSeq,
		"retry_at", replacement.retryAt, "error", cause)
	r.acquisitionMu.Unlock()
	return true
}

func (r *acquisitionRecovery) completeReplacement(il *inbound.Ledger, h *header.LedgerHeader, prepared *service.PreparedLedger) bool {
	r.lockCommit()
	replacement := r.replay.replacement
	if !r.replay.phase.isActive() || replacement == nil || replacement.acquisition != il ||
		replacement.generation != r.replay.generation {
		r.unlockCommit()
		return false
	}
	if r.stoppedForShutdown() || h == nil || h.LedgerIndex != replacement.seq || h.Hash != replacement.hash ||
		!r.registry.RemoveExpectedWithSnapshot(il, il.Snapshot(), true) {
		r.unlockCommit()
		r.host.retireAcquisitionStore(r.lifecycleContext(), il)
		return true
	}
	replacement.installing = true
	r.acquisitionMu.Unlock()
	defer il.ReleaseAcquisitionMemory()
	initial, err := r.ledgers.BootstrapPreparedLedger(r.lifecycleContext(), prepared)
	if err != nil {
		r.replayCommitMu.Unlock()
		r.recordReplayAcquisitionFailure(il, err)
		r.failReplacement(il, err)
		r.host.retireAcquisitionStore(r.lifecycleContext(), il)
		return true
	}
	r.acquisitionMu.Lock()
	retirement, installed := r.installReplacementLocked(replacement, h, initial)
	r.unlockCommit()
	if !installed {
		return true
	}
	return r.finishReplacement(replacement, h, initial, retirement)
}

// The candidate must pass localReplayReplacementCandidate before publication.
func (r *acquisitionRecovery) completeLocalReplacement(
	generation uint64,
	replacement *standardReplayReplacement,
	h *header.LedgerHeader,
	stateMap, txMap *shamap.SHAMap,
) bool {
	if replacement == nil || h == nil || stateMap == nil || txMap == nil {
		return false
	}
	r.lockCommit()
	if r.stoppedForShutdown() || !r.replay.phase.isActive() || r.replay.generation != generation ||
		r.replay.replacement != replacement || replacement.generation != generation ||
		replacement.acquisition != nil || replacement.installing || replacement.seq != h.LedgerIndex ||
		replacement.hash != h.Hash || r.replay.anchorSeq >= h.LedgerIndex {
		r.unlockCommit()
		return false
	}
	replacement.installing = true
	r.acquisitionMu.Unlock()
	ctx, cancel := context.WithTimeout(r.lifecycleContext(), standardReplayLocalCandidateCheckTimeout)
	defer cancel()
	ctx = shamap.WithTraversalBudget(ctx, standardReplayLocalCandidateCheckNodes)
	initial, err := r.ledgers.BootstrapLedgerWithState(ctx, h, stateMap, txMap)
	if err != nil {
		r.acquisitionMu.Lock()
		if r.replay.phase.isActive() && r.replay.generation == generation &&
			r.replay.replacement == replacement && replacement.installing {
			replacement.installing = false
		}
		r.unlockCommit()
		r.logger.Warn("verified local replacement candidate could not be bootstrapped", "seq", h.LedgerIndex,
			"hash", fmt.Sprintf("%x", h.Hash[:8]), "error", err)
		return false
	}
	r.acquisitionMu.Lock()
	retirement, installed := r.installReplacementLocked(replacement, h, initial)
	r.unlockCommit()
	if !installed {
		return false
	}
	return r.finishReplacement(replacement, h, initial, retirement)
}

// Caller holds replayCommitMu and acquisitionMu after successful Bootstrap.
func (r *acquisitionRecovery) installReplacementLocked(
	replacement *standardReplayReplacement,
	h *header.LedgerHeader,
	initial bool,
) (standardReplayRetirement, bool) {
	if replacement == nil || h == nil || !r.replay.phase.isActive() ||
		r.replay.replacement != replacement || replacement.generation != r.replay.generation ||
		replacement.seq != h.LedgerIndex || replacement.hash != h.Hash {
		return standardReplayRetirement{}, false
	}
	var retired []*inbound.Ledger
	if r.replay.anchorSeq < h.LedgerIndex {
		lastSeq, lastHash := h.LedgerIndex, h.Hash
		for {
			entry := r.replay.entries[lastSeq+1]
			if entry == nil || entry.parentHash != lastHash {
				break
			}
			lastSeq, lastHash = entry.seq, entry.hash
		}
		for seq, entry := range r.replay.entries {
			if seq <= h.LedgerIndex || seq > lastSeq {
				if acquisition := r.replay.detachEntryLocked(entry); acquisition != nil {
					retired = append(retired, acquisition)
				}
				r.consensus.clearStepLocked(entry.hash)
				r.replay.releaseEntryMemoryLocked(entry)
				delete(r.replay.entries, seq)
				r.replayPipelineDiscarded.Add(1)
			}
		}
		r.replay.pivotSeq, r.replay.pivotHash = h.LedgerIndex, h.Hash
		r.replay.anchorSeq, r.replay.anchorHash = h.LedgerIndex, h.Hash
		if next := r.replay.entries[h.LedgerIndex+1]; next != nil {
			r.replay.promoteHeadLocked(next)
		}
		r.replay.collectSeq, r.replay.collectHash = lastSeq, lastHash
		r.replay.initialCandidate = initial
		r.replay.progressSampleAt = time.Now()
		r.replay.sampleAnchorSeq = h.LedgerIndex
		r.replay.stalledSamples = 0
		r.replay.retargetAttemptAt = time.Time{}
		r.replay.headBlockedAt = time.Time{}
		if r.consensus.targetHash != ([32]byte{}) {
			r.consensus.anchorSeq, r.consensus.anchorHash = h.LedgerIndex, h.Hash
			r.consensus.stepHash = h.Hash
		}
	}
	r.replay.replacement = nil
	delete(r.registry.replayFallbackRequired, h.Hash)
	reachedTarget := r.replay.targetSeq == h.LedgerIndex && r.replay.targetHash == h.Hash
	retirement := standardReplayRetirement{ledgers: retired}
	if reachedTarget {
		retirement.baseLedger, retirement.release = r.replay.baseLedger, r.replay.baseRelease
		r.replay.baseLedger, r.replay.baseRelease = nil, nil
		r.replay.completeLocked(syncComplete)
	}
	return retirement, true
}

func (r *acquisitionRecovery) finishReplacement(
	replacement *standardReplayReplacement,
	h *header.LedgerHeader,
	initial bool,
	retirement standardReplayRetirement,
) bool {
	r.replay.retire(retirement)
	r.host.completeStoredConsensusRecovery(h.LedgerIndex, h.Hash, h.ParentHash, initial)
	r.acquisitionMu.Lock()
	current := r.replay.phase.isActive() && r.replay.generation == replacement.generation
	r.acquisitionMu.Unlock()
	if !current {
		return true
	}
	r.replay.refill(replacement.peerID)
	r.acquisitionMu.Lock()
	r.replay.scheduleReadyDrainLocked()
	r.acquisitionMu.Unlock()
	return true
}
