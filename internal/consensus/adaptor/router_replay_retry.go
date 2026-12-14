package adaptor

import (
	"slices"
	"time"
)

type replayAvailability uint8

const (
	availabilityNone replayAvailability = iota
	availabilityPending
	availabilityRetrying
	availabilityExhausted
)

type standardReplayFailureClass uint8

const (
	standardReplayFailureNone standardReplayFailureClass = iota
	standardReplayFailureAvailability
	standardReplayFailureInvalidData
	standardReplayFailurePersistence
	standardReplayFailureExecution
)

const (
	standardReplayAvailabilityRetryLimit uint8 = 3
	standardReplayAvailabilityWaitWindow       = standardReplayProgressWindow
)

var standardReplayAvailabilityRetryDelays = [...]time.Duration{
	time.Second,
	2 * time.Second,
	4 * time.Second,
}

type standardReplayAvailabilityRetryResult uint8

const (
	standardReplayAvailabilityRetryNone standardReplayAvailabilityRetryResult = iota
	standardReplayAvailabilityRetryWaiting
	standardReplayAvailabilityRetryStarted
	standardReplayAvailabilityRetryExhausted
)

func (p *replayPipeline) hasAvailabilityBlockLocked() bool {
	if !p.phase.isActive() || p.replacement != nil {
		return false
	}
	entry := p.entries[p.anchorSeq+1]
	return entry != nil && entry.failureClass == standardReplayFailureAvailability && entry.availability != availabilityNone
}

func (r *acquisitionRecovery) availabilityHeadLocked() *standardReplayEntry {
	if !r.replay.phase.canReplay() {
		return nil
	}
	entry := r.replay.entries[r.replay.anchorSeq+1]
	if entry == nil || entry.generation != r.replay.generation ||
		entry.seq != r.replay.anchorSeq+1 || entry.acquisition != nil ||
		entry.availability != availabilityPending ||
		!entry.readyAt.IsZero() {
		return nil
	}
	return entry
}

func (r *acquisitionRecovery) retryAvailability(now time.Time) standardReplayAvailabilityRetryResult {
	if r.stoppedForShutdown() {
		return standardReplayAvailabilityRetryNone
	}
	r.acquisitionMu.Lock()
	entry := r.availabilityHeadLocked()
	if entry == nil {
		r.acquisitionMu.Unlock()
		return standardReplayAvailabilityRetryNone
	}
	if entry.availabilityRetries >= standardReplayAvailabilityRetryLimit {
		entry.availability = availabilityExhausted
		entry.availabilityNextRetryAt = time.Time{}
		r.acquisitionMu.Unlock()
		return standardReplayAvailabilityRetryExhausted
	}
	if entry.availabilityDeadlineAt.IsZero() {
		entry.availabilityDeadlineAt = now.Add(standardReplayAvailabilityWaitWindow)
		entry.availabilityNextRetryAt = now.Add(standardReplayAvailabilityRetryDelays[entry.availabilityRetries])
	}
	if !entry.availabilityNextRetryAt.IsZero() && now.Before(entry.availabilityNextRetryAt) {
		r.acquisitionMu.Unlock()
		return standardReplayAvailabilityRetryWaiting
	}
	if !entry.availabilityDeadlineAt.IsZero() && !now.Before(entry.availabilityDeadlineAt) {
		entry.availability = availabilityExhausted
		entry.availabilityNextRetryAt = time.Time{}
		r.acquisitionMu.Unlock()
		return standardReplayAvailabilityRetryExhausted
	}
	if r.acquisition == nil {
		r.acquisitionMu.Unlock()
		return standardReplayAvailabilityRetryWaiting
	}

	tried := append([]uint64(nil), entry.availabilityTriedPeers...)
	var peerID uint64
	for _, candidate := range r.acquisition.SelectLedgerPeers(entry.hash, entry.seq, tried, 1) {
		if candidate != 0 && !slices.Contains(tried, candidate) {
			peerID = candidate
			break
		}
	}
	if peerID == 0 {
		for _, candidate := range r.acquisition.SelectLedgerPeers(entry.hash, entry.seq, nil, 1) {
			if candidate != 0 {
				peerID = candidate
				break
			}
		}
	}
	if peerID == 0 {
		r.acquisitionMu.Unlock()
		return standardReplayAvailabilityRetryWaiting
	}

	il, _ := r.admission.startTransactionOnlyLocked(entry.seq, entry.hash, peerID)
	if il == nil || !il.TransactionOnly() {
		r.unlockAcquisition()
		return standardReplayAvailabilityRetryWaiting
	}
	entry.acquisition = il
	entry.peerID = peerID
	entry.requestedAt = now
	entry.availability = availabilityRetrying
	entry.availabilityRetries++
	entry.availabilityNextRetryAt = time.Time{}
	entry.availabilityTriedPeers = appendUniquePeers(entry.availabilityTriedPeers, il.Peers()...)
	entry.availabilityTriedPeers = appendUniquePeer(entry.availabilityTriedPeers, peerID)
	r.logger.Debug("retrying unavailable replay head", "generation", entry.generation,
		"anchor_seq", r.replay.anchorSeq, "seq", entry.seq, "peer", peerID,
		"attempt", entry.availabilityRetries, "retained_entries", len(r.replay.entries))
	r.unlockAcquisition()
	return standardReplayAvailabilityRetryStarted
}

func (r *acquisitionRecovery) exhaustedHead() (uint64, uint32, [32]byte, uint64, bool) {
	r.acquisitionMu.Lock()
	defer r.acquisitionMu.Unlock()
	if !r.replay.phase.canReplay() {
		return 0, 0, [32]byte{}, 0, false
	}
	entry := r.replay.entries[r.replay.anchorSeq+1]
	if entry == nil || entry.generation != r.replay.generation ||
		entry.seq != r.replay.anchorSeq+1 || entry.failureClass != standardReplayFailureAvailability ||
		entry.availability != availabilityExhausted || entry.acquisition != nil {
		return 0, 0, [32]byte{}, 0, false
	}
	return entry.generation, entry.seq, entry.hash, entry.peerID, true
}

func (r *acquisitionRecovery) availabilityRetryActiveLocked(now time.Time) bool {
	if !r.replay.phase.isActive() {
		return false
	}
	entry := r.replay.entries[r.replay.anchorSeq+1]
	if entry == nil || entry.failureClass != standardReplayFailureAvailability || (entry.availability != availabilityPending && entry.availability != availabilityRetrying) {
		return false
	}
	return !entry.availabilityDeadlineAt.IsZero() && now.Before(entry.availabilityDeadlineAt)
}

func appendUniquePeers(peers []uint64, additions ...uint64) []uint64 {
	for _, peerID := range additions {
		peers = appendUniquePeer(peers, peerID)
	}
	return peers
}

func (e *standardReplayEntry) resetAvailability() {
	e.availability = availabilityNone
	e.availabilityRetries = 0
	e.availabilityNextRetryAt = time.Time{}
	e.availabilityDeadlineAt = time.Time{}
	e.availabilityTriedPeers = nil
}
