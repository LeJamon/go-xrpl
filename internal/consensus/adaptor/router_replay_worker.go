package adaptor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/shamap"
)

var errStandardReplayHeadFailed = errors.New("standard replay head failed")

type standardReplayDrainResult struct {
	pipeline            *replayPipeline
	owner               *standardReplayDrainOwner
	generation          uint64
	entry               *standardReplayEntry
	startedAt           time.Time
	applyDuration       time.Duration
	persistDuration     time.Duration
	preparationDuration time.Duration
	lockWaitDuration    time.Duration
	queueDuration       time.Duration
	enqueuedAt          time.Time
	parentStats         service.ReplayAdmissionStats
	ledgerStats         service.ReplayAdmissionStats
	header              header.LedgerHeader
	initialCandidate    bool
	prepared            *service.PreparedLedger
	replayRelease       func()
	err                 error
	processingAccount   *shamap.AcquisitionBudget
	processingReserved  bool
	entryRetained       bool
	memoryRequired      uint64
	dropEntryPayload    bool
	releaseOnce         sync.Once
}

func (r *standardReplayDrainResult) releaseResources() {
	if r == nil {
		return
	}
	r.releaseOnce.Do(func() {
		if r.prepared != nil {
			r.prepared.Release()
			r.prepared = nil
		}
		if r.replayRelease != nil {
			r.replayRelease()
			r.replayRelease = nil
		}
		if r.pipeline != nil {
			r.pipeline.acquisitionMu.Lock()
			if r.dropEntryPayload && r.entry != nil {
				// A result may remain buffered after shutdown. Drop map and
				// acquisition ownership here so the queue cannot retain a
				// detached replay payload after its generation is retired.
				r.entry.txMap = nil
				r.entry.acquisition = nil
				r.entry.replayPayloadBytes = 0
			}
			if r.entryRetained && r.entry != nil && r.entry.replayMemoryActive != 0 {
				r.entry.replayMemoryActive--
			}
			if r.entryRetained && r.entry != nil && r.entry.replayMemoryActive == 0 && r.entry.replayMemoryReleasePending {
				r.entry.replayMemory.release()
				r.entry.replayMemoryReleasePending = false
			}
			r.pipeline.acquisitionMu.Unlock()
		}
		if r.processingReserved {
			releaseStandardReplayProcessing(r.processingAccount, standardReplayProcessingBytes)
			r.processingReserved = false
		}
		r.processingAccount = nil
	})
}

type standardReplayWorkerClaimStatus uint8

const (
	standardReplayWorkerClaimed standardReplayWorkerClaimStatus = iota + 1
	standardReplayWorkerIdle
	standardReplayWorkerMemoryWait
	standardReplayWorkerCanceled
)

type standardReplayWorkerClaim struct {
	status             standardReplayWorkerClaimStatus
	entry              *standardReplayEntry
	copy               standardReplayEntry
	generation         uint64
	processingAccount  *shamap.AcquisitionBudget
	processingReserved bool
	entryRetained      bool
}

// startDrain claims the current generation and moves one replay
// entry through preparation on the lifecycle worker. The router receives the
// result and remains the only place that advances the replay frontier.
func (p *replayPipeline) startDrain() {
	if p == nil {
		return
	}
	p.lifecycleMu.RLock()
	lifecycleReady := !p.stopped.Load() && p.lifecycleCtx != nil && p.lifecycleCancel != nil
	p.lifecycleMu.RUnlock()
	if !lifecycleReady {
		// Construction-time and unit-test coordinators do not start the
		// lifecycle worker. Preserve their direct-drive behavior without
		// creating an intermediate owner that can enqueue a redundant wake.
		p.drain()
		return
	}
	owner := p.beginDrain()
	if owner == nil {
		return
	}
	if p.runLifecycleTask(func(_ context.Context) {
		p.runDrain(owner)
	}) {
		return
	}
	owner.cancelWork()
	p.finishDrain(owner)
	// If the lifecycle retired between the readiness check and task launch,
	// preserve the direct-drive behavior for that transition.
	p.drain()
}

func (p *replayPipeline) runDrain(owner *standardReplayDrainOwner) {
	claim := p.claimWorker(owner)
	switch claim.status {
	case standardReplayWorkerIdle, standardReplayWorkerMemoryWait, standardReplayWorkerCanceled:
		p.finishDrain(owner)
		return
	}

	result := p.prepareDrainResult(owner, claim)
	if result == nil {
		p.finishDrain(owner)
		return
	}
	if !p.enqueueDrainResult(owner, result) {
		result.releaseResources()
		p.finishDrain(owner)
	}
}

func (p *replayPipeline) claimWorker(owner *standardReplayDrainOwner) standardReplayWorkerClaim {
	p.acquisitionMu.Lock()
	defer p.acquisitionMu.Unlock()
	if owner == nil || p.drainOwner != owner || owner.workCtx == nil || owner.workCtx.Err() != nil {
		return standardReplayWorkerClaim{status: standardReplayWorkerCanceled}
	}
	if p.generation != owner.generation || !p.phase.isActive() {
		p.releaseDrainLocked()
		return standardReplayWorkerClaim{status: standardReplayWorkerIdle}
	}
	entry := p.entries[p.anchorSeq+1]
	if entry == nil || (entry.readyAt.IsZero() && !entry.failed) || entry.availability != availabilityNone {
		p.releaseDrainLocked()
		p.updateHeadBlockLocked(time.Now())
		return standardReplayWorkerClaim{status: standardReplayWorkerIdle}
	}
	if entry.failed {
		return standardReplayWorkerClaim{
			status:     standardReplayWorkerClaimed,
			entry:      entry,
			copy:       *entry,
			generation: p.generation,
		}
	}
	if entry.replayMemory.kind != standardReplayMemoryHead && !p.promoteHeadLocked(entry) {
		p.releaseDrainLocked()
		p.updateHeadBlockLocked(time.Now())
		p.markMemoryWaitLocked(standardReplayMemoryWaitHead, entry.replayMemory.bytes)
		owner.memoryWait = true
		return standardReplayWorkerClaim{status: standardReplayWorkerMemoryWait}
	}
	if entry.replayMemoryPending {
		p.releaseDrainLocked()
		p.updateHeadBlockLocked(time.Now())
		owner.memoryWait = true
		return standardReplayWorkerClaim{status: standardReplayWorkerMemoryWait}
	}
	processingAccount := p.admission.budget
	if !reserveStandardReplayProcessing(processingAccount, standardReplayProcessingBytes) {
		p.releaseDrainLocked()
		p.updateHeadBlockLocked(time.Now())
		p.markMemoryWaitLocked(standardReplayMemoryWaitProcessing, standardReplayProcessingBytes)
		owner.memoryWait = true
		return standardReplayWorkerClaim{status: standardReplayWorkerMemoryWait}
	}
	p.memoryWaitKind = 0
	p.memoryWaitBytes = 0
	if !p.retainEntryMemoryLocked(entry) {
		releaseStandardReplayProcessing(processingAccount, standardReplayProcessingBytes)
		p.releaseDrainLocked()
		p.updateHeadBlockLocked(time.Now())
		return standardReplayWorkerClaim{status: standardReplayWorkerCanceled}
	}
	if owner.workCtx.Err() != nil {
		p.releaseEntryMemoryLocked(entry)
		releaseStandardReplayProcessing(processingAccount, standardReplayProcessingBytes)
		p.releaseDrainLocked()
		return standardReplayWorkerClaim{status: standardReplayWorkerCanceled}
	}
	return standardReplayWorkerClaim{
		status:             standardReplayWorkerClaimed,
		entry:              entry,
		copy:               *entry,
		generation:         p.generation,
		processingAccount:  processingAccount,
		processingReserved: true,
		entryRetained:      true,
	}
}

func (p *replayPipeline) prepareDrainResult(
	owner *standardReplayDrainOwner,
	claim standardReplayWorkerClaim,
) *standardReplayDrainResult {
	result := &standardReplayDrainResult{
		pipeline:           p,
		owner:              owner,
		generation:         claim.generation,
		entry:              claim.entry,
		startedAt:          time.Now(),
		processingAccount:  claim.processingAccount,
		processingReserved: claim.processingReserved,
		entryRetained:      claim.entryRetained,
	}
	if claim.entry == nil {
		result.err = errStandardReplayHeadFailed
		return result
	}
	if claim.entry.failed {
		result.err = errStandardReplayHeadFailed
		return result
	}

	preparationStarted := time.Now()
	var (
		parent      *ledger.Ledger
		parentProof *service.PreparedReplayParent
		txMap       *shamap.SHAMap
	)
	defer func() {
		if parentProof != nil {
			parentProof.Release()
		}
		if result.err != nil {
			var memoryErr *inbound.ReplayMemoryError
			if errors.As(result.err, &memoryErr) && memoryErr.Required != 0 {
				result.memoryRequired = memoryErr.Required
			}
		}
		result.preparationDuration = time.Since(preparationStarted) - result.applyDuration -
			result.persistDuration - result.lockWaitDuration - result.parentStats.Elapsed - result.ledgerStats.Elapsed
		if result.preparationDuration < 0 {
			result.preparationDuration = 0
		}
	}()

	ctx := owner.workCtx
	svc := p.ledgers
	if svc == nil {
		result.err = errors.New("no ledger service")
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	h := claim.copy.header
	if h.Hash != claim.copy.hash {
		result.err = errors.New("prepared ledger hash changed")
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	if h.LedgerIndex != claim.copy.seq {
		result.err = fmt.Errorf("prepared ledger sequence %d does not match expected %d", h.LedgerIndex, claim.copy.seq)
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	if h.ParentHash != claim.copy.parentHash {
		result.err = errors.New("prepared ledger no longer attaches to the accepted predecessor")
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	parent, err := svc.GetLedgerByHash(claim.copy.parentHash)
	if err != nil || parent == nil {
		if err == nil {
			err = errors.New("accepted replay predecessor is unavailable")
		}
		result.err = err
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	if parent.Sequence()+1 != claim.copy.seq {
		result.err = fmt.Errorf("replay predecessor sequence %d is not before %d", parent.Sequence(), claim.copy.seq)
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	parentProof, err = svc.PrepareReplayParent(ctx, parent)
	if err != nil {
		result.err = err
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	result.parentStats = parentProof.Stats()
	cfg, err := svc.EngineConfigForReplay(ctx, parent)
	if err != nil {
		result.err = err
		if replayConfigStateError(err) {
			return p.finishWorkerFailure(result, claim.copy, parent, txMap)
		}
		// A transient fee-settings read is setup failure, not replay
		// disagreement. Leave the parent available for the normal acquisition
		// fallback without recording a replay fault.
		return result
	}
	stateMap, err := parent.StateMapSnapshotContext(ctx)
	if err != nil {
		result.err = fmt.Errorf("snapshot replay predecessor state: %w", err)
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	txMap, err = p.loadStandardReplayTransactionMap(ctx, &claim.copy)
	if err != nil {
		result.err = err
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	target, err := ledger.NewFromHeader(h, stateMap, txMap, parent.Fees())
	if err != nil {
		result.err = fmt.Errorf("construct transaction-only replay target: %w", err)
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	processingAccount := p.admission.budget
	var replayAccount shamap.AcquisitionMemoryAccount
	if processingAccount != nil {
		replayAccount = processingAccount
	}
	replay, err := inbound.NewStoredLedgerReplayWithMemoryContext(ctx, parent, target, p.logger, replayAccount)
	if err != nil {
		result.err = fmt.Errorf("prepare transaction-only replay: %w", err)
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	result.replayRelease = replay.ReleaseMemory
	applyStarted := time.Now()
	derived, err := svc.ApplyReplay(ctx, replay, cfg, p.replayTargetAuthenticated(h))
	result.applyDuration = time.Since(applyStarted)
	if err != nil {
		result.err = err
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	if err := ctx.Err(); err != nil {
		result.err = err
		return result
	}
	prepared, err := svc.PrepareReplayLedger(ctx, derived, parentProof)
	if err != nil {
		result.err = err
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	result.prepared = prepared
	result.ledgerStats = prepared.Stats()
	result.header = derived.Header()
	lockStarted := time.Now()
	locked := p.lockCommitContext(ctx)
	result.lockWaitDuration = time.Since(lockStarted)
	if !locked {
		result.err = ctx.Err()
		if result.err == nil {
			result.err = context.Canceled
		}
		return result
	}
	persistStarted := time.Now()
	current := false
	p.acquisitionMu.Lock()
	current = p.drainOwner == owner && p.phase.isActive() &&
		p.generation == claim.generation &&
		p.entries[claim.entry.seq] == claim.entry &&
		p.anchorSeq+1 == claim.entry.seq
	p.acquisitionMu.Unlock()
	if !current || owner.workCtx.Err() != nil {
		p.replayCommitMu.Unlock()
		result.err = errors.New("standard replay pipeline entry was superseded")
		return result
	}
	initialCandidate, err := svc.BootstrapPreparedLedger(ctx, prepared)
	result.ledgerStats = prepared.Stats()
	result.persistDuration = time.Since(persistStarted)
	p.replayCommitMu.Unlock()
	result.initialCandidate = initialCandidate
	if err != nil {
		result.err = err
		return p.finishWorkerFailure(result, claim.copy, parent, txMap)
	}
	p.readAcquiredVotes(result.header.LedgerIndex, result.header.Hash)
	return result
}

func replayConfigStateError(err error) bool {
	return errors.Is(err, shamap.ErrNodeNotInStore) || errors.Is(err, shamap.ErrInvalidNodeData)
}

func (p *replayPipeline) finishWorkerFailure(
	result *standardReplayDrainResult,
	entry standardReplayEntry,
	parent *ledger.Ledger,
	txMap *shamap.SHAMap,
) *standardReplayDrainResult {
	if result == nil || result.err == nil || errors.Is(result.err, context.Canceled) ||
		errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, inbound.ErrReplayMemory) ||
		p.replayFaultBlocked() || result.owner == nil || result.owner.workCtx.Err() != nil {
		return result
	}
	p.acquisitionMu.Lock()
	current := p.drainOwner == result.owner && p.phase.isActive() &&
		p.generation == result.generation &&
		p.entries[entry.seq] == result.entry && p.anchorSeq+1 == entry.seq
	p.acquisitionMu.Unlock()
	if !current {
		return result
	}

	svc := p.ledgers
	if svc != nil {
		svc.RecordReplayPreparationFailure(result.owner.workCtx, entry.header, txMap, parent,
			p.replayTargetAuthenticated(entry.header), result.err)
	}
	return result
}

func (p *replayPipeline) enqueueDrainResult(
	owner *standardReplayDrainOwner,
	result *standardReplayDrainResult,
) bool {
	if owner == nil || result == nil || owner.workCtx == nil {
		return false
	}
	p.acquisitionMu.Lock()
	if p.drainOwner != owner || owner.workCtx.Err() != nil {
		p.acquisitionMu.Unlock()
		return false
	}
	result.enqueuedAt = time.Now()
	owner.result = result
	p.acquisitionMu.Unlock()
	select {
	case p.results <- result:
		return true
	case <-owner.workCtx.Done():
		return false
	}
}

func (p *replayPipeline) handleDrainResult(result *standardReplayDrainResult) {
	if result == nil || result.owner == nil {
		if result != nil {
			result.releaseResources()
		}
		return
	}
	if !result.enqueuedAt.IsZero() {
		result.queueDuration = time.Since(result.enqueuedAt)
	}
	owner := result.owner
	defer p.finishDrain(owner)
	defer result.releaseResources()
	p.lockCommit()
	current := p.drainOwner == owner && p.phase.isActive() &&
		p.generation == result.generation &&
		p.entries[result.entry.seq] == result.entry &&
		p.anchorSeq+1 == result.entry.seq
	if !current || owner.workCtx.Err() != nil || p.stoppedForShutdown() {
		p.unlockCommit()
		return
	}
	// Cancellation owns queued results; this handler owns a claimed result
	// through activation, including its durable generation pin.
	owner.result = nil
	if result.err != nil {
		if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) {
			p.unlockCommit()
			return
		}
		if errors.Is(result.err, inbound.ErrReplayMemory) {
			p.releaseDrainLocked()
			required := uint64(standardReplayProcessingBytes)
			if result.memoryRequired > ^uint64(0)-required {
				required = ^uint64(0)
			} else {
				required += result.memoryRequired
			}
			p.markMemoryWaitLocked(standardReplayMemoryWaitProcessing, required)
			owner.memoryWait = true
			p.updateHeadBlockLocked(time.Now())
			p.unlockCommit()
			return
		}
		retired, target, current := p.discardHeadLocked(result.entry, result.generation)
		p.unlockCommit()
		result.releaseResources()
		p.retire(retired)
		if current {
			p.replayPipelineFallbacks.Add(1)
			if p.logger != nil {
				p.logger.Error("standard transaction replay pipeline apply failed; recovery gated",
					"seq", result.entry.seq, "hash", fmt.Sprintf("%x", result.entry.hash[:8]), "error", result.err)
			}
			p.fallback(result.entry.seq, result.entry.hash, result.entry.peerID, target)
		}
		return
	}

	delete(p.entries, result.entry.seq)
	result.dropEntryPayload = true
	p.releaseEntryMemoryLocked(result.entry)
	p.anchorSeq = result.entry.seq
	p.anchorHash = result.entry.hash
	if next := p.entries[result.entry.seq+1]; next != nil {
		p.promoteHeadLocked(next)
	}
	supersededReplacement := p.discardObsoleteReplacementLocked()
	p.replayPipelineApplied.Add(1)
	p.replayPipelineApplyUs.Add(durationMicros(result.applyDuration))
	p.replayPipelinePersistUs.Add(durationMicros(result.persistDuration))
	p.replayPipelineReadyWaitUs.Add(durationMicros(result.startedAt.Sub(result.entry.readyAt)))
	reachedTarget := result.entry.seq == p.targetSeq && result.entry.hash == p.targetHash
	initialCandidate := result.initialCandidate
	if reachedTarget {
		initialCandidate = initialCandidate || p.initialCandidate
	}
	p.unlockCommit()
	if supersededReplacement != nil {
		p.host.retireLegacyAcquisitions([]*inbound.Ledger{supersededReplacement})
	}
	if p.stoppedForShutdown() {
		result.releaseResources()
		return
	}

	p.logDrainResult(result)

	p.host.completeStoredConsensusRecovery(result.header.LedgerIndex, result.header.Hash, result.header.ParentHash, initialCandidate)

	p.acquisitionMu.Lock()
	current = p.drainOwner == owner && p.phase.isActive() &&
		p.generation == result.generation &&
		p.anchorSeq == result.entry.seq && p.anchorHash == result.entry.hash
	if !current {
		p.acquisitionMu.Unlock()
		result.releaseResources()
		return
	}
	if reachedTarget && p.targetSeq == result.entry.seq && p.targetHash == result.entry.hash {
		p.completeLocked(syncComplete)
	}
	active := p.phase.isActive()
	p.acquisitionMu.Unlock()
	if active {
		p.refill(result.entry.peerID)
		if !owner.synchronous {
			owner.yielded = true
		}
	}
	result.releaseResources()
}
