package adaptor

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
)

type recoveryHost interface {
	armConsensusCatchup()
	credibleCatchupFrontier() catchupTarget
	localForwardReplayOwnsRecovery(uint32, [32]byte) bool
	recordAcquiredSeqHash(uint32, [32]byte, [32]byte)
	promoteCompletedLedger(uint32, [32]byte)
	completeStoredConsensusRecovery(uint32, [32]byte, [32]byte, bool) bool
	retireLegacyAcquisitions([]*inbound.Ledger)
	retireAcquisitionStore(context.Context, *inbound.Ledger)
}

type acquisitionRecovery struct {
	*acquisitionRuntime
	registry        *acquisitionRegistry
	admission       *acquisitionAdmission
	replay          *replayPipeline
	headerDiscovery *headerDiscovery
	host            recoveryHost

	consensus                 consensusRecovery
	pendingFrozenPivot        frozenPivotPendingIntent
	replayFaultBlockWarningID atomic.Value
	replayAvailabilityRetries map[[32]byte]replayAvailabilityRetryState
	localReplayMu             sync.Mutex
	localReplayCandidates     []*localReplayCandidate
}

type consensusRecovery struct {
	targetHash [32]byte
	stepHash   [32]byte
	anchorHash [32]byte
	anchorSeq  uint32
}

func (s *consensusRecovery) clearStepLocked(hash [32]byte) {
	if s.stepHash == hash {
		s.stepHash = [32]byte{}
	}
}

const (
	replayAvailabilityRetryLimit         = 3
	replayAvailabilityRetryTTL           = 10 * time.Second
	replayAvailabilityPeerSelectionLimit = 16
)

type replayAvailabilityRetryState struct {
	peers     []uint64
	retries   uint8
	expiresAt time.Time
}

func (r *acquisitionRecovery) recoveryForwardStep(
	svc catchupLedgers,
	targetSeq uint32,
	targetHash [32]byte,
	recovery consensusRecovery,
) (uint32, [32]byte, *ledger.Ledger, bool, bool) {
	if svc == nil {
		return 0, [32]byte{}, nil, false, recovery.anchorHash != ([32]byte{})
	}
	parent := r.catchupReplayBase(svc)
	if parent == nil || targetSeq <= parent.Sequence() {
		return 0, [32]byte{}, nil, false, recovery.anchorHash != ([32]byte{})
	}

	maxGap := uint32(maxForwardDeltaGap)
	discardAnchor := false
	if recovery.anchorHash != ([32]byte{}) {
		anchor, held := svc.GetCachedLedgerByHash(recovery.anchorHash)
		anchorUsable := recovery.anchorSeq >= parent.Sequence() && recovery.anchorSeq < targetSeq &&
			targetSeq-recovery.anchorSeq <= seqHashRetain &&
			r.view.Reaches(recovery.anchorSeq, recovery.anchorHash, targetHash) &&
			held && anchor.Sequence() == recovery.anchorSeq &&
			anchor.Hash() == recovery.anchorHash
		if anchorUsable {
			parent = anchor
			maxGap = seqHashRetain
		} else {
			discardAnchor = true
		}
	}
	if targetSeq-parent.Sequence() > maxGap {
		return 0, [32]byte{}, nil, false, discardAnchor
	}

	for parent.Sequence() < targetSeq {
		nextSeq := parent.Sequence() + 1
		entry, known := r.view.SeqHash(nextSeq)
		if !known || entry.hash == ([32]byte{}) {
			return 0, [32]byte{}, nil, false, discardAnchor
		}
		if nextSeq == targetSeq && entry.hash != targetHash {
			return 0, [32]byte{}, nil, false, discardAnchor
		}
		parentHash := parent.Hash()
		if entry.haveParent {
			if entry.parentHash != parentHash {
				return 0, [32]byte{}, nil, false, discardAnchor
			}
		} else if current, ok := r.view.SeqHash(parent.Sequence()); (!ok || current.hash != parentHash) && !svc.IsFastLoadProvisional() {
			return 0, [32]byte{}, nil, false, discardAnchor
		}

		// Scheduling runs on the validation router. A storage-only successor
		// belongs to detached acquisition/admission, not a synchronous SQL read.
		next, held := svc.GetCachedLedgerByHash(entry.hash)
		if !held {
			return nextSeq, entry.hash, parent, true, discardAnchor
		}
		if next.Sequence() != nextSeq || next.ParentHash() != parentHash {
			return 0, [32]byte{}, nil, false, discardAnchor
		}
		parent = next
	}
	return 0, [32]byte{}, nil, false, discardAnchor
}

func (r *acquisitionRecovery) fallbackReplayAcquisition(seq uint32, hash [32]byte, peerID uint64) {
	r.fallbackStandardReplayAcquisition(seq, hash, peerID, standardReplayTarget{})
}

func (r *acquisitionRecovery) fallbackReplayAvailability(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	parent *ledger.Ledger,
	triedPeers []uint64,
) {
	r.fallback(
		seq, hash, peerID, parent, triedPeers, standardReplayTarget{}, true,
	)
}

func (r *acquisitionRecovery) fallbackStandardReplayAcquisition(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	expected standardReplayTarget,
) {
	r.fallback(seq, hash, peerID, nil, nil, expected, false)
}

func (r *acquisitionRecovery) fallback(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	parent *ledger.Ledger,
	triedPeers []uint64,
	expected standardReplayTarget,
	availability bool,
) {
	r.acquisitionMu.Lock()
	if svc := r.ledgers; svc != nil {
		if _, held := svc.GetCachedLedgerByHash(hash); held {
			r.clearReplayAvailabilityRetryLocked(hash)
			r.acquisitionMu.Unlock()
			return
		}
	}

	if !availability {
		r.registry.requireReplayFullStateLocked(seq, hash)
	}
	availability = availability && !r.registry.replayNeedsFullStateLocked(hash)
	target := r.consensus.targetHash
	if expected.hash != ([32]byte{}) {
		if target != ([32]byte{}) {
			if target != expected.hash {
				r.clearReplayAvailabilityRetryLocked(hash)
				r.acquisitionMu.Unlock()
				return
			}
		} else {
			target := r.view.Target()
			if target.seq != expected.seq || target.hash != expected.hash {
				r.clearReplayAvailabilityRetryLocked(hash)
				r.acquisitionMu.Unlock()
				return
			}
		}
	}
	if target != ([32]byte{}) && r.consensus.stepHash != hash && target != hash {
		r.clearReplayAvailabilityRetryLocked(hash)
		r.acquisitionMu.Unlock()
		return
	}
	if target != ([32]byte{}) && target != hash {
		targetSeq, known := r.view.SeqFor(target)
		if !known {
			r.clearReplayAvailabilityRetryLocked(hash)
			r.consensus.stepHash = [32]byte{}
			r.acquisitionMu.Unlock()
			r.host.armConsensusCatchup()
			return
		}
		nextSeq, nextHash, _, replay, _ := r.recoveryForwardStep(
			r.ledgers,
			targetSeq,
			target,
			r.consensus,
		)
		if !replay || nextSeq != seq || nextHash != hash {
			r.clearReplayAvailabilityRetryLocked(hash)
			r.consensus.stepHash = [32]byte{}
			r.acquisitionMu.Unlock()
			r.host.armConsensusCatchup()
			return
		}
	}
	var parentUsable bool
	if availability {
		parentUsable = r.replayParentUsable(seq, parent)
		if prepared, startDrain := r.replay.useCompatiblePreparedReplayLocked(seq, hash, parentUsable, parent); prepared {
			r.clearReplayAvailabilityRetryLocked(hash)
			r.acquisitionMu.Unlock()
			if startDrain {
				r.replay.startDrain()
			}
			return
		}
	}

	if !r.admission.canAdmitCatchupLocked(hash, maxConcurrentCatchup) {
		r.acquisitionMu.Unlock()
		return
	}

	if availability {
		if parentUsable && !r.replay.ownsLocked(hash) && !r.registry.isAcquiringLocked(hash) {
			if alternate, ok := r.nextReplayAvailabilityPeerLocked(seq, hash, peerID, triedPeers); ok {
				if err := r.admission.startReplayDeltaAcquisition(seq, hash, alternate, parent); err == nil {
					if target != ([32]byte{}) {
						r.consensus.stepHash = hash
					}
					r.acquisitionMu.Unlock()
					return
				}
			}
		}

		// A locally verified parent allows the standard protocol to fetch only
		// the target header and transaction tree. Its replay verifier still
		// checks the derived state root before adoption.
		if parentUsable {
			if selected, ok := r.admission.resolveAcquisitionPeer(seq, hash, peerID); ok {
				peerID = selected
			}
			il, _ := r.admission.startTransactionOnlyLocked(seq, hash, peerID)
			if il != nil && il.TransactionOnly() {
				if target != ([32]byte{}) {
					r.consensus.stepHash = hash
				}
				r.clearReplayAvailabilityRetryLocked(hash)
				r.unlockAcquisition()
				return
			}
		}
		r.clearReplayAvailabilityRetryLocked(hash)
	}

	r.clearReplayAvailabilityRetryLocked(hash)
	r.admission.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionCatchup)
	if target != ([32]byte{}) && r.registry.Find(hash) != nil {
		r.consensus.stepHash = hash
	}
	r.unlockAcquisition()
}

func (r *acquisitionRecovery) replayParentUsable(seq uint32, parent *ledger.Ledger) bool {
	if parent == nil || !parent.IsClosed() || parent.Sequence()+1 != seq || parent.Hash() == ([32]byte{}) {
		return false
	}
	svc := r.ledgers
	if svc == nil {
		return false
	}
	held, err := svc.GetLedgerByHash(parent.Hash())
	return err == nil && held != nil && held.IsClosed() && held.Sequence()+1 == seq && held.Hash() == parent.Hash()
}

func (r *acquisitionRecovery) nextReplayAvailabilityPeerLocked(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	triedPeers []uint64,
) (uint64, bool) {
	now := time.Now()
	if r.replayAvailabilityRetries == nil {
		r.replayAvailabilityRetries = make(map[[32]byte]replayAvailabilityRetryState)
	}
	retry, exists := r.replayAvailabilityRetries[hash]
	if exists && !retry.expiresAt.IsZero() && !now.Before(retry.expiresAt) {
		// An expired budget is terminal for this recovery attempt. Keep the
		// marker while the replacement replay is in flight so a delayed
		// availability reply cannot reopen the budget; the next call clears
		// it after the acquisition has been abandoned.
		if !r.registry.deltas.Has(hash) {
			delete(r.replayAvailabilityRetries, hash)
		}
		return 0, false
	}
	if !exists && len(r.replayAvailabilityRetries) >= inbound.DefaultMaxInFlightReplays {
		return 0, false
	}
	for _, tried := range triedPeers {
		retry.peers = appendUniquePeer(retry.peers, tried)
	}
	retry.peers = appendUniquePeer(retry.peers, peerID)
	if retry.retries >= replayAvailabilityRetryLimit {
		delete(r.replayAvailabilityRetries, hash)
		return 0, false
	}
	excluded := make(map[uint64]struct{}, len(retry.peers))
	for _, peer := range retry.peers {
		excluded[peer] = struct{}{}
	}
	next, ok := r.admission.chooseAcquisitionPeer(seq, hash, 0, excluded, true)
	if !ok {
		delete(r.replayAvailabilityRetries, hash)
		return 0, false
	}
	retry.peers = appendUniquePeer(retry.peers, next)
	retry.retries++
	if retry.expiresAt.IsZero() {
		retry.expiresAt = now.Add(replayAvailabilityRetryTTL)
	}
	r.replayAvailabilityRetries[hash] = retry
	return next, true
}

func appendUniquePeer(peers []uint64, peerID uint64) []uint64 {
	if peerID == 0 {
		return peers
	}
	for _, existing := range peers {
		if existing == peerID {
			return peers
		}
	}
	return append(peers, peerID)
}

func (r *acquisitionRecovery) clearReplayAvailabilityRetry(hash [32]byte) {
	r.acquisitionMu.Lock()
	r.clearReplayAvailabilityRetryLocked(hash)
	r.acquisitionMu.Unlock()
}

func (r *acquisitionRecovery) clearReplayAvailabilityRetryLocked(hash [32]byte) {
	delete(r.replayAvailabilityRetries, hash)
}

func (r *acquisitionRecovery) isReplayAvailabilityPeer(hash [32]byte, peerID uint64) bool {
	r.acquisitionMu.Lock()
	defer r.acquisitionMu.Unlock()
	retry, ok := r.replayAvailabilityRetries[hash]
	if !ok {
		return false
	}
	for _, tried := range retry.peers {
		if tried == peerID {
			return true
		}
	}
	return false
}

func (r *acquisitionRecovery) expireReplayAvailabilityRetries() {
	if r.stoppedForShutdown() {
		return
	}
	r.acquisitionMu.Lock()
	defer r.acquisitionMu.Unlock()
	for hash := range r.replayAvailabilityRetries {
		if !r.registry.deltas.Has(hash) {
			delete(r.replayAvailabilityRetries, hash)
		}
	}
}

func (r *acquisitionRecovery) obsoleteCatchupVictimLocked(targetSeq uint32) *inbound.Ledger {
	if r.registry.protectedCatchupInFlightLocked() < maxConcurrentSpeculativeCatchup {
		return nil
	}
	var victim *inbound.Ledger
	for _, candidate := range r.registry.Active() {
		seq := candidate.Seq()
		if candidate.Reason() != inbound.ReasonConsensus || candidate.TransactionOnly() ||
			seq == 0 || seq >= targetSeq || candidate.Hash() == r.consensus.targetHash ||
			candidate.Hash() == r.consensus.stepHash ||
			r.replay.ownsLocked(candidate.Hash()) {
			continue
		}
		consecutive := candidate.ConsecutiveTimeouts()
		if consecutive < 2 && targetSeq-seq <= maxForwardDeltaGap {
			continue
		}
		if victim == nil || seq < victim.Seq() ||
			(seq == victim.Seq() && consecutive > victim.ConsecutiveTimeouts()) ||
			(seq == victim.Seq() && consecutive == victim.ConsecutiveTimeouts() &&
				hashLess(candidate.Hash(), victim.Hash())) {
			victim = candidate
		}
	}
	return victim
}

func hashLess(left, right [32]byte) bool {
	return bytes.Compare(left[:], right[:]) < 0
}

// recordReplayAcquisitionFailure records a terminal cause only for the
// consensus acquisition that was reserved for the current replay fault. The
// tracker check keeps a late result for an old acquisition from overwriting a
// replacement's diagnostic.
func (r *acquisitionRecovery) recordReplayAcquisitionFailure(il *inbound.Ledger, cause error) {
	if il == nil || cause == nil || il.Reason() != inbound.ReasonConsensus || r.adaptor == nil {
		return
	}
	r.acquisitionMu.Lock()
	defer r.acquisitionMu.Unlock()
	svc := r.ledgers
	if svc == nil {
		return
	}
	hash := il.Hash()
	if !svc.ReplayRecoveryParent(hash) {
		return
	}
	if r.registry.Tracker != nil {
		if current := r.registry.Find(hash); current != nil && current != il {
			return
		}
	}
	svc.RecordReplayAcquisitionFailure(hash, cause)
}

func (r *acquisitionRecovery) retryReplayDeltas() {
	// Rotate silent peers before falling back to a full acquisition.
	for _, rd := range r.registry.deltas.SubTaskTimedOut() {
		tried := rd.TriedPeers()
		excluded := make(map[uint64]struct{}, len(tried))
		for _, peer := range tried {
			excluded[peer] = struct{}{}
		}
		newPeer, found := r.admission.chooseAcquisitionPeer(rd.Seq(), rd.Hash(), 0, excluded, true)
		if !found {
			peer, available := r.admission.resolveAcquisitionPeer(rd.Seq(), rd.Hash(), 0)
			parentUsable := false
			parent := rd.Parent()
			if svc := r.ledgers; parent != nil && svc != nil {
				held, ok := svc.GetCachedLedgerByHash(parent.Hash())
				parentUsable = ok && held.IsClosed() && held.Sequence()+1 == rd.Seq()
			}
			if available && r.admission.acquisitionPeerRank(peer, rd.Seq(), rd.Hash(), time.Now()) == peerAdvertised &&
				parentUsable {
				abandoned := false
				r.acquisitionMu.Lock()
				if r.registry.deltas.Find(rd.Hash()) == rd && rd.IsSubTaskTimedOut() {
					r.registry.deltas.Abandon(rd.Hash())
					r.clearReplayAvailabilityRetryLocked(rd.Hash())
					abandoned = true
				}
				r.acquisitionMu.Unlock()
				if abandoned {
					r.replayDeltaAvailabilityFallbacks.Add(1)
					r.fallbackReplayAvailability(rd.Seq(), rd.Hash(), peer, parent, tried)
				}
				continue
			}
			r.logger.Debug("replay-delta sub-task timed out but no fresh peer available",
				"seq", rd.Seq(),
				"hash", fmt.Sprintf("%x", rd.Hash()),
				"retry_count", rd.RetryCount(),
			)
			continue
		}
		rd.NoteSubTaskRetry(newPeer)
		// Record the retry on the router loop before the asynchronous send.
		seq := rd.Seq()
		hash := rd.Hash()
		r.runLifecycleTask(func(context.Context) {
			r.replayDeltaRequested.Add(1)
			if err := r.acquisition.RequestReplayDelta(newPeer, hash); err != nil {
				r.logger.Debug("replay-delta retry request failed",
					"seq", seq,
					"hash", fmt.Sprintf("%x", hash),
					"peer", newPeer,
					"err", err,
				)
			}
		})
	}

	for _, entry := range r.registry.deltas.TimedOut() {
		r.logger.Warn("replay delta acquisition timed out, falling back to legacy",
			"seq", entry.Seq,
			"hash", fmt.Sprintf("%x", entry.Hash[:8]),
			"peer", entry.PeerID,
		)
		r.registry.abandonTimedOutReplay(entry)
		r.fallbackReplayAcquisition(entry.Seq, entry.Hash, entry.PeerID)
	}
}
