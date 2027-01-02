package service

import (
	"fmt"
	"slices"

	"github.com/LeJamon/go-xrpl/internal/ledger"
)

// GetCachedLedgerByHash is an opportunistic, memory-only scheduling lookup.
// It never loads storage, refreshes canonical validation flags, or waits for a
// history writer. A miss says nothing about durable availability: asynchronous
// acquisition/admission must still reuse and verify locally stored data.
// The result is not a state-completeness or canonicality proof.
func (s *Service) GetCachedLedgerByHash(hash [32]byte) (*ledger.Ledger, bool) {
	if s == nil || !s.historyComponent.mu.TryRLock() {
		return nil, false
	}
	defer s.historyComponent.mu.RUnlock()
	return s.cachedLedgerByHashLocked(hash)
}

// HeldLedgerByHash includes downloaded ledgers awaiting adoption.
func (s *Service) HeldLedgerByHash(hash [32]byte) (*ledger.Ledger, bool) {
	if s == nil {
		return nil, false
	}
	s.heldMu.RLock()
	defer s.heldMu.RUnlock()
	return s.cachedLedgerByHashLocked(hash)
}

func (s *Service) cachedLedgerByHashLocked(hash [32]byte) (*ledger.Ledger, bool) {
	if seq, ok := s.ledgerByHash[hash]; ok {
		if l := s.ledgerHistory[seq]; l != nil {
			return l, true
		}
	}
	l := s.persistedLedgers[hash]
	return l, l != nil
}

func (s *historyComponent) ledgerBySequence(seq uint32) *ledger.Ledger {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ledgerHistory[seq]
}

func (s *historyComponent) hashesByRange(minSeq, maxSeq uint32) map[uint32][32]byte {
	hashes := make(map[uint32][32]byte)
	if minSeq > maxSeq {
		return hashes
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for seq := minSeq; ; seq++ {
		if l := s.ledgerHistory[seq]; l != nil {
			hashes[seq] = l.Hash()
		}
		if seq == maxSeq {
			break
		}
	}
	return hashes
}

func (s *Service) ensureCompleteLedgerStateLocked() {
	if s.completedLedgers == nil {
		s.completedLedgers = newCompleteLedgerSet()
	}
	if s.completeLedgerTokens == nil {
		s.completeLedgerTokens = make(map[uint32]uint64)
	}
	if s.completeLedgerHashes == nil {
		s.completeLedgerHashes = make(map[uint32][32]byte)
	}
}

func (s *Service) pruneFailedValidatedLedgersLocked(latestValidatedSeq uint32) {
	if len(s.failedValidatedLedgers) == 0 {
		return
	}
	window := s.ledgerCacheSize()
	cutoff := uint32(0)
	if latestValidatedSeq > window {
		cutoff = latestValidatedSeq - window
	}
	for seq := range s.failedValidatedLedgers {
		if seq < cutoff || (s.completeLedgerFloor != 0 && seq < s.completeLedgerFloor) {
			delete(s.failedValidatedLedgers, seq)
		}
	}
	if len(s.failedValidatedLedgers) > int(window) {
		oldest := ^uint32(0)
		for seq := range s.failedValidatedLedgers {
			oldest = min(seq, oldest)
		}
		delete(s.failedValidatedLedgers, oldest)
	}
}

func (s *Service) trackValidatedPersistence(seq uint32, hash [32]byte, recoverable bool) uint64 {
	s.completeMu.Lock()
	defer s.completeMu.Unlock()
	s.ensureCompleteLedgerStateLocked()
	if failed := s.failedValidatedLedgers[seq].tree; failed != nil && failed.Hash() != hash {
		delete(s.failedValidatedLedgers, seq)
	}
	delete(s.historyLookups, seq)
	s.nextCompleteLedgerToken++
	token := s.nextCompleteLedgerToken
	s.completeLedgerTokens[seq] = token
	s.completeLedgerHashes[seq] = hash
	s.historyOnlyLedgers.remove(seq)
	if recoverable && seq >= s.completeLedgerFloor {
		s.completedLedgers.add(seq)
	} else {
		s.completedLedgers.remove(seq)
		if seq >= s.completeLedgerFloor {
			s.historyOnlyLedgers.add(seq)
		}
	}
	return token
}

func (s *Service) removeCoverageLocked(seq uint32) {
	delete(s.completeLedgerTokens, seq)
	delete(s.completeLedgerHashes, seq)
	s.completedLedgers.remove(seq)
	s.historyOnlyLedgers.remove(seq)
}

func (s *Service) recordPersistOutcome(seq uint32, success bool) {
	s.completeMu.Lock()
	defer s.completeMu.Unlock()
	if success {
		s.persistFailures = 0
	} else {
		s.persistFailures++
		s.lastFailedPersist = seq
	}
}

func (s *Service) recordValidatedPersistence(seq uint32, token uint64, success bool) {
	s.recordValidatedPersistenceForLedger(seq, token, success, nil)
}

func (s *Service) recordValidatedPersistenceForLedger(seq uint32, token uint64, success bool, l *ledger.Ledger) {
	s.completeMu.Lock()
	defer s.completeMu.Unlock()
	s.ensureCompleteLedgerStateLocked()
	if s.completeLedgerTokens[seq] != token {
		return
	}
	if !success || seq < s.completeLedgerFloor {
		historyOnly := s.historyOnlyLedgers.contains(seq)
		s.removeCoverageLocked(seq)
		if seq < s.completeLedgerFloor {
			delete(s.failedValidatedLedgers, seq)
		} else if l != nil {
			if s.failedValidatedLedgers == nil {
				s.failedValidatedLedgers = make(map[uint32]failedValidatedLedger)
			}
			s.failedValidatedLedgers[seq] = failedValidatedLedger{tree: l, historyOnly: historyOnly}
			s.pruneFailedValidatedLedgersLocked(seq)
		}
		return
	}
	delete(s.completeLedgerTokens, seq)
	delete(s.failedValidatedLedgers, seq)
}

// invalidateCompleteLedger removes seq and prevents already-queued persistence
// work for the invalidated fork from adding it back.
func (s *Service) invalidateCompleteLedger(seq uint32) {
	s.persistMu.Lock()
	if job := s.validatedPersistJobs[seq]; job != nil {
		job.canceled.Store(true)
	}
	delete(s.validatedPersistJobs, seq)
	s.completeMu.Lock()
	s.ensureCompleteLedgerStateLocked()
	s.removeCoverageLocked(seq)
	delete(s.failedValidatedLedgers, seq)
	s.completeMu.Unlock()
	s.persistMu.Unlock()
	s.invalidatePersistedValidatedTip(seq, seq)
}

// A relational write owns its ledger until completion. Evicting a cached
// tree must not cancel the write or make its transaction rows disappear.
func (s *Service) evictLedgerWrite(l *ledger.Ledger) {
	seq, hash := l.Sequence(), l.Hash()
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.completeMu.Lock()
	defer s.completeMu.Unlock()
	trackedHash, tracked := s.completeLedgerHashes[seq]
	if tracked && trackedHash != hash {
		return
	}
	if failed := s.failedValidatedLedgers[seq]; failed.tree != nil && failed.tree.Hash() == hash {
		if s.nodeStore != nil && s.shamapFamily != nil {
			return
		}
		failed.historyOnly = true
		s.failedValidatedLedgers[seq] = failed
	}
	_, pending := s.completeLedgerTokens[seq]
	complete := s.completedLedgers != nil && s.completedLedgers.contains(seq)
	if !tracked && !complete && !pending {
		return
	}
	if tracked && s.nodeStore != nil && s.shamapFamily != nil &&
		(s.historyOnlyLedgers.contains(seq) || (complete && (!pending || s.relationalDB != nil))) {
		return
	}
	if tracked && s.relationalDB != nil && seq >= s.completeLedgerFloor {
		s.completedLedgers.remove(seq)
		s.historyOnlyLedgers.add(seq)
		return
	}
	// For an undurable eviction, FIFO cleanup follows any in-flight tip
	// write and precedes subsequently queued replacements.
	if job := s.validatedPersistJobs[seq]; job != nil && (job.l == nil || job.l.Hash() == hash) {
		job.canceled.Store(true)
		delete(s.validatedPersistJobs, seq)
	}
	s.ensureCompleteLedgerStateLocked()
	s.removeCoverageLocked(seq)
	if s.nodeStore != nil {
		s.persistQueue = append(s.persistQueue, &persistJob{
			evictedTip: &evictedLedgerTip{sequence: seq, hash: hash},
		})
		s.signalPersistLocked()
	}
}

func (s *Service) invalidateCompleteLedgerHash(seq uint32, hash [32]byte) {
	s.persistMu.Lock()
	job := s.validatedPersistJobs[seq]
	hasReplacement := job != nil && job.l != nil && job.l.Hash() != hash
	if job != nil && !hasReplacement {
		job.canceled.Store(true)
		delete(s.validatedPersistJobs, seq)
	}
	s.completeMu.Lock()
	s.ensureCompleteLedgerStateLocked()
	if failed := s.failedValidatedLedgers[seq].tree; failed != nil && failed.Hash() == hash {
		delete(s.failedValidatedLedgers, seq)
	}
	if s.completeLedgerHashes[seq] == hash {
		s.removeCoverageLocked(seq)
	}
	s.completeMu.Unlock()
	s.persistMu.Unlock()
	s.invalidatePersistedValidatedTipHash(seq, hash)
}

func (s *Service) invalidateCompleteLedgerRange(start, end uint32) {
	if start > end {
		return
	}
	s.persistMu.Lock()
	for seq, job := range s.validatedPersistJobs {
		if seq >= start && seq <= end {
			job.canceled.Store(true)
			delete(s.validatedPersistJobs, seq)
		}
	}
	s.completeMu.Lock()
	s.ensureCompleteLedgerStateLocked()
	for seq := range s.completeLedgerTokens {
		if seq >= start && seq <= end {
			delete(s.completeLedgerTokens, seq)
		}
	}
	for seq := range s.completeLedgerHashes {
		if seq >= start && seq <= end {
			delete(s.completeLedgerHashes, seq)
		}
	}
	for seq := range s.failedValidatedLedgers {
		if seq >= start && seq <= end {
			delete(s.failedValidatedLedgers, seq)
		}
	}
	s.completedLedgers.removeRange(start, end)
	s.historyOnlyLedgers.removeRange(start, end)
	s.completeMu.Unlock()
	s.persistMu.Unlock()
	s.invalidatePersistedValidatedTip(start, end)
}

func (s *Service) belowRetentionFloor(seq uint32) bool {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	return seq < s.completeLedgerFloor
}

func (s *Service) clampCompleteLedgers(floor uint32) {
	if floor == 0 {
		return
	}
	s.persistMu.Lock()
	s.completeMu.Lock()
	defer s.persistMu.Unlock()
	defer s.completeMu.Unlock()
	s.ensureCompleteLedgerStateLocked()
	if floor <= s.completeLedgerFloor {
		return
	}
	s.completeLedgerFloor = floor
	oldest := floor
	if s.durableCompleteLocked(floor - 1) {
		// The floor bounds acquisition; the ledger just below it stays readable.
		oldest--
	}
	for seq, job := range s.validatedPersistJobs {
		if seq < oldest {
			job.canceled.Store(true)
			delete(s.validatedPersistJobs, seq)
		}
	}
	for seq := range s.completeLedgerTokens {
		if seq < oldest {
			delete(s.completeLedgerTokens, seq)
		}
	}
	for seq := range s.completeLedgerHashes {
		if seq < oldest {
			delete(s.completeLedgerHashes, seq)
		}
	}
	for seq := range s.failedValidatedLedgers {
		if seq < oldest {
			delete(s.failedValidatedLedgers, seq)
		}
	}
	s.completedLedgers.removeRange(0, oldest-1)
	s.historyOnlyLedgers.removeRange(0, oldest-1)
}

func (s *Service) durableCompleteLocked(seq uint32) bool {
	_, hasHash := s.completeLedgerHashes[seq]
	_, pending := s.completeLedgerTokens[seq]
	return hasHash && !pending && s.completedLedgers != nil && s.completedLedgers.contains(seq)
}

func (s *Service) savedHistoryOnlyLocked(seq uint32, hash [32]byte) bool {
	_, pending := s.completeLedgerTokens[seq]
	return !pending && s.historyOnlyLedgers.contains(seq) && s.completeLedgerHashes[seq] == hash
}

func (s *Service) ledgerBelowFloor() (seq uint32, hash [32]byte, ok bool) {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	if s.completeLedgerFloor == 0 || !s.durableCompleteLocked(s.completeLedgerFloor-1) {
		return 0, [32]byte{}, false
	}
	seq = s.completeLedgerFloor - 1
	return seq, s.completeLedgerHashes[seq], true
}

func (s *Service) hasCompleteLedger(l *ledger.Ledger) bool {
	return l != nil && s.HasCompleteLedgerHash(l.Sequence(), l.Hash())
}

func (s *Service) hasHistoryWrite(l *ledger.Ledger) bool {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	return s.hasHistoryWriteLocked(l)
}

func (s *Service) hasHistoryWriteLocked(l *ledger.Ledger) bool {
	if l == nil {
		return false
	}
	hash, tracked := s.completeLedgerHashes[l.Sequence()]
	if !tracked || hash != l.Hash() {
		return false
	}
	return (s.completedLedgers != nil && s.completedLedgers.contains(l.Sequence())) ||
		(l.IsValidated() && s.historyOnlyLedgers.contains(l.Sequence()))
}

func (s *Service) historyHashMismatch(seq uint32, expected [32]byte) bool {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	if hash, tracked := s.completeLedgerHashes[seq]; tracked {
		return hash != expected
	}
	return s.completedLedgers != nil && s.completedLedgers.contains(seq)
}

// hasDurableCompleteLedger reports whether the ledger's persistence token has
// completed. trackValidatedPersistence adds a ledger to completedLedgers before
// its writes finish so duplicate jobs can be coalesced; a recovery base must
// wait for the token to leave completeLedgerTokens as well.
func (s *Service) hasDurableCompleteLedger(l *ledger.Ledger) bool {
	if l == nil {
		return false
	}
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	if s.completedLedgers == nil || !s.completedLedgers.contains(l.Sequence()) {
		return false
	}
	if _, pending := s.completeLedgerTokens[l.Sequence()]; pending {
		return false
	}
	return s.completeLedgerHashes[l.Sequence()] == l.Hash()
}

// HasCompleteLedger reports whether seq belongs to the completed-ledger set.
func (s *Service) HasCompleteLedger(seq uint32) bool {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	return s.completedLedgers != nil && s.completedLedgers.contains(seq)
}

// HasCompleteLedgerHash requires the exact verified ledger, not just a cached
// header or a different fork at the same sequence. Backfill uses it to skip work.
func (s *Service) HasCompleteLedgerHash(seq uint32, hash [32]byte) bool {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	completeHash, ok := s.completeLedgerHashes[seq]
	return ok && completeHash == hash && s.completedLedgers != nil && s.completedLedgers.contains(seq)
}

// HasSavedHistoryOnly reports an exact, finished history write whose state
// cannot be recovered independently from storage.
func (s *Service) HasSavedHistoryOnly(seq uint32, hash [32]byte) bool {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	return s.savedHistoryOnlyLocked(seq, hash)
}

// NewestMissingLedger skips pending and saved history so backfill can
// reach older gaps even when an intervening tree cannot be reloaded.
func (s *Service) NewestMissingLedger(below uint32) (uint32, bool) {
	_, history, _ := s.ledgerCoverage()
	return history.prevMissing(below, 1)
}

func (s *Service) CompleteLedgerBelow(seq uint32) (uint32, bool) {
	_, history, _ := s.ledgerCoverage()
	return history.prevPresent(seq)
}

// ValidatedPersistFailures reports how many validated-ledger persists have
// failed since the last success, and the most recent failed sequence.
func (s *Service) ValidatedPersistFailures() (consecutive, lastFailed uint32) {
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	return s.persistFailures, s.lastFailedPersist
}

// A SQL-only service keeps transaction history after the last in-memory
// copy of a ledger is evicted. Only the indexed range includes those rows.
func (s *Service) ledgerCoverage() (live, indexed completeLedgerSet, pending []uint32) {
	s.historyComponent.mu.RLock()
	defer s.historyComponent.mu.RUnlock()
	s.completeMu.RLock()
	defer s.completeMu.RUnlock()
	if s.completedLedgers != nil {
		live.ranges = slices.Clone(s.completedLedgers.ranges)
	}
	backed := s.nodeStore != nil && s.shamapFamily != nil
	if !backed && len(s.historyOnlyLedgers.ranges) != 0 {
		for seq, l := range s.ledgerHistory {
			if s.historyOnlyLedgers.contains(seq) && s.hasHistoryWriteLocked(l) {
				live.add(seq)
			}
		}
	}
	indexed = live
	if backed || s.relationalDB != nil {
		for _, span := range s.historyOnlyLedgers.ranges {
			indexed.addRange(span.start, span.end)
		}
	}
	if backed {
		live = indexed
	}
	pending = make([]uint32, 0, len(s.completeLedgerTokens))
	for seq := range s.completeLedgerTokens {
		pending = append(pending, seq)
	}
	return live, indexed, pending
}

// evictOldHistoryLocked drops ledgerHistory + tx-index entries outside the
// configured cache window. Caller holds Service.mu and historyComponent.mu.
func (s *Service) evictOldHistoryLocked(latestValidatedSeq uint32) {
	window := s.ledgerCacheSize()
	if latestValidatedSeq <= window {
		return
	}
	cutoff := latestValidatedSeq - window
	s.completeMu.Lock()
	s.pruneFailedValidatedLedgersLocked(latestValidatedSeq)
	s.completeMu.Unlock()
	for seq := range s.ledgerHistory {
		if seq > cutoff {
			continue
		}
		if l := s.ledgerHistory[seq]; l != nil {
			s.evictLedgerWrite(l)
		}
		s.deleteHistoryLocked(seq)
	}
	// The transaction indexes are authoritative for the in-memory lookup
	// window. Sweeping them by sequence avoids reopening an evicted ledger's
	// transaction SHAMap, which may be backed by cold storage.
	for seq := range s.txHashesBySeq {
		if seq <= cutoff {
			s.unindexLedgerTxsLocked(seq)
		}
	}
}

// txHashesBySeq may hold stale hashes. txIndex is authoritative.
// Caller holds historyComponent.mu.
func (s *historyComponent) indexTxLocked(txHash [32]byte, seq uint32) {
	if indexed, ok := s.txIndex[txHash]; ok && indexed == seq {
		return
	}
	s.txIndex[txHash] = seq
	s.txHashesBySeq[seq] = append(s.txHashesBySeq[seq], txHash)
}

// Caller holds historyComponent.mu.
func (s *historyComponent) unindexLedgerTxsLocked(seq uint32) {
	for _, txHash := range s.txHashesBySeq[seq] {
		if indexed, ok := s.txIndex[txHash]; ok && indexed == seq {
			delete(s.txIndex, txHash)
			delete(s.txPositionIndex, txHash)
		}
	}
	delete(s.txHashesBySeq, seq)
}

// putHistoryLocked installs l into ledgerHistory, keeping the by-hash index in
// sync. Caller holds historyComponent.mu.
func (s *historyComponent) putHistoryLocked(l *ledger.Ledger) {
	seq, hash := l.Sequence(), l.Hash()
	old := s.ledgerHistory[seq]
	var previous [32]byte
	if old != nil {
		previous = old.Hash()
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if old != nil {
		delete(s.ledgerByHash, previous)
	}
	s.ledgerHistory[seq] = l
	s.ledgerByHash[hash] = seq
}

// deleteHistoryLocked removes seq from ledgerHistory and the by-hash index.
// Caller holds historyComponent.mu.
func (s *historyComponent) deleteHistoryLocked(seq uint32) {
	if old, ok := s.ledgerHistory[seq]; ok {
		hash := old.Hash()
		s.heldMu.Lock()
		defer s.heldMu.Unlock()
		delete(s.ledgerByHash, hash)
		delete(s.ledgerHistory, seq)
	}
}

func (s *Service) cachePersistedLedgerLocked(l *ledger.Ledger) {
	hash := l.Hash()
	existing := s.persistedLedgers[hash]
	if existing != nil && existing.IsValidated() && !l.IsValidated() {
		return
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	s.persistedLedgers[hash] = l
	if existing != nil {
		return
	}
	s.persistedLedgerFIFO = append(s.persistedLedgerFIFO, hash)
	if len(s.persistedLedgerFIFO) <= int(s.ledgerCacheSize()) {
		return
	}
	oldest := s.persistedLedgerFIFO[0]
	s.persistedLedgerFIFO = s.persistedLedgerFIFO[1:]
	delete(s.persistedLedgers, oldest)
}

// caps the pending-validation stash so a node that never reaches quorum can't
// leak memory; 256 ≈ 13min at 3s close, enough to cover catch-up (issue #395)
const pendingValidationMaxLen = 256

// stashPendingValidationLocked stashes an accepted event by hash for later
// event sink dispatch on full validation, LRU-evicting at the cap.
// Caller must hold s.mu.
func (s *Service) stashPendingValidationLocked(hash [32]byte, event *LedgerAcceptedEvent) {
	if _, exists := s.pendingValidation[hash]; !exists {
		s.pendingValidationOrder = append(s.pendingValidationOrder, hash)
	}
	s.pendingValidation[hash] = event

	for len(s.pendingValidationOrder) > pendingValidationMaxLen {
		oldest := s.pendingValidationOrder[0]
		s.pendingValidationOrder = s.pendingValidationOrder[1:]
		// Cap-eviction drops an event that may later reach quorum (no rippled
		// equivalent); warn so a stuck-validation issue is visible.
		if s.logger != nil {
			s.logger.Warn("pendingValidation LRU drop — event lost for this ledger hash",
				"hash", fmt.Sprintf("%x", oldest[:8]),
				"cap", pendingValidationMaxLen,
			)
		}
		delete(s.pendingValidation, oldest)
	}
}

func (s *Service) retainValidationCandidateLocked(l *ledger.Ledger) {
	seq := l.Sequence()
	if _, exists := s.validationCandidates[seq]; !exists {
		s.validationCandidateOrder = append(s.validationCandidateOrder, seq)
	}
	s.validationCandidates[seq] = l
	for len(s.validationCandidateOrder) > pendingValidationMaxLen {
		oldest := s.validationCandidateOrder[0]
		s.validationCandidateOrder = s.validationCandidateOrder[1:]
		delete(s.validationCandidates, oldest)
	}
}

func (s *Service) drainValidationCandidateLocked(seq uint32, hash [32]byte) {
	l := s.validationCandidates[seq]
	if l == nil || l.Hash() != hash {
		return
	}
	s.dropValidationCandidateLocked(seq)
}

func (s *Service) dropValidationCandidateLocked(seq uint32) {
	delete(s.validationCandidates, seq)
	for i, candidateSeq := range s.validationCandidateOrder {
		if candidateSeq == seq {
			s.validationCandidateOrder = append(
				s.validationCandidateOrder[:i],
				s.validationCandidateOrder[i+1:]...,
			)
			break
		}
	}
}

func (s *Service) dropValidationCandidateRangeLocked(first, keepSeq uint32, keepHash [32]byte) {
	for seq, candidate := range s.validationCandidates {
		if seq < first || (seq == keepSeq && candidate.Hash() == keepHash) {
			continue
		}
		s.dropValidationCandidateLocked(seq)
		s.drainPendingValidationLocked(candidate.Hash())
	}
}

// drainPendingValidationLocked removes and returns the stashed event for hash,
// or nil. Caller must hold s.mu.
func (s *Service) drainPendingValidationLocked(hash [32]byte) *LedgerAcceptedEvent {
	event, ok := s.pendingValidation[hash]
	if !ok {
		return nil
	}
	delete(s.pendingValidation, hash)
	for i, h := range s.pendingValidationOrder {
		if h == hash {
			s.pendingValidationOrder = append(s.pendingValidationOrder[:i], s.pendingValidationOrder[i+1:]...)
			break
		}
	}
	return event
}
