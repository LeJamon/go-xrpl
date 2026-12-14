package adaptor

import "context"

// A drain owns one generation for one bounded batch. Keep execution ownership
// outside replaySession: cancellation must reset session state without
// allowing another applier to overlap an old worker still unwinding.
type standardReplayDrainOwner struct {
	generation  uint64
	workCtx     context.Context
	cancel      context.CancelFunc
	result      *standardReplayDrainResult
	synchronous bool
	// Written only by this drain, read by its deferred release. Preserve the
	// router-loop yield even if the next acquisition is not ready yet.
	yielded bool
	// Memory admission is level-triggered by the coordinator's shared budget
	// watcher. Do not immediately re-arm the same ready head while waiting for
	// that wakeup.
	memoryWait bool
}

func (o *standardReplayDrainOwner) cancelWork() {
	if o == nil || o.cancel == nil {
		return
	}
	o.cancel()
}

func (p *replayPipeline) beginDrain() *standardReplayDrainOwner {
	if p.stoppedForShutdown() {
		return nil
	}
	p.acquisitionMu.Lock()
	defer p.acquisitionMu.Unlock()
	if p.drainOwner != nil {
		// Its deferred release will re-arm any ready replacement head. This
		// also handles a wake consumed during a concurrent/reentrant drain.
		return nil
	}
	if !p.phase.canReplay() || p.memoryWaitKind != 0 {
		p.releaseDrainLocked()
		return nil
	}
	workCtx, cancel := context.WithCancel(p.lifecycleContext())
	if err := workCtx.Err(); err != nil {
		cancel()
		p.releaseDrainLocked()
		return nil
	}
	owner := &standardReplayDrainOwner{
		generation: p.generation,
		workCtx:    workCtx,
		cancel:     cancel,
	}
	p.drainOwner = owner
	p.setPhaseLocked(syncDraining)
	return owner
}

func (p *replayPipeline) finishDrain(owner *standardReplayDrainOwner) {
	p.acquisitionMu.Lock()
	defer p.acquisitionMu.Unlock()
	if p.drainOwner != owner {
		return // An old completion must not release a newer actual owner.
	}
	owner.cancelWork()
	owner.result = nil
	p.drainOwner = nil
	// No drain can begin while acquisitionMu is held. Reconcile the current
	// generation's reservation instead of leaving the old flag behind or
	// dropping a replacement wake that arrived during the old handoff.
	p.releaseDrainLocked()
	if p.stoppedForShutdown() {
		return
	}
	if owner.yielded && !owner.memoryWait && p.phase.canReplay() &&
		p.generation == owner.generation {
		p.setPhaseLocked(syncDraining)
		p.scheduleDrain()
		return
	}
	p.scheduleReadyDrainLocked()
}

// Caller holds acquisitionMu. A pending wake is not an executing applier.
// Re-sending an edge-triggered wake is safe and repairs an orphaned reservation.
func (p *replayPipeline) scheduleReadyDrainLocked() bool {
	if p.stoppedForShutdown() || p.drainOwner != nil || !p.phase.canReplay() || p.memoryWaitKind != 0 {
		return false
	}
	head := p.entries[p.anchorSeq+1]
	if head == nil || (head.readyAt.IsZero() && !head.failed) {
		return false
	}
	p.setPhaseLocked(syncDraining)
	p.scheduleDrain()
	return true
}

func (p *replayPipeline) reserveReadyDrainLocked() bool {
	head := p.entries[p.anchorSeq+1]
	if p.phase != syncPivotReady || head == nil || (head.readyAt.IsZero() && !head.failed) {
		return false
	}
	p.setPhaseLocked(syncDraining)
	return true
}
