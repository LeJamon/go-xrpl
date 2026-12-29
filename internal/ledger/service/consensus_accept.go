package service

import (
	"context"
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
)

func (s *Service) acceptConsensusResult(
	ctx context.Context,
	parent *ledger.Ledger,
	txBlobs, disputedBlobs [][]byte,
	closeTime time.Time,
	closeTimeCorrect bool,
	roundTime time.Duration,
	publicationGuard func(*ledger.Ledger) (func(), error),
) (*ledger.Ledger, error) {
	started := time.Now()
	var timings consensusAcceptanceTimings
	replayBlocked := false
	if parent != nil {
		timings.sequence = parent.Sequence() + 1
	}
	stopDiagnostic := s.acceptanceDiagnostics.watch(s.logger, timings.sequence, started, slowConsensusAcceptance)
	defer func() { timings.log(s, time.Since(started), replayBlocked) }()
	defer stopDiagnostic()
	observeReplayGate := func() bool {
		gateStarted := time.Now()
		replayBlocked = s.ReplayBlocked()
		timings.replayGateWait += time.Since(gateStarted)
		return replayBlocked
	}
	releaseAdmission, admission, err := s.acquireLedgerWorkWithTimings(ctx)
	timings.admission = admission
	if err != nil {
		return nil, err
	}
	admissionTransferred := false
	defer func() {
		if !admissionTransferred {
			releaseAdmission()
		}
	}()
	if observeReplayGate() {
		return nil, replayfault.ErrBlocked
	}
	lifecycleStarted := time.Now()
	s.lifecycleMu.Lock()
	timings.lifecycleWait += time.Since(lifecycleStarted)
	if s.lifecycleState != serviceRunning {
		s.lifecycleMu.Unlock()
		return nil, errServiceNotRunning
	}
	s.consensusWG.Add(1)
	s.lifecycleMu.Unlock()
	var notification validatedLedgerNotification
	var successor *PreparedPreferredLedger
	defer func() {
		s.consensusWG.Done()
		callbackStarted := time.Now()
		if !admissionTransferred {
			releaseAdmission()
		}
		if successor != nil {
			relayStarted := time.Now()
			successor.Finish()
			timings.relay = time.Since(relayStarted)
			successor.Release()
		}
		notification.notify()
		timings.callback = time.Since(callbackStarted)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockStarted := time.Now()
	s.mu.RLock()
	timings.serviceWait += time.Since(lockStarted)
	// Every frontier transition replaces openLedger, including a switch away
	// and back to the same parent. Its identity fences detached publication.
	expectedClosed, expectedOpen, replay := s.closedLedger, s.openLedger, s.startupReplay
	hasQueue := s.txQueue != nil
	s.mu.RUnlock()
	if expectedClosed == nil {
		return nil, svcerr.ErrNoClosedLedger
	}
	if parent != nil && (parent.Sequence() != expectedClosed.Sequence() || parent.Hash() != expectedClosed.Hash()) {
		return nil, fmt.Errorf("%w: closed=%d/%x parent=%d/%x", ErrConsensusParentMismatch,
			expectedClosed.Sequence(), expectedClosed.Hash(), parent.Sequence(), parent.Hash())
	}
	if expectedOpen == nil {
		return nil, svcerr.ErrNoOpenLedger
	}
	timings.sequence = expectedClosed.Sequence() + 1
	parseStarted := time.Now()

	// Build only the agreed set; speculative ingress must not affect the closed hash.
	agreedSet := shamap.New(shamap.TypeTransaction)
	for _, blob := range txBlobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Malformed entries still contribute to the agreed set's ordering salt.
		hash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob)
		if err := agreedSet.PutWithNodeType(hash, blob, shamap.NodeTypeTransactionNoMeta); err != nil {
			return nil, fmt.Errorf("insert agreed transaction %x: %w", hash, err)
		}
	}
	salt, err := agreedSet.Hash()
	if err != nil {
		return nil, fmt.Errorf("hash agreed transaction set: %w", err)
	}
	pending, err := prepareAgreedTransactions(ctx, txBlobs, expectedClosed.Rules(), replay != nil, s.logger)
	if err != nil {
		return nil, err
	}
	disputed := make([]openledger.PendingTx, 0, len(disputedBlobs))
	for _, blob := range disputedBlobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ptx, err := parsePendingTxSafely(blob, s.logger.Debug); err == nil && !ptx.Parsed.TxType().IsPseudoTransaction() {
			disputed = append(disputed, ptx)
		}
	}
	anyDisputes := len(disputed) > 0
	timings.parse = time.Since(parseStarted)
	var closed *ledger.Ledger
	replayed := false
	buildStarted := time.Now()
	if replay != nil {
		replayParent := replay.Parent()
		if replayParent != nil && replayParent.Sequence() == expectedClosed.Sequence() && replayParent.Hash() == expectedClosed.Hash() {
			cfg, configErr := s.EngineConfigForReplay(ctx, replayParent)
			if configErr != nil {
				s.recordExecutionStateFailure(ctx, expectedClosed, configErr)
				return nil, configErr
			}
			replayed = true
			closed, err = s.applyReplay(ctx, replay, cfg, false, false)
			if err != nil {
				return nil, fmt.Errorf("apply startup replay: %w", err)
			}
		}
	}

	var retriableTxs []openledger.PendingTx
	if !replayed {
		closed, retriableTxs, err = s.buildClosedLedgerWithOwnership(ctx, expectedClosed, pending, salt, closeTime, false, &timings.apply, true)
		if err != nil {
			s.recordExecutionStateFailure(ctx, expectedClosed, err)
			return nil, err
		}
	} else {
		openledger.CanonicalSort(pending, salt)
		retriableTxs = append(retriableTxs, pending...)
		closeTime = closed.CloseTime()
		closeTimeCorrect = closed.Header().CloseFlags&header.LCFNoConsensusTime == 0
	}

	timings.build = time.Since(buildStarted)

	// Pseudo-txs can't succeed in a later ledger; malformed blobs are
	// dropped. The merged set is re-sorted with the agreed set's SHAMap root
	// as salt, matching the canonical order rippled's retriable set applies in.
	if len(disputed) > 0 {
		seen := make(map[[32]byte]struct{}, len(retriableTxs))
		for _, ptx := range retriableTxs {
			seen[ptx.Hash] = struct{}{}
		}
		added := false
		for _, ptx := range disputed {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, dup := seen[ptx.Hash]; dup {
				continue
			}
			seen[ptx.Hash] = struct{}{}
			retriableTxs = append(retriableTxs, ptx)
			added = true
		}
		if added {
			openledger.CanonicalSort(retriableTxs, salt)
		}
	}

	canonicalTxHashes := make([]string, 0, len(pending))
	for _, ptx := range pending {
		canonicalTxHashes = append(canonicalTxHashes, fmt.Sprintf("%x", ptx.Hash[:8]))
	}

	// Close at the consensus close time; set NoConsensusTime when consensus
	// didn't agree, so the hash matches rippled (issue #361).
	var closeFlags uint8
	if !closeTimeCorrect {
		closeFlags = header.LCFNoConsensusTime
	}
	hashStarted := time.Now()
	if !replayed {
		if err := closed.Close(closeTime, closeFlags); err != nil {
			return nil, fmt.Errorf("failed to close ledger: %w", err)
		}
		if _, proofErr := s.rememberLocalChildReplayProof(ctx, expectedClosed, closed); proofErr != nil {
			s.logger.Debug("local child replay provenance unavailable", "sequence", closed.Sequence(), "err", proofErr)
		}
	} else {
		closeFlags = closed.Header().CloseFlags
	}

	timings.stateTxHash = time.Since(hashStarted)

	closedSeq := closed.Sequence()
	closedLedgerHash := closed.Hash()
	closedTxCount := closed.TxCount()
	nextStarted := time.Now()
	var feeLevels []txq.FeeLevel
	if hasQueue {
		feeStarted := time.Now()
		feeLevels = consensusFeeLevels(closed, pending)
		timings.feeLevels = time.Since(feeStarted)
	}
	successor, err = s.prepareSuccessor(ctx, closed, successorOptions{
		admitted: true, deferSpeculation: true, retries: retriableTxs, retrySalt: &salt, anyDisputes: anyDisputes,
		feeLevels: feeLevels, roundTime: roundTime,
		check: func(s *Service) error {
			if s.closedLedger != expectedClosed || s.openLedger != expectedOpen || s.startupReplay != replay {
				return fmt.Errorf("%w: ledger ownership changed during build", ErrConsensusParentMismatch)
			}
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	if err := successor.Wait(ctx); err != nil {
		return nil, err
	}
	timings.nextOpen = time.Since(nextStarted)
	timings.stage = successor.timings.stageResults
	timings.snapshot = successor.timings.snapshot
	timings.capture = successor.timings.capture
	timings.queueFork = successor.timings.queueFork
	timings.feeLevels += successor.timings.feeLevels
	stagedResults := successor.staged
	timings.gateWait = successor.timings.openLedgerWait
	timings.gateHold = successor.timings.openLedgerHold
	successor.releaseWork = releaseAdmission
	publicationStarted := time.Now()
	var releasePublication func()
	_, err = successor.publish(func() error {
		previousValidated := s.validatedLedger
		historyStarted := time.Now()
		s.historyComponent.mu.Lock()
		timings.historyWait += time.Since(historyStarted)
		defer s.historyComponent.mu.Unlock()
		if publicationGuard != nil {
			var err error
			releasePublication, err = publicationGuard(closed)
			if err != nil {
				return err
			}
		}

		s.pendingTxs = nil
		if replay != nil {
			s.startupReplay = nil
		}

		var divergentValidated *ledger.Ledger
		// Validated entry wins the by-seq map; closedLedger still reflects the local
		// build so divergence is observable via server_info/ledger_closed.
		if existing, ok := s.ledgerHistory[closedSeq]; ok && existing.Hash() != closedLedgerHash && existing.IsValidated() {
			divergentValidated = existing
			s.closedLedger = closed
		} else {
			s.closedLedger = closed
			s.putHistoryLocked(closed)
		}
		// Expose accepted activations without advancing the validated majority window.
		if s.amendmentTable != nil {
			for _, id := range stagedResults.activations {
				s.amendmentTable.Enable(id)
			}
		}
		// The closed-frontier assignment linearizes publication. Release before
		// persistence; s.mu still hides the remaining successor transition.
		if releasePublication != nil {
			releasePublication()
			releasePublication = nil
		}
		if divergentValidated != nil {
			existingHash := divergentValidated.Hash()
			s.logger.Warn("local consensus close diverges from validated ledger; preserving validated in history, keeping local-build as closedLedger reference",
				"seq", closedSeq,
				"local_hash", fmt.Sprintf("%x", closedLedgerHash[:8]),
				"validated_hash", fmt.Sprintf("%x", existingHash[:8]),
			)
		}

		s.commitTransactionResultsLocked(stagedResults)
		var txResults []TransactionResultEvent
		if s.hasEventSink() {
			txResults = stagedResults.results
		}
		persistStarted := time.Now()
		if s.closedLedger.IsValidated() {
			s.enqueueValidatedHistoryPersist(s.closedLedger)
		} else {
			s.enqueueNodePersist(s.closedLedger)
		}

		timings.persist = time.Since(persistStarted)

		// Quorum validation publishes the event, rather than the speculative close.
		event := &LedgerAcceptedEvent{
			LedgerInfo:         ledgerInfo(closed),
			Ledger:             s.closedLedger,
			TransactionResults: txResults,
		}
		s.retainValidationCandidateLocked(closed)
		if s.hasEventSink() {
			s.stashPendingValidationLocked(closedLedgerHash, event)
		}

		s.logger.Info("Consensus ledger accepted",
			"sequence", closedSeq,
			"hash", fmt.Sprintf("%x", closedLedgerHash[:8]),
			"txs", len(txResults),
		)

		notification = s.validatedLedgerNotificationLocked(previousValidated)
		return nil
	})
	if releasePublication != nil {
		releasePublication()
	}
	timings.publication = time.Since(publicationStarted)
	if err != nil {
		return nil, err
	}
	admissionTransferred = successor.options.deferSpeculation

	if observeReplayGate() {
		return nil, replayfault.ErrBlocked
	}

	{
		closedHeader := closed.Header()
		stateRoot, txRoot := closedHeader.AccountHash, closedHeader.TxHash
		parentHash := closed.ParentHash()
		s.logger.Info("local-built ledger round-summary",
			"t", "consensus-build",
			"event", "round-summary",
			"seq", closedSeq,
			"hash", fmt.Sprintf("%x", closedLedgerHash[:8]),
			"parent_hash", fmt.Sprintf("%x", parentHash[:8]),
			"close_time", closeTime.UTC().Format(time.RFC3339Nano),
			"close_time_correct", closeTimeCorrect,
			"close_flags", closeFlags,
			"state_root", fmt.Sprintf("%x", stateRoot[:8]),
			"tx_root", fmt.Sprintf("%x", txRoot[:8]),
			"total_drops", closed.TotalDrops(),
			"tx_count", closedTxCount,
			"tx_hashes", canonicalTxHashes,
		)
	}
	return closed, nil
}

type consensusAcceptanceTimings struct {
	admission                                                                   ledgerWorkTimings
	sequence                                                                    uint32
	lifecycleWait, gateWait, gateHold, serviceWait, historyWait, replayGateWait time.Duration
	parse, build, apply, stateTxHash, stage, nextOpen, persist, callback, relay time.Duration
	snapshot, capture, queueFork, feeLevels, publication                        time.Duration
}

func (t consensusAcceptanceTimings) log(s *Service, total time.Duration, blocked bool) {
	if t.sequence == 0 && !blocked {
		return
	}
	s.logger.Info("Consensus acceptance timings", "seq", t.sequence,
		"total", total, "replay_gate_wait", t.replayGateWait, "blocked", blocked,
		"admission_lifecycle_wait", t.admission.lifecycle, "persistence_admission_wait", t.admission.persistence, "state_admission_wait", t.admission.state,
		"lifecycle_wait", t.lifecycleWait, "open_ledger_wait", t.gateWait, "open_ledger_hold", t.gateHold,
		"service_wait", t.serviceWait, "history_wait", t.historyWait,
		"parse", t.parse, "build", t.build, "transaction_apply", t.apply, "close_state_tx_hash", t.stateTxHash,
		"snapshot", t.snapshot, "transaction_capture", t.capture, "txq_fork", t.queueFork, "fee_levels", t.feeLevels, "publication", t.publication,
		"stage_results", t.stage, "next_open", t.nextOpen, "persistence_enqueue", t.persist, "callback", t.callback, "relay_callback", t.relay)
}
