package adaptor

import "github.com/LeJamon/go-xrpl/internal/ledger/inbound"

// acquisitionRegistry combines the hash-indexed fetch and delta stores with
// ownership retained by replay after a fetch leaves the tracker. Cross-store
// checks and changes are serialized by acquisitionMu.
type acquisitionRegistry struct {
	*acquisitionRuntime
	*inbound.Tracker
	deltas                 *inbound.Replayer
	replay                 *replaySession
	consensus              *consensusRecovery
	replayFallbackRequired map[[32]byte]uint32
}

func (r *acquisitionRegistry) stopLocked() (ledgers []*inbound.Ledger, deltas int) {
	if r.Tracker != nil {
		ledgers = r.Tracker.Stop()
	}
	if r.deltas != nil {
		deltas = r.deltas.Stop()
	}
	return ledgers, deltas
}

func (r *acquisitionRegistry) protectedCatchupInFlight() int {
	r.acquisitionMu.Lock()
	defer r.acquisitionMu.Unlock()
	return r.protectedCatchupInFlightLocked()
}

// Caller holds acquisitionMu.
func (r *acquisitionRegistry) protectedCatchupInFlightLocked() int {
	return r.deltas.Count() + r.fullStateCountLocked()
}

func (r *acquisitionRegistry) fullStateCountLocked() int {
	active := 0
	for _, candidate := range r.Active() {
		if candidate.Reason() == inbound.ReasonConsensus && !candidate.TransactionOnly() {
			active++
		}
	}
	if r.replay.pivotHandoff != nil &&
		r.Find(r.replay.pivotHandoff.acquisition.Hash()) != r.replay.pivotHandoff.acquisition {
		active++
	}
	return active
}

func (r *acquisitionRegistry) isAcquiring(hash [32]byte) bool {
	r.acquisitionMu.Lock()
	defer r.acquisitionMu.Unlock()
	return r.isAcquiringLocked(hash)
}

// Caller holds acquisitionMu.
func (r *acquisitionRegistry) isAcquiringLocked(hash [32]byte) bool {
	return r.replay.ownsEntryLocked(hash) || r.handingOffLocked(hash) ||
		r.deltas.Has(hash) || r.Find(hash) != nil
}

func (r *acquisitionRegistry) handingOffLocked(hash [32]byte) bool {
	handoff := r.replay.pivotHandoff
	return handoff != nil && handoff.acquisition.Hash() == hash
}

func (r *acquisitionRegistry) findAcquisition(hash [32]byte) *inbound.Ledger {
	if r == nil || r.Tracker == nil {
		return nil
	}
	return r.Find(hash)
}

func (r *acquisitionRegistry) abandonTimedOutReplay(entry inbound.TimedOutEntry) {
	if r == nil || r.deltas == nil {
		return
	}
	r.acquisitionMu.Lock()
	r.requireReplayFullStateLocked(entry.Seq, entry.Hash)
	r.deltas.Abandon(entry.Hash)
	r.acquisitionMu.Unlock()
}

func (r *acquisitionRegistry) removePeerFromAcquisitions(peerID uint64) {
	if r.Tracker == nil {
		return
	}
	for _, il := range r.Active() {
		il.RemovePeer(peerID)
	}
}

const replayFallbackHistoryLimit = 64

// acquisitionMu protects these markers across pipeline cancellation and fetch
// retries. A child hash commits to its parent, so retries cannot repair the same
// replay by selecting a different parent.
func (r *acquisitionRegistry) replayNeedsFullStateLocked(hash [32]byte) bool {
	if _, required := r.replayFallbackRequired[hash]; required {
		return true
	}
	il := r.Find(hash)
	return il != nil && il.FullStateRequired()
}

func (r *acquisitionRegistry) requireReplayFullStateLocked(seq uint32, hash [32]byte) {
	if r.replayFallbackRequired == nil {
		r.replayFallbackRequired = make(map[[32]byte]uint32)
	}
	if _, required := r.replayFallbackRequired[hash]; required {
		return
	}
	if len(r.replayFallbackRequired) >= replayFallbackHistoryLimit {
		var oldest [32]byte
		oldestSeq := ^uint32(0)
		found := false
		for candidate, candidateSeq := range r.replayFallbackRequired {
			if candidate == r.consensus.targetHash || candidate == r.consensus.stepHash ||
				r.deltas.Has(candidate) ||
				r.handingOffLocked(candidate) {
				continue
			}
			if !found || candidateSeq < oldestSeq {
				oldest, oldestSeq = candidate, candidateSeq
				found = true
			}
		}
		// Active acquisitions retain the requirement after its history entry expires.
		if il := r.Find(oldest); il != nil {
			il.RequireFullState()
		}
		delete(r.replayFallbackRequired, oldest)
	}
	r.replayFallbackRequired[hash] = seq
}

// Caller holds acquisitionMu.
func (r *acquisitionRegistry) restoreReplayFallbackLocked(il *inbound.Ledger) {
	if !il.FullStateRequired() || r.stoppedForShutdown() {
		return
	}
	r.requireReplayFullStateLocked(il.Seq(), il.Hash())
}

// Caller holds acquisitionMu.
func (r *acquisitionRegistry) discardInboundAcquisitionLocked(il *inbound.Ledger) bool {
	if !r.DiscardExpected(il) {
		return false
	}
	r.restoreReplayFallbackLocked(il)
	return true
}
