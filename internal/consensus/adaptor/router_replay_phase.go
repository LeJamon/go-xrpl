package adaptor

type syncPhase uint8

const (
	syncIdle syncPhase = iota
	// syncAcquiringPivot: a frozen full-state pivot is being
	// acquired; collected successors cannot drain yet.
	syncAcquiringPivot
	// syncPivotReady: the anchor is verified and no drain is reserved.
	syncPivotReady
	// syncDraining: a drain is reserved or running on the anchor.
	syncDraining
	// syncComplete: the target was installed. The pivot and anchor
	// are retained until the next arm or cancellation.
	syncComplete
	// syncCompleteDraining: a verified frozen pivot equal to the
	// target completed the pipeline while a drain reservation was still held.
	syncCompleteDraining
	syncPhaseCount
)

func (p syncPhase) String() string {
	switch p {
	case syncIdle:
		return "idle"
	case syncAcquiringPivot:
		return "acquiring_pivot"
	case syncPivotReady:
		return "pivot_ready"
	case syncDraining:
		return "draining"
	case syncComplete:
		return "complete"
	case syncCompleteDraining:
		return "complete_draining"
	default:
		return "unknown"
	}
}

// deactivated is the phase after the pipeline stops owning recovery. A
// verified pivot stays recorded.
func (p syncPhase) deactivated() syncPhase {
	switch p {
	case syncAcquiringPivot:
		return syncIdle
	case syncPivotReady:
		return syncComplete
	case syncDraining:
		return syncCompleteDraining
	default:
		return p
	}
}

func (p syncPhase) withoutDrain() syncPhase {
	switch p {
	case syncDraining:
		return syncPivotReady
	case syncCompleteDraining:
		return syncComplete
	default:
		return p
	}
}

// Self-transitions are always legal.
var syncTransitions = [syncPhaseCount][]syncPhase{
	syncIdle:           {syncAcquiringPivot, syncPivotReady},
	syncAcquiringPivot: {syncPivotReady, syncIdle},
	syncPivotReady:     {syncDraining, syncComplete, syncIdle},
	syncDraining: {
		syncPivotReady, syncComplete, syncCompleteDraining, syncIdle,
	},
	syncComplete: {syncAcquiringPivot, syncPivotReady, syncIdle},
	syncCompleteDraining: {
		syncComplete, syncAcquiringPivot, syncPivotReady, syncIdle,
	},
}

func syncTransitionAllowed(from, to syncPhase) bool {
	if from >= syncPhaseCount || to >= syncPhaseCount {
		return false
	}
	if from == to {
		return true
	}
	for _, next := range syncTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// isActive reports whether the pipeline owns recovery toward its target.
func (p syncPhase) isActive() bool {
	switch p {
	case syncAcquiringPivot, syncPivotReady, syncDraining:
		return true
	default:
		return false
	}
}

// isPivotReady reports whether the pivot is verified and anchors the chain.
func (p syncPhase) isPivotReady() bool {
	switch p {
	case syncPivotReady, syncDraining, syncComplete, syncCompleteDraining:
		return true
	default:
		return false
	}
}

func (p syncPhase) canReplay() bool {
	return p == syncPivotReady || p == syncDraining
}

// isApplying reports whether a drain is reserved or running.
func (p syncPhase) isApplying() bool {
	return p == syncDraining || p == syncCompleteDraining
}

// syncPhaseHook observes every phase write. Tests install it before
// any coordinator exists; it is nil in production.
var syncPhaseHook func(c *replayPipeline, from, to syncPhase, allowed bool)

// setPhaseLocked always performs the transition; an edge outside
// syncTransitions is logged. Caller holds acquisitionMu.
func (p *replayPipeline) setPhaseLocked(next syncPhase) {
	from := p.phase
	allowed := syncTransitionAllowed(from, next)
	if hook := syncPhaseHook; hook != nil {
		hook(p, from, next, allowed)
	}
	if !allowed && p.logger != nil {
		p.logger.Error("illegal standard replay phase transition",
			"from", from.String(),
			"to", next.String(),
			"generation", p.generation,
		)
	}
	p.phase = next
}

// Caller holds acquisitionMu.
func (p *replayPipeline) releaseDrainLocked() {
	p.setPhaseLocked(p.phase.withoutDrain())
}
