package rcl

import (
	"bytes"
	"fmt"
	"log/slog"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
)

// run is the main consensus loop on a single global heartbeat. It also
// reports delayed dispatches with separate dispatch-wait and prior-tick-work
// durations — observational only; the next tick still runs.
func (e *Engine) run() {
	defer e.wg.Done()

	// Heartbeat cadence = ledgerGRANULARITY (1s), floored by LedgerMinClose
	// so sub-granularity test configs keep up.
	interval := e.timing.LedgerGranularity
	if interval <= 0 {
		interval = time.Second
	}
	if e.timing.LedgerMinClose > 0 && e.timing.LedgerMinClose < interval {
		interval = e.timing.LedgerMinClose
	}
	e.heartbeat = time.NewTicker(interval)
	defer e.heartbeat.Stop()

	lastReceived := time.Now()
	var lastTickEnd time.Time
	var priorTickWork time.Duration
	for {
		select {
		case <-e.ctx.Done():
			return
		case scheduledAt := <-e.heartbeat.C:
			receivedAt := time.Now()
			timing := classifyHeartbeatDispatch(
				scheduledAt,
				receivedAt,
				lastReceived,
				lastTickEnd,
				priorTickWork,
				interval,
			)
			if timing.missed > 0 {
				e.missedHeartbeats.Add(uint64(timing.missed))
			}
			if timing.missed > 0 || timing.dispatchDelay > slowHeartbeatThreshold {
				event := "heartbeat-delayed"
				message := "heartbeat dispatch delayed"
				if timing.missed > 0 {
					event = "tick-missed"
					message = "heartbeat ticks missed"
				}
				gap := time.Duration(0)
				if !lastReceived.IsZero() {
					gap = nonNegativeDuration(receivedAt.Sub(lastReceived))
				}
				slog.Warn(message,
					"t", "consensus",
					"event", event,
					"delay_cause", timing.cause,
					"gap_ms", gap.Milliseconds(),
					"dispatch_delay_ms", timing.dispatchDelay.Milliseconds(),
					"dispatch_wait_ms", timing.dispatchWait.Milliseconds(),
					"prior_tick_work_ms", timing.priorTickWork.Milliseconds(),
					"missed", timing.missed,
					"interval_ms", interval.Milliseconds(),
					"total_missed", e.missedHeartbeats.Load(),
				)
			}
			lastReceived = receivedAt
			tickStart := receivedAt
			if ping := e.stallPing.Load(); ping != nil {
				(*ping)()
			}
			e.timerEntry()
			lastTickEnd = time.Now()
			priorTickWork = lastTickEnd.Sub(tickStart)
		}
	}
}

// timerEntry is the single heartbeat dispatch; runs each
// ledgerGRANULARITY and dispatches on current phase.
func (e *Engine) timerEntry() {
	tickStart := e.heartbeatNow()
	e.mu.Lock()
	// The accepted round stays immutable while its callback runs without e.mu.
	if e.buildInProgress {
		e.mu.Unlock()
		return
	}

	var slowStages []slowHeartbeatStage
	slowStages = recordSlowHeartbeatStage(
		slowStages,
		"lock-wait",
		e.heartbeatNow().Sub(tickStart),
		e.heartbeatContextLocked(),
	)
	e.deferPostUnlock++
	var pending []func()
	defer func() {
		e.deferPostUnlock--
		pending = e.takePendingPostUnlockLocked()
		tickContext := e.heartbeatContextLocked()
		e.mu.Unlock()

		broadcastStart := e.heartbeatNow()
		runPostUnlock(pending)
		slowStages = recordSlowHeartbeatStage(
			slowStages,
			"broadcast-flush",
			e.heartbeatNow().Sub(broadcastStart),
			tickContext,
		)

		dur := e.heartbeatNow().Sub(tickStart)
		for _, stage := range slowStages {
			slog.Info("timer stage slow",
				"t", "consensus",
				"event", "heartbeat-stage-slow",
				"stage", stage.name,
				"dur_ms", stage.duration.Milliseconds(),
				"seq", stage.context.seq,
				"phase", stage.context.phase.String(),
				"mode", stage.context.mode.String(),
			)
		}
		if dur > slowHeartbeatThreshold {
			slog.Info("timer tick slow",
				"t", "consensus",
				"event", "tick-slow",
				"dur_ms", dur.Milliseconds(),
				"seq", tickContext.seq,
				"phase", tickContext.phase.String(),
				"mode", tickContext.mode.String(),
			)
		}
	}()

	stage := e.startHeartbeatStageLocked("trust-purge")
	e.purgePendingTrustLocked()
	slowStages = e.finishHeartbeatStage(slowStages, stage)

	stage = e.startHeartbeatStageLocked("preflight")
	// Phase work runs in every non-disconnected mode; the proposing gate is
	// per-round (closeLedger/sendValidation gate on ModeProposing). Without
	// observer-mode advancement a genesis bootstrap deadlocks at
	// OpModeConnected — no round closes, so auto-promote never fires.
	if e.adaptor.GetOperatingMode() == consensus.OpModeDisconnected {
		slowStages = e.finishHeartbeatStage(slowStages, stage)
		return
	}

	// A blocked node can no longer participate safely: latch the operating
	// mode down so it stops claiming to be synced.
	if e.adaptor.GetOperatingMode() > consensus.OpModeConnected &&
		(e.adaptor.IsAmendmentBlocked() || e.adaptor.IsUNLBlocked()) {
		e.adaptor.SetOperatingMode(consensus.OpModeConnected)
	}
	if e.mode == consensus.ModeProposing &&
		e.adaptor.GetOperatingMode() != consensus.OpModeFull {
		e.leaveConsensusLocked()
	}
	slowStages = e.finishHeartbeatStage(slowStages, stage)

	// Sweep validations that aged past the isCurrent window off the steering
	// indexes each tick (rippled doSweep → current()); a silent validator
	// must not keep steering preferred-ledger selection through a stall.
	if e.validationTracker != nil {
		stage = e.startHeartbeatStageLocked("flush-stale")
		e.validationTracker.flushStale()
		slowStages = e.finishHeartbeatStage(slowStages, stage)
	}

	// checkLedger runs in every non-disconnected mode — the Syncing/Tracking
	// → Full recovery path; gating on Full would wedge us after a wrongLedger
	// demotion.
	if e.phase != consensus.PhaseAccepted {
		stage = e.startHeartbeatStageLocked("check-ledger")
		e.checkLedger()
		slowStages = e.finishHeartbeatStage(slowStages, stage)
	}

	// Once a trusted quorum is ahead, closing unsupported observer ledgers is
	// not recovery. It changes the replay parent and can keep us on a private
	// branch forever. Keep steering/acquisition above alive, but let replay
	// advance the verified frontier before starting another local close.
	if frontier, ok := e.adaptor.(interface{ NetworkValidatedLedgerSeq() uint32 }); ok &&
		e.adaptor.GetOperatingMode() != consensus.OpModeFull && e.prevLedger != nil {
		network := frontier.NetworkValidatedLedgerSeq()
		if network > e.prevLedger.Seq() && network-e.prevLedger.Seq() > 1 {
			return
		}
	}

	switch e.phase {
	case consensus.PhaseOpen:
		stage = e.startHeartbeatStageLocked("phase-open")
		e.phaseOpen()
		slowStages = e.finishHeartbeatStage(slowStages, stage)
	case consensus.PhaseEstablish:
		stage = e.startHeartbeatStageLocked("phase-establish")
		e.phaseEstablish(&slowStages)
		slowStages = e.finishHeartbeatStage(slowStages, stage)
	case consensus.PhaseAccepted:
		stage = e.startHeartbeatStageLocked("round-start")
		e.checkAndStartRoundInner()
		slowStages = e.finishHeartbeatStage(slowStages, stage)
		// Evaluate the new phase in the same tick after starting a round.
		if e.phase == consensus.PhaseOpen {
			stage = e.startHeartbeatStageLocked("phase-open")
			e.phaseOpen()
			slowStages = e.finishHeartbeatStage(slowStages, stage)
		}
	}
}

const slowHeartbeatThreshold = 50 * time.Millisecond

type heartbeatContext struct {
	seq   uint32
	phase consensus.Phase
	mode  consensus.Mode
}

type slowHeartbeatStage struct {
	name     string
	duration time.Duration
	context  heartbeatContext
}

type heartbeatStageTimer struct {
	name    string
	started time.Time
	context heartbeatContext
}

// heartbeatDispatchTiming separates dispatch wait from time spent in the
// previous heartbeat. Ticker delivery can otherwise make a long timerEntry
// look like a fresh missed heartbeat on the next dispatch.
type heartbeatDispatchTiming struct {
	dispatchDelay time.Duration
	dispatchWait  time.Duration
	priorTickWork time.Duration
	missed        int64
	cause         string
}

func classifyHeartbeatDispatch(
	scheduledAt, receivedAt, previousReceivedAt, previousTickEnd time.Time,
	priorTickWork, interval time.Duration,
) heartbeatDispatchTiming {
	dispatchDelay := nonNegativeDuration(receivedAt.Sub(scheduledAt))
	priorTickWork = nonNegativeDuration(priorTickWork)
	readyAt := scheduledAt
	blockedByPriorWork := !previousTickEnd.IsZero() && previousTickEnd.After(readyAt)
	if blockedByPriorWork {
		readyAt = previousTickEnd
	}
	dispatchWait := nonNegativeDuration(receivedAt.Sub(readyAt))

	var missed int64
	if interval > 0 && !previousReceivedAt.IsZero() {
		receivedGap := receivedAt.Sub(previousReceivedAt)
		// Keep missed-heartbeat liveness accounting on the historical
		// receive-to-receive gap. Dispatch attribution below separates the
		// delay from work in the preceding heartbeat.
		if receivedGap > 2*interval {
			missed = int64(receivedGap/interval) - 1
		}
	}

	cause := "dispatch-wait"
	if blockedByPriorWork {
		cause = "prior-tick-work"
		if dispatchWait > slowHeartbeatThreshold {
			cause = "prior-tick-work-and-dispatch-wait"
		}
	}
	return heartbeatDispatchTiming{
		dispatchDelay: dispatchDelay,
		dispatchWait:  dispatchWait,
		priorTickWork: priorTickWork,
		missed:        missed,
		cause:         cause,
	}
}

func nonNegativeDuration(duration time.Duration) time.Duration {
	if duration < 0 {
		return 0
	}
	return duration
}

func (e *Engine) recordHeartbeatStageLocked(
	stages *[]slowHeartbeatStage,
	name string,
	work func(),
) {
	if stages == nil {
		work()
		return
	}
	stage := e.startHeartbeatStageLocked(name)
	work()
	*stages = e.finishHeartbeatStage(*stages, stage)
}

func (e *Engine) heartbeatContextLocked() heartbeatContext {
	seq := uint32(0)
	if e.phase == consensus.PhaseAccepted && e.prevLedger != nil {
		// Accepted retains the completed round state until the next round starts.
		seq = e.prevLedger.Seq() + 1
	} else if e.state != nil {
		seq = e.state.Round.Seq
	} else if e.prevLedger != nil {
		seq = e.prevLedger.Seq() + 1
	}
	return heartbeatContext{seq: seq, phase: e.phase, mode: e.mode}
}

func (e *Engine) startHeartbeatStageLocked(name string) heartbeatStageTimer {
	return heartbeatStageTimer{
		name:    name,
		started: e.heartbeatNow(),
		context: e.heartbeatContextLocked(),
	}
}

func (e *Engine) finishHeartbeatStage(
	stages []slowHeartbeatStage,
	stage heartbeatStageTimer,
) []slowHeartbeatStage {
	return recordSlowHeartbeatStage(
		stages,
		stage.name,
		e.heartbeatNow().Sub(stage.started),
		stage.context,
	)
}

func recordSlowHeartbeatStage(
	stages []slowHeartbeatStage,
	name string,
	duration time.Duration,
	context heartbeatContext,
) []slowHeartbeatStage {
	if duration <= slowHeartbeatThreshold {
		return stages
	}
	return append(stages, slowHeartbeatStage{name: name, duration: duration, context: context})
}

// checkAndStartRoundInner is the fallback round-start when acceptLedger's
// auto-advance didn't fire (e.g. first round). Caller must hold e.mu.
func (e *Engine) checkAndStartRoundInner() {
	if e.phase != consensus.PhaseAccepted {
		return
	}
	if e.mode == consensus.ModeWrongLedger {
		return
	}

	ledger, err := e.adaptor.GetLastClosedLedger()
	if err != nil {
		return
	}

	// Buffered proposals → start immediately (peer pressure closes open
	// phase); otherwise wait for the idle interval.
	ledgerID := ledger.ID()
	hasBufferedProposals := e.proposalTracker.hasBufferedFor(ledgerID)

	if !hasBufferedProposals {
		timeSinceClose := e.adaptor.Now().Sub(ledger.CloseTime())
		if timeSinceClose < e.timing.LedgerIdleInterval {
			return
		}
	}

	proposing := e.adaptor.IsValidator() && e.adaptor.GetOperatingMode() == consensus.OpModeFull

	// Refresh prevLedger — an InboundLedger adoption may have changed the LCL.
	e.prevLedger = ledger

	// Normal idle-timeout round start (not recovery).
	round := consensus.RoundID{
		Seq:        ledger.Seq() + 1,
		ParentHash: ledger.ID(),
	}
	e.startRoundLocked(round, proposing, false)
}

// checkLedger compares prevLedger against the network-preferred ledger
// and calls handleWrongLedger on a mismatch.
func (e *Engine) checkLedger() {
	if e.prevLedger == nil {
		return
	}
	if pending, ok := e.preferredRecoveryTarget(); ok && pending == e.getNetworkLedger() &&
		e.preferredRecovery.currentTargetMatchesLocked(pending, e.prevLedger, e.roundGeneration) {
		// A detached preferred switch owns this target. Keep heartbeat work
		// bounded while the preparation runs; a changed network preference falls
		// through and supersedes the pending target below.
		return
	}
	ourID := e.prevLedger.ID()
	// A recovery switch changes consensus' previous ledger before the
	// adaptor accepts a replacement LCL. Do not interpret that expected gap
	// as an external ledger change and undo the switch.
	if e.mode != consensus.ModeSwitchedLedger {
		if closed, err := e.adaptor.GetLastClosedLedger(); err == nil && closed != nil && closed.ID() != ourID {
			if e.acceptedLCL == (consensus.LedgerID{}) || closed.ID() != e.acceptedLCL {
				closedID := closed.ID()
				slog.Warn("Closed ledger changed during consensus",
					"t", "consensus",
					"event", "closed-ledger-changed",
					"our", fmt.Sprintf("%x", ourID[:8]),
					"closed", fmt.Sprintf("%x", closedID[:8]),
				)
				e.demoteForLedgerChange()
				e.handleWrongLedger(closedID, closed)
				return
			}
		}
	}
	if e.mode == consensus.ModeWrongLedger || e.adaptor.GetOperatingMode() != consensus.OpModeFull {
		validatedID := e.adaptor.GetValidatedLedgerHash()
		if validatedID != (consensus.LedgerID{}) && validatedID != ourID {
			if validated := e.resolveTargetLedger(validatedID); validated != nil &&
				(e.mode == consensus.ModeWrongLedger || validated.Seq() > e.prevLedger.Seq()) &&
				e.canSwitchToLedgerLocked(validated) {
				slog.Info("Switching to held validated recovery ledger",
					"t", "consensus",
					"event", "validated-recovery-lcl",
					"seq", validated.Seq(),
					"hash", fmt.Sprintf("%x", validatedID[:8]),
				)
				e.demoteForLedgerChange()
				e.handleWrongLedger(validatedID, validated)
				return
			}
		}
	}
	netLgr := e.getNetworkLedger()
	if netLgr != ourID {
		// Network is on our parent: we're ahead, not wrong — wait, don't
		// switch back.
		if netLgr == e.prevLedger.ParentID() {
			return
		}

		// Already targeting this hash: re-resolve once in case it became
		// locally available and
		// complete the switch. Still missing, retry the adaptor request; its
		// acquisition deadline suppresses duplicates until the retry window opens.
		var target consensus.Ledger
		if e.mode == consensus.ModeWrongLedger && e.wrongLedgerID == netLgr {
			if target = e.resolveTargetLedger(netLgr); target == nil {
				e.enqueueLedgerRequestLocked(netLgr)
				return
			}
		}
		slog.Warn("Consensus view changed",
			"phase", e.phase,
			"mode", e.mode,
			"our", fmt.Sprintf("%x", ourID[:8]),
			"net", fmt.Sprintf("%x", netLgr[:8]),
		)
		e.demoteForLedgerChange()
		e.handleWrongLedger(netLgr, target)
	}
}

func (e *Engine) demoteForLedgerChange() {
	mode := e.adaptor.GetOperatingMode()
	if mode == consensus.OpModeFull || mode == consensus.OpModeTracking {
		e.adaptor.SetOperatingMode(consensus.OpModeConnected)
	}
}

// getNetworkLedger returns the network-preferred prevLedger. Trusted
// validations decide first. Without a validation preference, every connected
// peer's reported LCL is counted independently, with the larger ledger ID
// breaking equal-count ties.
func (e *Engine) getNetworkLedger() consensus.LedgerID {
	if e.prevLedger == nil {
		return consensus.LedgerID{}
	}
	ourID := e.prevLedger.ID()
	if e.prevLedger.Seq() == 0 {
		return ourID
	}

	if id, ok := e.validationPreferredLocked(); ok {
		return id
	}

	counts := map[consensus.LedgerID]uint32{ourID: 0}
	if e.adaptor.GetOperatingMode() >= consensus.OpModeTracking {
		counts[ourID]++
	}
	for _, id := range e.adaptor.PeerReportedLedgers() {
		if id != (consensus.LedgerID{}) {
			counts[id]++
		}
	}

	bestID := ourID
	for id, count := range counts {
		if count > counts[bestID] ||
			(count == counts[bestID] && bytes.Compare(id[:], bestID[:]) > 0) {
			bestID = id
		}
	}
	return bestID
}

// validationPreferredLocked derives the network-preferred prevLedger from
// trusted validations, mirroring rippled getPreferred (Validations.h:849-917):
// trie tip then the stay/switch rules, gated so the result never rewinds
// behind the validated index. ok=false when no trusted validation signal
// exists. Caller holds e.mu.
func (e *Engine) validationPreferredLocked() (consensus.LedgerID, bool) {
	return e.validationPreferredForLedgerLocked(e.prevLedger)
}

func (e *Engine) validationPreferredForLedgerLocked(ledger consensus.Ledger) (consensus.LedgerID, bool) {
	if ledger == nil || e.validationTracker == nil {
		return consensus.LedgerID{}, false
	}
	minSeq := e.validatedSeqLocked()
	id, seq, ok := e.validationTracker.GetPreferred(e.ourLastValidatedSeq)
	if !ok {
		id, seq, ok = e.validationTracker.PreferredFromValidations(minSeq)
	}
	if !ok {
		return consensus.LedgerID{}, false
	}

	ourID := ledger.ID()
	ourSeq := ledger.Seq()
	if id == ourID {
		return ourID, true
	}
	if seq == ourSeq+1 {
		if e.validationTracker.ParentOf(id, seq) == ourID {
			return ourID, true
		}
		// No tip ancestry when the trie is off or still loading.
		if l, err := e.adaptor.GetLedger(id); err == nil && l != nil && l.ParentID() == ourID {
			return ourID, true
		}
	}
	if seq < minSeq {
		return ourID, true
	}
	if seq > ourSeq {
		return id, true
	}
	if e.ancestorFromLedgerLocked(ledger, seq) != id {
		return id, true
	}
	return ourID, true
}

// isCurrentPreferredLCLLocked reports whether ledger remains the correct LCL
// under the trusted-validation preference rules. No validation signal means
// there is nothing to switch to. A directly preferred child also keeps its
// parent current, matching the stay-on-parent rule used by getNetworkLedger.
func (e *Engine) isCurrentPreferredLCLLocked(ledger consensus.Ledger) bool {
	if ledger == nil {
		return true
	}
	if e.validatedSeqLocked() > ledger.Seq() {
		return false
	}
	id, ok := e.validationPreferredForLedgerLocked(ledger)
	return !ok || id == ledger.ID()
}

// ancestorFromLedgerLocked resolves ledger's chain ID at targetSeq by walking
// locally-held parents. Caller holds e.mu.
func (e *Engine) ancestorFromLedgerLocked(ledger consensus.Ledger, targetSeq uint32) consensus.LedgerID {
	if ledger == nil {
		return consensus.LedgerID{}
	}
	const maxWalk = 256 // rippled's skip-list reach
	seq := ledger.Seq()
	if targetSeq > seq || seq-targetSeq > maxWalk {
		return consensus.LedgerID{}
	}
	if targetSeq == seq {
		return ledger.ID()
	}
	cur := ledger.ParentID()
	for s := seq - 1; s > targetSeq; s-- {
		l, err := e.adaptor.GetLedger(cur)
		if err != nil || l == nil {
			return consensus.LedgerID{}
		}
		cur = l.ParentID()
	}
	return cur
}

// resolveTargetLedger returns the locally-held ledger for id (by-hash
// store, then the just-adopted LCL), or nil if not held yet.
func (e *Engine) resolveTargetLedger(id consensus.LedgerID) consensus.Ledger {
	if l, err := e.adaptor.GetLedger(id); err == nil && l != nil {
		return l
	}
	if lcl, err := e.adaptor.GetLastClosedLedger(); err == nil && lcl != nil && lcl.ID() == id {
		return lcl
	}
	return nil
}

// Acquisition may synchronously hand a newly available ledger back to the
// engine. Finish the recovery state transition and release e.mu first.
func (e *Engine) enqueueLedgerRequestLocked(id consensus.LedgerID) {
	e.pendingPostUnlock = append(e.pendingPostUnlock, func() {
		e.adaptor.RequestLedger(id)
	})
}

// handleWrongLedger switches to the network's preferred ledger. target is
// an already-resolved ledger (nil to resolve here).
func (e *Engine) handleWrongLedger(netLedgerID consensus.LedgerID, target consensus.Ledger) {
	// Resolve and verify BEFORE mutating any round state, so a refused
	// switch leaves the in-progress round untouched (rippled verifies with
	// canBeCurrent/isCompatible before switching, NetworkOPs.cpp:1948-1962).
	// An unresolvable target is verified later, after acquisition.
	newLedger := target
	if newLedger == nil {
		newLedger = e.resolveTargetLedger(netLedgerID)
	}
	if newLedger != nil && !e.canSwitchToLedgerLocked(newLedger) {
		// Off the validated chain or implausibly timed/sequenced — refuse the
		// switch and stay on our ledger.
		if e.lastRefusedSwitch != netLedgerID {
			e.lastRefusedSwitch = netLedgerID
			slog.Info("Refusing switch to incompatible network ledger",
				"t", "consensus",
				"event", "switch-refused",
				"seq", newLedger.Seq(),
				"hash", fmt.Sprintf("%x", netLedgerID[:8]),
			)
		}
		return
	}
	if newLedger != nil && e.deferAcquiredChildLocked(newLedger) {
		if e.lastDeferredRecovery != netLedgerID {
			e.lastDeferredRecovery = netLedgerID
			slog.Info("Deferring network ledger handoff for active consensus round",
				"t", "consensus", "seq", newLedger.Seq(), "phase", e.phase.String(),
				"round_age", e.now().Sub(e.roundStartTime),
				"grace", e.recoveryHandoffGraceLocked())
		}
		return
	}
	if newLedger != nil && e.preferredSwitchEligibleLocked(netLedgerID, newLedger) &&
		e.preparePreferredSwitchLocked(netLedgerID, newLedger, true) {
		// The worker will reset round-scoped proposals and adopt the engine
		// parent only after the service publication fence succeeds.
		e.leaveConsensusLocked()
		return
	}

	// Stop proposing.
	e.purgePendingTrustLocked()
	e.leaveConsensusLocked()

	// Clear consensus state and replay (only for a new target ledger).
	if e.prevLedger == nil || netLedgerID != e.prevLedger.ID() {
		e.proposalTracker.resetProposals()
		e.disputeTracker = newDisputeTracker()
		e.acquiredTxSets = make(map[consensus.TxSetID]consensus.TxSet)
		e.comparesTxSets = make(map[consensus.TxSetID]struct{})
		e.peerUnchangedCounter = 0
		e.establishCounter = 0
		e.closeTime.haveConsensus = false
		if e.state != nil {
			e.state.CloseTimes.Peers = make(map[time.Time]int)
		}

		// Replay proposals for the new ledger; close-time votes only if a
		// round state exists.
		replayTrusted := e.trustedPredicate()
		closeTimes, _, relay := e.proposalTracker.replay(netLedgerID, replayTrusted)
		e.unvoteDeadProposalsLocked()
		e.pruneUntrustedProposalsLocked()
		e.appendReplayCloseTimesLocked(closeTimes)

		relayTrusted := e.trustedPredicate()
		for _, p := range relay {
			if !relayTrusted(p.NodeID) {
				continue
			}
			e.adaptor.RelayProposal(p, 0)
		}
	}

	if newLedger != nil {
		// Found — restart with recovering=true so we enter switchedLedger for
		// one round (suppress our proposal/validation to avoid poisoning
		// convergence with a stale view); the next round promotes back normally.
		slog.Info("Switching to network ledger",
			"t", "consensus",
			"event", "switch-lcl",
			"seq", newLedger.Seq(),
			"hash", fmt.Sprintf("%x", netLedgerID[:8]),
		)
		e.prevLedger = newLedger
		e.wrongLedgerID = consensus.LedgerID{}
		if e.state != nil {
			e.state.HaveCorrectLCL = true
		}
		nextRound := consensus.RoundID{
			Seq:        newLedger.Seq() + 1,
			ParentHash: newLedger.ID(),
		}
		proposing := e.adaptor.IsValidator() &&
			e.adaptor.GetOperatingMode() == consensus.OpModeFull
		e.startRoundLocked(nextRound, proposing, true)
	} else {
		// Not found — request from peers and remain pinned until the preferred
		// ledger is acquired or a topology change invalidates the request.
		e.enqueueLedgerRequestLocked(netLedgerID)
		slog.Info("Cannot acquire network ledger, entering wrongLedger mode",
			"t", "consensus",
			"event", "wrong-lcl",
			"hash", fmt.Sprintf("%x", netLedgerID[:8]),
		)
		if e.state != nil {
			e.state.HaveCorrectLCL = false
		}
		e.wrongLedgerID = netLedgerID
		e.setMode(consensus.ModeWrongLedger)
	}
}

// OnLedgerAcquireFailed reports that an acquisition was invalidated by a
// topology change. If pinned in wrongLedger on id, un-pin so the router can
// re-resolve and retry without resuming consensus on the stale LCL.
func (e *Engine) OnLedgerAcquireFailed(id consensus.LedgerID) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.mode != consensus.ModeWrongLedger || e.wrongLedgerID != id {
		return
	}

	e.wrongLedgerID = consensus.LedgerID{}
	slog.Warn("wrongLedger acquisition failed; will re-resolve and retry",
		"t", "consensus",
		"event", "wrong-lcl-retry",
		"hash", fmt.Sprintf("%x", id[:8]),
	)
}
