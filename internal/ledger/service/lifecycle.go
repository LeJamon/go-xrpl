package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledgertime"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
)

// AcceptLedger closes the open ledger and opens a new one (the ledger_accept RPC;
// standalone only). Pending txs are re-applied in CanonicalTXSet order on a fresh
// copy of the LCL.
func (s *Service) AcceptLedger(ctx context.Context) (uint32, error) {
	return s.acceptLedgerAt(ctx, time.Time{})
}

// acceptLedgerAt lets replay tests keep close_time byte-identical without
// exposing deterministic clock control through the RPC service or wire.
func (s *Service) acceptLedgerAt(ctx context.Context, explicitCloseTime time.Time) (sequence uint32, retErr error) {
	var onBlock func()
	defer func() {
		if onBlock != nil {
			onBlock()
		}
	}()
	unlBlocked := s.amendmentUNLBlocked()
	if s.config.Standalone && ctx.Err() == nil {
		s.RetryHeldTransactions()
	}
	releaseAdmission, err := s.acquireLedgerWork(ctx)
	if err != nil {
		return 0, err
	}
	defer releaseAdmission()
	var failedParent *ledger.Ledger
	defer func() {
		if failedParent != nil {
			s.recordExecutionStateFailure(ctx, failedParent, retErr)
		}
	}()
	if _, err := s.lockOpenLedgerIfRunningTimed(ctx, openLedgerConsensus); err != nil {
		return 0, err
	}
	defer s.openLedgerMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyComponent.mu.Lock()
	defer s.historyComponent.mu.Unlock()

	if s.ReplayBlocked() {
		return 0, replayfault.ErrBlocked
	}
	if !s.config.Standalone {
		return 0, svcerr.ErrNotStandalone
	}

	if s.openLedger == nil {
		return 0, svcerr.ErrNoOpenLedger
	}

	if s.closedLedger == nil {
		return 0, svcerr.ErrNoClosedLedger
	}

	closeTime := explicitCloseTime
	if closeTime.IsZero() {
		resolution := time.Duration(s.currentOpenLedgerLocked().CloseTimeResolution()) * time.Second
		closeTime = ledgertime.EffectiveCloseTime(time.Now(), resolution, s.closedLedger.CloseTime())
	}

	// Re-apply pending in canonical order on a fresh ledger built from the LCL.
	var retriableTxs []openledger.PendingTx
	closed, replayed, err := s.applyStartupReplayLocked(ctx)
	if err != nil {
		failedParent = s.closedLedger
		return 0, err
	}
	if replayed {
		retriableTxs = append(retriableTxs, s.pendingTxs...)
	} else {
		pending := s.pendingTxs
		if s.openLedgerView != nil {
			pending, err = s.openLedgerView.CurrentTransactions(ctx)
			if err != nil {
				return 0, fmt.Errorf("collect open transactions for close: %w", err)
			}
		}
		if len(pending) == 0 {
			closed, err = s.currentOpenLedgerLocked().MutableSnapshotUnflushed()
			if err != nil {
				return 0, fmt.Errorf("snapshot open ledger for close: %w", err)
			}
			if err := s.applyFlagLedgerNegativeUNL(closed); err != nil {
				return 0, err
			}
		} else {
			closed, retriableTxs, err = s.buildClosedLedgerLocked(ctx, pending, closeTime, s.config.Standalone)
			if err != nil {
				failedParent = s.closedLedger
				return 0, err
			}
		}
	}

	if !replayed {
		if err := closed.Close(closeTime, 0); err != nil {
			return 0, fmt.Errorf("failed to close ledger: %w", err)
		}
	}

	// Standalone validates immediately.
	if !closed.IsValidated() {
		if err := closed.SetValidated(); err != nil {
			return 0, fmt.Errorf("failed to validate ledger: %w", err)
		}
	}
	closedSeq := closed.Sequence()
	closedLedgerHash := closed.Hash()
	stagedResults, err := stageTransactionResultsContext(ctx, closed, closedSeq, closedLedgerHash)
	if err != nil {
		return 0, fmt.Errorf("collect transaction results: %w", err)
	}
	newOpen, err := s.prepareNewOpenLedgerLocked(ctx, closed, retriableTxs)
	if err != nil {
		return 0, err
	}
	s.pendingTxs = nil
	if replayed {
		s.startupReplay = nil
	}

	// Persist best-effort: a persistence failure must not be fatal — treating it
	// so would diverge from rippled and risk forks on transient DB issues.
	// The open-view commit has begun; retain ownership through durability.
	if err := s.persistValidatedLedger(context.WithoutCancel(ctx), closed, true); err != nil {
		s.logger.Error("failed to persist closed ledger; chain advance continues",
			"seq", closed.Sequence(), "err", err)
	}

	s.closedLedger = closed
	s.validatedLedger = closed
	s.validatedSignTime = closed.CloseTime()
	s.putHistoryLocked(closed)
	s.evictOldHistoryLocked(closedSeq)
	s.openLedger = newOpen
	onBlock = s.recordFeatureActivations(stagedResults)
	// Fold the validated ledger into the amendment table.
	s.syncTable(s.validatedLedger, false, unlBlocked)

	s.commitTransactionResultsLocked(stagedResults)
	if s.localTxs != nil {
		if err := s.localTxs.Sweep(closed); err != nil {
			s.logger.Warn("failed to sweep local transactions", "ledger_seq", closedSeq, "err", err)
		}
	}
	var txResults []TransactionResultEvent
	if s.hasEventSink() {
		txResults = stagedResults.results
	}

	s.dispatchLedgerEvent(&LedgerAcceptedEvent{
		LedgerInfo:         ledgerInfo(closed),
		Ledger:             s.closedLedger,
		TransactionResults: txResults,
	})

	s.logger.Info("Ledger accepted",
		"sequence", closedSeq,
		"hash", fmt.Sprintf("%x", closedLedgerHash[:8]),
		"txs", len(txResults),
	)

	return closedSeq, nil
}

// applyFlagLedgerNegativeUNL applies the pending NegativeUNL transition on a
// flag ledger; skipping it on the local close path forks account_hash from the
// network.
func (s *Service) applyFlagLedgerNegativeUNL(l *ledger.Ledger) error {
	if !protocol.IsFlagLedger(l.Sequence()) {
		return nil
	}
	if err := l.UpdateNegativeUNL(); err != nil {
		return fmt.Errorf("flag-ledger updateNegativeUNL: %w", err)
	}
	return nil
}

func (s *Service) buildClosedLedgerLocked(ctx context.Context, pending []openledger.PendingTx, closeTime time.Time, skipSigVerify bool) (*ledger.Ledger, []openledger.PendingTx, error) {
	salt, err := openledger.ComputeSalt(pending)
	if err != nil {
		return nil, nil, err
	}
	return s.buildClosedLedger(ctx, s.closedLedger, pending, salt, closeTime, skipSigVerify, nil)
}

func (s *Service) buildClosedLedger(ctx context.Context, parent *ledger.Ledger, pending []openledger.PendingTx, salt [32]byte, closeTime time.Time, skipSigVerify bool, applyDuration *time.Duration) (*ledger.Ledger, []openledger.PendingTx, error) {
	return s.buildClosedLedgerWithOwnership(ctx, parent, pending, salt, closeTime, skipSigVerify, applyDuration, false)
}

func (s *Service) buildClosedLedgerWithOwnership(ctx context.Context, parent *ledger.Ledger, pending []openledger.PendingTx, salt [32]byte, closeTime time.Time, skipSigVerify bool, applyDuration *time.Duration, owned bool) (*ledger.Ledger, []openledger.PendingTx, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	openledger.CanonicalSort(pending, salt)

	freshLedger, err := ledger.NewOpenForBuildContext(ctx, parent, closeTime)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create fresh ledger for close: %w", err)
	}

	// On a flag ledger the NegativeUNL transition must be applied before any txs.
	if err := s.applyFlagLedgerNegativeUNL(freshLedger); err != nil {
		return nil, nil, err
	}

	baseFee, reserveBase, reserveIncrement, err := readFeesFromLedgerContext(ctx, parent)
	if err != nil {
		return nil, nil, fmt.Errorf("read parent fee settings: %w", err)
	}
	applyCfg := openledger.ApplyConfig{
		BaseFee:                   baseFee,
		ReserveBase:               reserveBase,
		ReserveIncrement:          reserveIncrement,
		LedgerSequence:            freshLedger.Sequence(),
		NetworkID:                 s.config.NetworkID,
		ParentCloseTime:           parentCloseTimeRippleEpoch(parent),
		ApplicationCloseTime:      protocol.ToRippleTime(freshLedger.CloseTime()),
		ApplicationCloseTimeSet:   true,
		Logger:                    s.config.Logger,
		SkipSignatureVerification: skipSigVerify,
		// tec under certainRetry holds for retry, commits on the final pass.
		Mode:  openledger.BuildLedgerMode,
		Rules: parent.Rules(),
	}

	applyStarted := time.Now()
	if applyDuration != nil {
		defer func() { *applyDuration = time.Since(applyStarted) }()
	}
	var retriableTxs []openledger.PendingTx
	apply := openledger.ApplyTxsContext
	if owned {
		apply = openledger.ApplyOwnedTxsContext
	}
	if err := apply(ctx, freshLedger, pending, &retriableTxs, applyCfg); err != nil {
		return nil, nil, fmt.Errorf("openledger.ApplyTxs: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return freshLedger, retriableTxs, nil
}

func (s *Service) prepareNewOpenLedgerLocked(ctx context.Context, closed *ledger.Ledger, retriableTxs []openledger.PendingTx) (*ledger.Ledger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	newOpen, err := ledger.NewOpen(closed, time.Now())
	if err != nil {
		return nil, fmt.Errorf("failed to create new open ledger: %w", err)
	}
	if err := s.acceptStandaloneOpenLedgerLocked(ctx, closed, retriableTxs); err != nil {
		return nil, err
	}
	return newOpen, nil
}

func ledgerInfo(closed *ledger.Ledger) *LedgerInfo {
	return &LedgerInfo{
		Sequence:  closed.Sequence(),
		Hash:      closed.Hash(),
		CloseTime: closed.CloseTime(),
		Validated: closed.IsValidated(),
	}
}

type ancestorHash struct {
	seq   uint32
	hash  [32]byte
	known bool
}

// Resolve older resident ledgers before publication. Historical anchors may
// require disk reads, so only copy the sequence numbers under the history lock.
func (s *Service) ancestorHashes(ctx context.Context, l *ledger.Ledger) []ancestorHash {
	seq := l.Sequence()
	if seq == 0 {
		return nil
	}
	hashes, err := l.SkipListHashes()
	if err != nil {
		s.logger.Warn("fixMismatch cannot read the skip list", "seq", seq, "err", err)
	}
	if err != nil || len(hashes) == 0 || uint32(len(hashes)) > seq || hashes[len(hashes)-1] != l.ParentHash() {
		hashes = [][32]byte{l.ParentHash()}
	}
	first := seq - uint32(len(hashes))
	var older []uint32
	s.historyComponent.mu.RLock()
	for held := range s.ledgerHistory {
		if held < first {
			older = append(older, held)
		}
	}
	s.historyComponent.mu.RUnlock()
	slices.Sort(older)

	ancestors := make([]ancestorHash, 0, len(older)+len(hashes))
	anchors := make(map[[32]byte]canonicalAnchorResult)
	for _, held := range older {
		if ctx.Err() != nil {
			return nil
		}
		hash, ok, err := s.canonicalLedgerHashFromTipCached(ctx, l, held, anchors)
		if err != nil {
			s.logger.Warn("fixMismatch cannot resolve historical ancestor", "seq", held, "adopted_seq", seq, "err", err)
		}
		ancestors = append(ancestors, ancestorHash{seq: held, hash: hash, known: ok && err == nil})
	}
	for i, hash := range hashes {
		ancestors = append(ancestors, ancestorHash{seq: first + uint32(i), hash: hash, known: true})
	}
	return ancestors
}

// fixMismatchLocked purges held ledgers that differ from adopted's ancestors. Caller holds s.mu and historyComponent.mu.
func (s *Service) fixMismatchLocked(adopted *ledger.Ledger, ancestors []ancestorHash) {
	adoptedSeq := adopted.Sequence()
	adoptedHash := adopted.Hash()
	purged := 0
	for _, a := range ancestors {
		seq, ancestor := a.seq, a.hash
		l := s.ledgerHistory[seq]
		// Missing anchors cannot establish a speculative close as an ancestor
		// or overturn a ledger already confirmed by validation.
		if !a.known && (l == nil || l.IsValidated() || s.HasCompleteLedgerHash(seq, l.Hash())) {
			continue
		}
		if l != nil && (!a.known || l.Hash() != ancestor) {
			staleHash := l.Hash()
			if l.IsValidated() {
				s.logger.Error("fixMismatch purged a validated ledger, possible fork detected",
					"seq", seq,
					"hash", fmt.Sprintf("%x", staleHash),
					"adopted_seq", adoptedSeq,
					"adopted_hash", fmt.Sprintf("%x", adoptedHash),
				)
			}
			// Consensus walks parents by hash, so the abandoned chain stays cached.
			s.cachePersistedLedgerLocked(l)
			s.invalidateCompleteLedgerHash(seq, staleHash)
			s.drainValidationCandidateLocked(seq, staleHash)
			s.drainPendingValidationLocked(staleHash)
			s.unindexLedgerTxsLocked(seq)
			s.deleteHistoryLocked(seq)
			purged++
		}
		if a.known && s.historyHashMismatch(seq, ancestor) {
			s.invalidateCompleteLedger(seq)
		}
	}
	if purged != 0 {
		s.logger.Warn("fixMismatch invalidated diverged history",
			"adopted_seq", adoptedSeq,
			"adopted_hash", fmt.Sprintf("%x", adoptedHash[:8]),
			"purged_count", purged,
		)
	}
}

// AcceptConsensusResult closes the open ledger from a consensus-agreed tx set and
// close time. Unlike AcceptLedger it takes the agreed set/time as parameters,
// doesn't require standalone, and does NOT auto-validate (the validation tracker
// does). An ordinary result must build on the current closed ledger.
// disputedBlobs are the round's disputed txs we voted NO on (peer-proposed,
// excluded from the agreed set); they get first crack at the new open ledger,
// ahead of the TxQ.
// The closed ledger and an empty successor are published together. Speculative
// replay completes asynchronously; ingress waits for that replay outside the
// publication gate, while later consensus acceptances can advance the frontier.
func (s *Service) AcceptConsensusResult(ctx context.Context, parent *ledger.Ledger, txBlobs, disputedBlobs [][]byte, closeTime time.Time, closeTimeCorrect bool) (uint32, error) {
	closed, err := s.acceptConsensusResult(ctx, parent, txBlobs, disputedBlobs, closeTime, closeTimeCorrect, 0, nil)
	if err != nil {
		return 0, err
	}
	return closed.Sequence(), nil
}

// SwitchToPreferredLedger installs the complete ledger selected by consensus as
// the canonical closed-ledger frontier before the recovery round starts.
func (s *Service) SwitchToPreferredLedger(parent *ledger.Ledger) error {
	return s.switchToPreferredLedger(parent, nil)
}

func (s *Service) purgeConflictingHistoryLocked(parent *ledger.Ledger) {
	parentSeq := parent.Sequence()
	parentHash := parent.Hash()
	s.dropValidationCandidateRangeLocked(parentSeq, parentSeq, parentHash)
	if s.closedLedger != nil && s.closedLedger.Sequence() >= parentSeq && s.closedLedger.Hash() != parentHash {
		s.cachePersistedLedgerLocked(s.closedLedger)
	}
	if parentSeq != ^uint32(0) {
		s.invalidateCompleteLedgerRange(parentSeq+1, ^uint32(0))
	}
	for seq, existing := range s.ledgerHistory {
		if seq < parentSeq || (seq == parentSeq && existing.Hash() == parentHash) {
			continue
		}
		if seq == parentSeq {
			s.invalidateCompleteLedgerHash(seq, existing.Hash())
		}
		s.unindexLedgerTxsLocked(seq)
		s.deleteHistoryLocked(seq)
	}
}

// SetValidatedLedger marks a ledger validated by consensus and fires any stashed
// event sink. expectedHash guards against forks: if peers validated a
// different hash than we closed at this seq, our ledger is on the wrong fork and
// must NOT be flipped to validated.
func (s *Service) SetValidatedLedger(seq uint32, expectedHash [32]byte) {
	s.SetValidatedLedgerAt(seq, expectedHash, time.Time{})
}

func (s *Service) validatedLedgerEventLocked(l *ledger.Ledger) *LedgerAcceptedEvent {
	s.drainValidationCandidateLocked(l.Sequence(), l.Hash())
	event := s.drainPendingValidationLocked(l.Hash())
	if event == nil {
		return &LedgerAcceptedEvent{
			LedgerInfo: &LedgerInfo{
				Sequence:  l.Sequence(),
				Hash:      l.Hash(),
				CloseTime: l.CloseTime(),
				Validated: true,
			},
			Ledger: l,
		}
	}
	if event.LedgerInfo != nil {
		event.LedgerInfo.Validated = true
	}
	event.Ledger = l
	for i := range event.TransactionResults {
		event.TransactionResults[i].Validated = true
	}
	return event
}

// SetValidatedLedgerAt marks a ledger validated using the trusted-validation
// signing-time median. A zero signing time falls back to the ledger close time.
func (s *Service) SetValidatedLedgerAt(seq uint32, expectedHash [32]byte, signTime time.Time) {
	s.setValidatedLedgerAt(context.Background(), seq, expectedHash, signTime, false)
}

// PromoteStoredValidatedLedgerAt installs and validates a hash-stored acquired
// ledger without changing the closed or open ledger frontiers. The caller must
// establish live trusted-validation quorum before invoking it.
func (s *Service) PromoteStoredValidatedLedgerAt(seq uint32, expectedHash [32]byte, signTime time.Time) {
	s.PromoteStoredValidatedLedgerAtContext(context.Background(), seq, expectedHash, signTime)
}

// PromoteStoredValidatedLedgerAtContext cancels admission when ctx or the
// service stops. The caller must establish live trusted-validation quorum.
func (s *Service) PromoteStoredValidatedLedgerAtContext(ctx context.Context, seq uint32, expectedHash [32]byte, signTime time.Time) {
	s.setValidatedLedgerAt(ctx, seq, expectedHash, signTime, true)
}

func (s *Service) setValidatedLedgerAt(ctx context.Context, seq uint32, expectedHash [32]byte, signTime time.Time, allowStored bool) {
	var onBlock func()
	var notification validatedLedgerNotification
	defer func() {
		if onBlock != nil {
			onBlock()
		}
		notification.notify()
	}()
	workCtx, cancel := s.ledgerWorkContext(ctx)
	defer cancel()
	releaseAdmission, err := s.acquireLedgerWork(workCtx)
	if err != nil {
		return
	}
	defer releaseAdmission()
	if !s.beginValidatedLedgerUpdate() {
		return
	}
	updateFinished := false
	defer func() {
		if !updateFinished {
			s.validationWG.Done()
		}
	}()
	var (
		previousValidated  *ledger.Ledger
		l                  *ledger.Ledger
		fromStored         bool
		loadedStored       *ledger.Ledger
		verifiedTipHash    [32]byte
		historicalVerified bool
		storedVerified     bool
		storedVerifiedHash [32]byte
		storedAncestors    []ancestorHash
		gateHeld           bool
		amendments         *amendment.LedgerUpdate
		unlBlocked         bool
		verifiedAnchor     *amendmentAnchor
		replaceAmendments  bool
	)
	defer func() {
		if gateHeld {
			s.openLedgerMu.Unlock()
		}
	}()
	acquireGateAndRetry := func() error {
		anchor := s.amendmentAnchor
		needQuorumState := anchor != nil && !anchor.haveQuorumState
		s.historyComponent.mu.Unlock()
		s.mu.Unlock()
		if s.amendmentTable != nil && amendments == nil &&
			(previousValidated == nil || seq >= previousValidated.Sequence()) {
			if anchor != nil && verifiedAnchor == nil {
				hash, known, err := s.canonicalLedgerHashFromTip(workCtx, l, anchor.seq)
				if err == nil && known && hash != ([32]byte{}) {
					verifiedAnchor = anchor
					replaceAmendments = hash != anchor.hash
				}
			}
			force := replaceAmendments || (verifiedAnchor == nil && needQuorumState)
			amendments = s.readAmendments(workCtx, l, force)
		}
		unlBlocked = s.amendmentUNLBlocked()
		if _, err := s.lockOpenLedgerIfRunningTimed(workCtx, openLedgerValidation); err != nil {
			return err
		}
		gateHeld = true
		return nil
	}
	applyValidatedAmendments := func() {
		if verifiedAnchor != nil && s.amendmentAnchor == verifiedAnchor {
			s.amendmentTable.ResolveProvisionalLedger(replaceAmendments)
			s.amendmentAnchor = nil
		}
		if s.applyAmendments(l, amendments, unlBlocked) {
			onBlock = s.onAmendmentBlocked
		}
	}
	unlockForLookup := func() {
		s.historyComponent.mu.Unlock()
		s.mu.Unlock()
		if gateHeld {
			s.openLedgerMu.Unlock()
			gateHeld = false
		}
	}
	verifyStoredOutsideLocks := func() (bool, error) {
		if l == nil {
			return false, nil
		}
		hash := l.Hash()
		if storedVerified && storedVerifiedHash == hash {
			return false, nil
		}
		candidate := l
		unlockForLookup()
		if err := s.VerifyDetachedLedger(workCtx, candidate); err != nil {
			return true, err
		}
		storedAncestors = s.ancestorHashes(workCtx, candidate)
		if err := workCtx.Err(); err != nil {
			return true, err
		}
		storedVerified = true
		storedVerifiedHash = hash
		return true, nil
	}
	for {
		s.mu.Lock()
		s.historyComponent.mu.Lock()
		if s.ReplayBlocked() {
			s.historyComponent.mu.Unlock()
			s.mu.Unlock()
			return
		}
		previousValidated = s.validatedLedger
		l, fromStored = s.ledgerHistory[seq], false
		if l != nil {
			if l.Hash() == expectedHash {
				if !gateHeld {
					if err := acquireGateAndRetry(); err != nil {
						return
					}
					continue
				}
				break
			}
			if !allowStored {
				s.historyComponent.mu.Unlock()
				s.mu.Unlock()
				return
			}
		}
		candidate := s.validationCandidates[seq]
		if !allowStored {
			if previousValidated == nil {
				s.historyComponent.mu.Unlock()
				s.mu.Unlock()
				return
			}
			if seq > previousValidated.Sequence() {
				if candidate != nil && candidate.Hash() == expectedHash {
					l = candidate
					if !gateHeld {
						if err := acquireGateAndRetry(); err != nil {
							return
						}
						continue
					}
					break
				}
				s.historyComponent.mu.Unlock()
				s.mu.Unlock()
				return
			}
			tipHash := previousValidated.Hash()
			if !historicalVerified || verifiedTipHash != tipHash {
				tip := previousValidated
				unlockForLookup()
				canonicalHash, ok, err := tip.HashOfSeq(seq)
				if err != nil || !ok || canonicalHash != expectedHash {
					return
				}
				verifiedTipHash = tipHash
				historicalVerified = true
				continue
			}
			if candidate != nil && candidate.Hash() == expectedHash {
				l = candidate
				if !gateHeld {
					if err := acquireGateAndRetry(); err != nil {
						return
					}
					continue
				}
				break
			}
		} else if candidate != nil && candidate.Hash() == expectedHash {
			l = candidate
			fromStored = true
			if !gateHeld {
				if err := acquireGateAndRetry(); err != nil {
					return
				}
				continue
			}
			if verified, err := verifyStoredOutsideLocks(); verified {
				if err != nil {
					s.logger.Warn("stored ledger failed state admission",
						"seq", seq,
						"hash", fmt.Sprintf("%x", expectedHash[:8]),
						"error", err,
					)
					return
				}
				continue
			}
			break
		}
		fromStored = allowStored
		if cached := s.persistedLedgers[expectedHash]; cached != nil && cached.Sequence() == seq {
			l = cached
			if !gateHeld {
				if err := acquireGateAndRetry(); err != nil {
					return
				}
				continue
			}
			if verified, err := verifyStoredOutsideLocks(); verified {
				if err != nil {
					s.logger.Warn("stored ledger failed state admission",
						"seq", seq,
						"hash", fmt.Sprintf("%x", expectedHash[:8]),
						"error", err,
					)
					return
				}
				continue
			}
			break
		}
		if loadedStored != nil {
			l = loadedStored
			if !gateHeld {
				if err := acquireGateAndRetry(); err != nil {
					return
				}
				continue
			}
			if verified, err := verifyStoredOutsideLocks(); verified {
				if err != nil {
					s.logger.Warn("stored ledger failed state admission",
						"seq", seq,
						"hash", fmt.Sprintf("%x", expectedHash[:8]),
						"error", err,
					)
					return
				}
				continue
			}
			break
		}
		unlockForLookup()

		var err error
		loadedStored, err = s.loadStoredLedgerByHash(workCtx, expectedHash)
		if err != nil {
			s.logger.Warn("failed to load stored ledger for validation",
				"seq", seq,
				"hash", fmt.Sprintf("%x", expectedHash[:8]),
				"error", err,
			)
			return
		}
		if loadedStored == nil || loadedStored.Sequence() != seq {
			s.logger.Warn("stored ledger unavailable for validation",
				"seq", seq,
				"hash", fmt.Sprintf("%x", expectedHash[:8]),
			)
			return
		}
	}
	replaceProvisional := s.networkLedgerState == networkLedgerFastLoadProvisional &&
		s.validatedLedger != nil && seq == s.validatedLedger.Sequence() &&
		expectedHash != s.validatedLedger.Hash()
	sameValidatedTip := s.validatedLedger != nil && seq == s.validatedLedger.Sequence() &&
		expectedHash == s.validatedLedger.Hash()
	provisionalWorkingTip := s.networkLedgerState == networkLedgerFastLoadProvisional &&
		s.closedLedger != nil && seq == s.closedLedger.Sequence() && expectedHash == s.closedLedger.Hash()
	if sameValidatedTip && !provisionalWorkingTip {
		applyValidatedAmendments()
		s.historyComponent.mu.Unlock()
		s.mu.Unlock()
		return
	}
	if s.validatedLedger != nil && seq <= s.validatedLedger.Sequence() && !replaceProvisional {
		if allowStored && !sameValidatedTip {
			s.historyComponent.mu.Unlock()
			s.mu.Unlock()
			return
		}
		if !fromStored {
			_ = l.SetValidated()
			s.confirmFastLoadLocked(seq, expectedHash)
			if sameValidatedTip {
				applyValidatedAmendments()
			}
			s.enqueueValidatedHistoryPersist(l)
			s.dispatchLedgerEvent(s.validatedLedgerEventLocked(l))
		}
		s.historyComponent.mu.Unlock()
		s.mu.Unlock()
		return
	}
	var stagedResults *stagedTransactionResults
	if fromStored {
		var err error
		stagedResults, err = stageTransactionResults(l, seq, expectedHash)
		if err != nil {
			s.logger.Error("failed to collect acquired validated ledger transaction results",
				"seq", seq,
				"hash", fmt.Sprintf("%x", expectedHash[:8]),
				"error", err,
			)
			s.historyComponent.mu.Unlock()
			s.mu.Unlock()
			return
		}
	}
	_ = l.SetValidated()
	if fromStored {
		s.fixMismatchLocked(l, storedAncestors)
		s.purgeConflictingHistoryLocked(l)
		s.putHistoryLocked(l)
		s.commitTransactionResultsLocked(stagedResults)
	} else {
		s.confirmFastLoadLocked(seq, expectedHash)
	}
	s.validatedLedger = l
	applyValidatedAmendments()
	if signTime.IsZero() {
		signTime = l.CloseTime()
	}
	s.validatedSignTime = signTime
	if !fromStored && s.networkLedgerState == networkLedgerFastLoadProvisional {
		s.networkLedgerState = networkLedgerReady
		s.clearFastLoadBaseLocked()
	}
	s.evictOldHistoryLocked(seq)

	// Sweep the held local pool against the just-validated ledger (not every
	// close — consensus may abandon a closed ledger).
	pool := s.localTxs
	event := s.validatedLedgerEventLocked(l)
	if fromStored {
		event.TransactionResults = stagedResults.results
		for i := range event.TransactionResults {
			event.TransactionResults[i].Validated = true
		}
	}
	s.enqueuePersist(l)
	notification = s.validatedLedgerNotificationLocked(previousValidated)
	s.dispatchLedgerEvent(event)
	s.historyComponent.mu.Unlock()
	s.mu.Unlock()
	if pool != nil {
		if err := pool.Sweep(l); err != nil {
			s.logger.Warn("failed to sweep local transactions", "ledger_seq", l.Sequence(), "err", err)
		}
	}
	s.openLedgerMu.Unlock()
	gateHeld = false
	s.publishHeldLedgers(workCtx)

	s.validationWG.Done()
	updateFinished = true
}

func (s *Service) completeInitialSyncLocked() {
	if s.networkLedgerState == networkLedgerNeeded {
		s.networkLedgerState = networkLedgerReady
	}
}

func (s *Service) confirmFastLoadLocked(seq uint32, hash [32]byte) {
	if s.networkLedgerState != networkLedgerFastLoadProvisional || s.validatedLedger == nil {
		return
	}
	if seq == s.validatedLedger.Sequence() && hash == s.validatedLedger.Hash() {
		if anchor := s.amendmentAnchor; anchor != nil && seq == anchor.seq && hash == anchor.hash {
			s.amendmentTable.ResolveProvisionalLedger(false)
			s.amendmentAnchor = nil
		}
		s.networkLedgerState = networkLedgerReady
		s.clearFastLoadBaseLocked()
	}
}

// NeedsInitialSync reports whether explicit network-ledger acquisition is active.
func (s *Service) NeedsInitialSync() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.networkLedgerState == networkLedgerNeeded
}

// IsFastLoadProvisional reports whether FastLoad startup still awaits trusted
// network confirmation or replacement.
func (s *Service) IsFastLoadProvisional() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.networkLedgerState == networkLedgerFastLoadProvisional
}

// StoreLedgerWithState makes a fully-fetched ledger available by hash without
// changing the node's closed/open ledger frontier. Consensus may later select
// the stored ledger as its preferred parent.
func (s *Service) StoreLedgerWithState(ctx context.Context, h *header.LedgerHeader, stateMap *shamap.SHAMap, txMap *shamap.SHAMap) error {
	releaseAdmission, err := s.acquireLedgerWork(ctx)
	if err != nil {
		return err
	}
	defer releaseAdmission()
	if err := s.VerifyDetachedMaps(ctx, stateMap, txMap); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyComponent.mu.Lock()
	defer s.historyComponent.mu.Unlock()
	if err := s.storeLedgerWithStateLocked(ctx, h, stateMap, txMap); err != nil {
		return err
	}
	// Runtime catch-up can complete a full acquired state after startup has
	// already left initial-sync mode. Keep only its identity until persistence
	// and the generation-bound FullBelow proof authorize promotion.
	if h != nil && !s.ReplayBlocked() {
		s.rememberValidatedStateBaseCandidate(*h)
	}
	return nil
}

// BootstrapLedgerWithState stores an acquired ledger and reports whether the
// node still needs an initial network-ledger switch. Consensus owns that switch.
func (s *Service) BootstrapLedgerWithState(ctx context.Context, h *header.LedgerHeader, stateMap *shamap.SHAMap, txMap *shamap.SHAMap) (bool, error) {
	releaseAdmission, err := s.acquireLedgerWork(ctx)
	if err != nil {
		return false, err
	}
	defer releaseAdmission()
	if err := s.VerifyDetachedMaps(ctx, stateMap, txMap); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyComponent.mu.Lock()
	defer s.historyComponent.mu.Unlock()
	initialCandidate := s.networkLedgerState != networkLedgerReady
	err = s.storeLedgerWithStateLocked(ctx, h, stateMap, txMap)
	if err == nil && initialCandidate && !s.ReplayBlocked() {
		s.rememberValidatedStateBaseCandidate(*h)
	}
	return initialCandidate, err
}

type historicalLedgerProof struct {
	tip   *ledger.Ledger
	hash  [32]byte
	found bool
}

// IngestHistoricalLedgerWithState installs an acquired ledger into validated
// history without changing the node's current ledger frontiers.
func (s *Service) IngestHistoricalLedgerWithState(ctx context.Context, h *header.LedgerHeader, stateMap *shamap.SHAMap, txMap *shamap.SHAMap) error {
	releaseAdmission, err := s.acquireLedgerWork(ctx)
	if err != nil {
		return err
	}
	defer releaseAdmission()
	if err := s.VerifyDetachedMaps(ctx, stateMap, txMap); err != nil {
		return err
	}
	proof := s.skipListProvesHistory(ctx, h)
	s.mu.Lock()
	s.historyComponent.mu.Lock()
	err = s.ingestHistoricalLedgerWithStateLocked(ctx, h, stateMap, txMap, proof)
	s.historyComponent.mu.Unlock()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.publishHeldLedgers(ctx)
	return nil
}

// skipListProvesHistory reports whether the validated ledger's skip list names
// h. The proof is retained even when a child is resident so publication can
// reject a cached child whose ancestry became stale during a frontier switch.
func (s *Service) skipListProvesHistory(ctx context.Context, h *header.LedgerHeader) historicalLedgerProof {
	if h == nil {
		return historicalLedgerProof{}
	}
	s.mu.RLock()
	tip := s.validatedLedger
	s.mu.RUnlock()
	if tip == nil {
		return historicalLedgerProof{}
	}
	hash, ok, err := s.canonicalLedgerHashFromTip(ctx, tip, h.LedgerIndex)
	return historicalLedgerProof{tip: tip, hash: hash, found: err == nil && ok}
}

func (s *Service) ingestHistoricalLedgerWithStateLocked(ctx context.Context, h *header.LedgerHeader, stateMap *shamap.SHAMap, txMap *shamap.SHAMap, proof historicalLedgerProof) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	historical, err := s.ledgerWithStateLocked(h, stateMap, txMap)
	if err != nil {
		return err
	}

	seq := historical.Sequence()
	hash := historical.Hash()
	if s.closedLedger == nil || seq >= s.closedLedger.Sequence() {
		return fmt.Errorf("historical ledger %d is not below the closed ledger frontier", seq)
	}
	existing, existingAtSeq := s.ledgerHistory[seq]
	sameHistoricalLedger := existingAtSeq && existing.Hash() == hash
	child, childExists := s.ledgerHistory[seq+1]
	if childExists && child.ParentHash() != hash {
		return fmt.Errorf("historical ledger %d does not connect to canonical child", seq)
	}
	// A resident child can be an unvalidated preferred ledger during initial
	// sync, so its parent link remains authoritative while the captured
	// frontier is unchanged. Once that frontier moves, however, neither a
	// cached child nor a same-sequence resident ledger may authorize history.
	if s.validatedLedger != proof.tip || (proof.found && proof.hash != hash) {
		return fmt.Errorf("historical ledger %d is not on the current validated chain", seq)
	}
	if !childExists && !proof.found && !(sameHistoricalLedger && existing.IsValidated()) {
		return fmt.Errorf("historical ledger %d has no canonical child", seq)
	}
	if sameHistoricalLedger {
		historical = existing
	}
	if !historical.IsValidated() {
		if err := historical.SetValidated(); err != nil {
			return fmt.Errorf("failed to validate historical ledger: %w", err)
		}
	}
	stagedResults, err := stageTransactionResults(historical, seq, hash)
	if err != nil {
		return fmt.Errorf("collect historical transaction results: %w", err)
	}

	var replacedTxHashes [][32]byte
	replacedHash := [32]byte{}
	replacing := existingAtSeq && existing.Hash() != hash
	if replacing {
		replacedHash = existing.Hash()
		if err := existing.ForEachTransaction(func(txHash [32]byte, _ []byte) bool {
			replacedTxHashes = append(replacedTxHashes, txHash)
			return true
		}); err != nil {
			return fmt.Errorf("collect replaced historical transaction hashes: %w", err)
		}
	}

	if replacing {
		for _, txHash := range replacedTxHashes {
			delete(s.txIndex, txHash)
			delete(s.txPositionIndex, txHash)
		}
		s.invalidateCompleteLedgerHash(seq, replacedHash)
	}

	s.putHistoryLocked(historical)
	s.cachePersistedLedgerLocked(historical)
	s.commitTransactionResultsLocked(stagedResults)
	// Reacquisition can replace a missing header for a sequence still recorded as complete.
	s.enqueueLedgerPersist(historical, persistAcquiredHistory)

	s.logger.Info("Ingested historical ledger",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
	)
	return nil
}

func (s *Service) ledgerWithStateLocked(h *header.LedgerHeader, stateMap *shamap.SHAMap, txMap *shamap.SHAMap) (*ledger.Ledger, error) {
	if s.genesisLedger == nil {
		return nil, errors.New("no genesis ledger available")
	}
	if h == nil {
		return nil, errors.New("nil ledger header")
	}
	if stateMap == nil {
		return nil, errors.New("nil ledger state map")
	}
	if calculated := header.CalculateHash(*h); calculated != h.Hash {
		return nil, fmt.Errorf("acquired ledger header hash mismatch: got %x, want %x", calculated, h.Hash)
	}
	stateHash, err := stateMap.Hash()
	if err != nil {
		return nil, fmt.Errorf("failed to calculate acquired state map hash: %w", err)
	}
	if stateHash != h.AccountHash {
		return nil, fmt.Errorf("acquired state map root mismatch: got %x, want %x", stateHash, h.AccountHash)
	}
	if txMap == nil {
		if h.TxHash != ([32]byte{}) {
			return nil, errors.New("nil transaction map for non-empty transaction root")
		}
		empty, err := s.genesisLedger.TxMapSnapshot()
		if err != nil {
			return nil, fmt.Errorf("failed to snapshot empty tx map: %w", err)
		}
		txMap = empty
	}
	txHash, err := txMap.Hash()
	if err != nil {
		return nil, fmt.Errorf("failed to calculate acquired transaction map hash: %w", err)
	}
	if txHash != h.TxHash {
		return nil, fmt.Errorf("acquired transaction map root mismatch: got %x, want %x", txHash, h.TxHash)
	}

	acquired, err := ledger.NewFromHeader(*h, stateMap, txMap, s.configuredFees)
	if err != nil {
		return nil, fmt.Errorf("failed to construct acquired ledger: %w", err)
	}
	return acquired, nil
}

func (s *Service) storeLedgerWithStateLocked(ctx context.Context, h *header.LedgerHeader, stateMap *shamap.SHAMap, txMap *shamap.SHAMap) error {
	if s.ReplayBlocked() {
		if h == nil || !s.ReplayRecoveryParent(h.Hash) {
			return replayfault.ErrBlocked
		}
		repaired, err := s.ledgerWithStateLocked(h, stateMap, txMap)
		if err != nil {
			return err
		}
		if fault := s.replayFaults.Snapshot(); replayFaultMatchesRepairTarget(fault, repaired.Hash()) {
			s.replayRepairTarget = repaired
		} else {
			s.replayRepairParent = repaired
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stored, err := s.ledgerWithStateLocked(h, stateMap, txMap)
	if err != nil {
		return err
	}

	// A reacquired copy can repair unreadable nodes without changing the
	// validated frontier. Preserve validation when replacing its cache entry.
	if tip := s.validatedLedger; tip != nil && tip.Hash() == stored.Hash() && tip.IsValidated() && !stored.IsValidated() {
		if err := stored.SetValidated(); err != nil {
			return err
		}
	}
	s.replayAcquiredHash = stored.Hash()
	s.cachePersistedLedgerLocked(stored)
	s.enqueueNodePersist(stored)

	storedHash := stored.Hash()
	s.logger.Info("Stored acquired ledger",
		"seq", stored.Sequence(),
		"hash", fmt.Sprintf("%x", storedHash[:8]),
	)
	return nil
}
