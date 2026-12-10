package adaptor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/shamap"
)

// catchupReplayCoordinator owns acquisition, catch-up targets, and replay. Router
// delivers peer events and worker results and drives bounded replay batches.
// Configuration and dependencies are fixed before Run; RPC acquisition requests
// and ledger callbacks may execute concurrently with the router loop.
//
// acquisitionMu guards replay generations, retries, recovery, and drain ownership.
// Canonical publication and cancellation take replayCommitMu before acquisitionMu;
// publication holds replayCommitMu only through storage. Router-side completion
// rechecks the generation before advancing the anchor. Acquisition retirement
// and worker waits occur after releasing these locks. A request that fails with
// a peer disconnect under acquisitionMu queues the peer in disconnectedPeers;
// the holder reports it through unlockAcquisition once the locks are released.
// catchupMu protects the target and cooldowns, seqHashMu protects ancestry,
// historyMu protects backfill, and peersMu protects peer ledger observations.
// Header discovery takes headerDiscoveryMu before catchupMu or seqHashMu.
// lifecycleMu serializes task admission with cancellation; tasks are joined before
// the acquisition work lane and persistence lane are drained on Router shutdown.
type catchupReplayCoordinator struct {
	// Immutable service dependencies are supplied by Router construction. They
	// are the narrow services needed by catch-up/replay transitions; the
	// coordinator never reaches back into Router for mutable state.
	engine              consensus.RouterEngine
	adaptor             *Adaptor
	acquisition         ledgerAcquisitionNetwork
	peerSessions        peerSessionView
	logger              *slog.Logger
	floor               MinimumOnlineFloor
	forgetValidatorPeer func(uint64)
	onPeerDisconnect    func(peermanagement.PeerID)

	historyBackfill     bool
	historyDepth        uint32
	historyOnlineDelete bool

	peersMu                   sync.RWMutex
	peerStates                map[peermanagement.PeerID]*peerLedgerState
	peerAvailabilityMisses    map[uint64]peerAvailabilityMiss
	peerStatusCandidates      map[peermanagement.PeerID]peerStatusCandidate
	headerDiscoveryMu         sync.Mutex
	headerDiscovery           *headerDiscoverySession
	headerDiscoveryGeneration uint64
	retiredHeaderRequests     map[[32]byte]time.Time

	// Lifecycle is independent of Router's wire/event dispatch. Tasks started
	// by a transition are canceled before acquisition registries are retired.
	lifecycleMu     sync.RWMutex
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	lifecycleWG     sync.WaitGroup

	replayer       *inbound.Replayer
	fetchTracker   *inbound.Tracker
	fetchPacks     *fetchPackCache
	objectRequests peerObjectRequests
	inboundClock   inbound.Clock

	acquisitionWorkMu        sync.RWMutex
	acquisitionFamily        shamap.Family
	acquisitionMemory        *shamap.AcquisitionBudget
	acquisitionMemoryCh      <-chan struct{}
	acquisitionMemoryLocalCh <-chan struct{}
	acquisitionStore         *acquisitionStoreLane
	acquisitionWork          *acquisitionWorkLane
	acquisitionMemoryWakeMu  sync.RWMutex
	acquisitionMemoryWake    func()
	completionMu             sync.Mutex
	completionTasks          [2]*acquisitionCompletionTask
	legacyDeltaTask          *legacyDeltaTask
	legacyDeltaRetryAt       time.Time
	completionResults        chan *acquisitionCompletionResult
	completionWake           chan struct{}

	catchupMu          sync.Mutex
	catchup            catchupTarget
	catchupFailures    map[[32]byte]time.Time
	linkageWait        catchupLinkageWait
	peerStatusEvidence bool

	fastSyncCounters

	acquisitionMu             sync.Mutex
	disconnectedPeers         []peermanagement.PeerID
	replayFaultBlockWarningMu sync.Mutex
	replayFaultBlockWarningID string
	replayAvailabilityRetries map[[32]byte]replayAvailabilityRetryState
	replayFallbackRequired    map[[32]byte]uint32
	replayCommitMu            sync.Mutex
	consensusRecovery         consensusRecovery
	lastHandoffSeq            uint32
	standardReplay            standardReplayPipeline
	replayHeadDiagnostics     replayHeadDiagnostics
	replayHeadLogAt           time.Time
	pendingFrozenPivot        frozenPivotPendingIntent
	localReplayMu             sync.Mutex
	localReplayCandidates     []*localReplayCandidate

	standardReplayDrainWake  chan struct{}
	standardReplayResults    chan *standardReplayDrainResult
	standardReplayDrainOwner *standardReplayDrainOwner
	stopped                  atomic.Bool

	historyMu    sync.Mutex
	history      catchupTarget
	historyFloor uint32
	// historyResumeSeq is the original gap hidden behind an aligned anchor
	// currently being acquired. It lets the next maintenance tick re-resolve
	// that gap after the anchor is ingested without walking every parent.
	historyResumeSeq uint32

	seqHashMu     sync.Mutex
	seqHash       map[uint32]ledgerHashEntry
	seqHashAnchor uint32
}

// fastSyncCounters are monotonic outcome counters read by FastSyncMetrics.
type fastSyncCounters struct {
	completionRecheckAccepted            atomic.Uint64
	completionRecheckRejectedNoEvidence  atomic.Uint64
	completionRecheckRejectedBelowQuorum atomic.Uint64
	completionRecheckRejectedUnavailable atomic.Uint64
	targetSuperseded                     atomic.Uint64
	obsoleteAcquisitionCompleted         atomic.Uint64
	replayDeltaRequested                 atomic.Uint64
	replayDeltaNoLedger                  atomic.Uint64
	replayDeltaNoNode                    atomic.Uint64
	replayDeltaAvailabilityFallbacks     atomic.Uint64
	recoveryLocallySatisfied             atomic.Uint64
	replayPipelineRequested              atomic.Uint64
	replayPipelineReady                  atomic.Uint64
	replayPipelineApplied                atomic.Uint64
	replayPipelineDiscarded              atomic.Uint64
	replayPipelineRetried                atomic.Uint64
	replayPipelineFallbacks              atomic.Uint64
	replayPipelineBackpressureEvents     atomic.Uint64
	replayPipelineRetargetFailures       atomic.Uint64
	replayPipelineAcquireUs              atomic.Uint64
	replayPipelineReadyWaitUs            atomic.Uint64
	replayPipelineApplyUs                atomic.Uint64
	replayPipelinePersistUs              atomic.Uint64
}

func (c *catchupReplayCoordinator) beginShutdown() bool {
	if !c.stopped.CompareAndSwap(false, true) {
		return false
	}
	c.lifecycleMu.Lock()
	if c.lifecycleCancel != nil {
		c.lifecycleCancel()
		c.lifecycleCancel = nil
	}
	c.lifecycleMu.Unlock()
	return true
}

func (c *catchupReplayCoordinator) setPeerSessionView(view peerSessionView) {
	c.peerSessions = view
}

func (c *catchupReplayCoordinator) setValidatorPeerForget(forget func(uint64)) {
	c.forgetValidatorPeer = forget
}

func (c *catchupReplayCoordinator) setAcquisitionFamily(family shamap.Family) {
	c.acquisitionWorkMu.Lock()
	defer c.acquisitionWorkMu.Unlock()
	if family == nil {
		c.acquisitionFamily = nil
		c.acquisitionStore = nil
		return
	}
	c.acquisitionStore = newAcquisitionStoreLane(family, c.logger, acquisitionStoreQueueDepth)
	if c.acquisitionMemory == nil {
		c.acquisitionMemory = shamap.NewAcquisitionBudget(0)
	}
	c.acquisitionStore.memory = c.acquisitionMemory
	if c.replayer != nil {
		c.replayer.SetMemoryBudget(c.acquisitionMemory)
	}
	c.acquisitionFamily = c.acquisitionStore
}

func (c *catchupReplayCoordinator) setAcquisitionMemoryLimit(limit uint64) {
	_ = c.setAcquisitionMemoryBudget(limit, nil)
}

func (c *catchupReplayCoordinator) setAcquisitionMemoryBudget(limit uint64, parent shamap.AcquisitionMemoryAccount) error {
	var budget *shamap.AcquisitionBudget
	if parent == nil {
		budget = shamap.NewAcquisitionBudget(limit)
	} else {
		var err error
		budget, err = shamap.NewAcquisitionBudgetWithParent(limit, parent)
		if err != nil {
			return err
		}
	}
	return c.setAcquisitionMemoryBudgetValue(budget)
}

func (c *catchupReplayCoordinator) setAcquisitionMemoryBudgetValue(budget *shamap.AcquisitionBudget) error {
	c.acquisitionWorkMu.Lock()
	defer c.acquisitionWorkMu.Unlock()
	if c.acquisitionMemory != nil && !c.acquisitionMemory.Close() {
		_ = budget.Close()
		return errors.New("acquisition memory budget still has active owners")
	}
	c.acquisitionMemory = budget
	c.acquisitionMemoryCh = nil
	c.acquisitionMemoryLocalCh = nil
	if c.acquisitionStore != nil {
		c.acquisitionStore.memory = c.acquisitionMemory
	}
	if c.replayer != nil {
		c.replayer.SetMemoryBudget(c.acquisitionMemory)
	}
	return nil
}

func (c *catchupReplayCoordinator) closeAcquisitionMemoryBudget() bool {
	if c == nil {
		return true
	}
	c.acquisitionWorkMu.RLock()
	budget := c.acquisitionMemory
	c.acquisitionWorkMu.RUnlock()
	if budget == nil {
		return true
	}
	if !budget.Close() {
		return false
	}
	c.acquisitionWorkMu.Lock()
	if c.acquisitionMemory == budget {
		c.acquisitionMemoryCh = nil
		c.acquisitionMemoryLocalCh = nil
	}
	c.acquisitionWorkMu.Unlock()
	return true
}

func (c *catchupReplayCoordinator) acquisitionMemoryChangedChannel() <-chan struct{} {
	if c == nil {
		return nil
	}
	c.acquisitionWorkMu.Lock()
	defer c.acquisitionWorkMu.Unlock()
	budget := c.acquisitionMemory
	if budget == nil {
		return nil
	}
	if c.acquisitionMemoryCh == nil {
		c.acquisitionMemoryCh = budget.Changed()
	}
	return c.acquisitionMemoryCh
}

func (c *catchupReplayCoordinator) acquisitionMemoryLocalChangedChannel() <-chan struct{} {
	if c == nil {
		return nil
	}
	c.acquisitionWorkMu.Lock()
	defer c.acquisitionWorkMu.Unlock()
	budget := c.acquisitionMemory
	if budget == nil {
		return nil
	}
	if c.acquisitionMemoryLocalCh == nil {
		c.acquisitionMemoryLocalCh = budget.LocalChanged()
	}
	return c.acquisitionMemoryLocalCh
}

// setAcquisitionMemoryWake installs the serialized callback used by replay
// pipeline owners that retain work after an admission miss. The callback runs
// on the Router loop after a budget wake; it must not start its own goroutine.
func (c *catchupReplayCoordinator) setAcquisitionMemoryWake(wake func()) {
	if c == nil {
		return
	}
	c.acquisitionMemoryWakeMu.Lock()
	c.acquisitionMemoryWake = wake
	c.acquisitionMemoryWakeMu.Unlock()
}

func (c *catchupReplayCoordinator) notifyAcquisitionMemoryAvailable() {
	if c == nil {
		return
	}
	// The selected channel has been closed and must not be reused in the next
	// select. Refresh both views before invoking retry work: a release during
	// that work must have a channel to close or it could be lost between select
	// iterations. A single release may close the parent and local channels
	// together, so refresh both even when only one case was selected.
	c.acquisitionWorkMu.Lock()
	c.acquisitionMemoryCh = nil
	c.acquisitionMemoryLocalCh = nil
	if budget := c.acquisitionMemory; budget != nil {
		c.acquisitionMemoryCh = budget.Changed()
		c.acquisitionMemoryLocalCh = budget.LocalChanged()
	}
	c.acquisitionWorkMu.Unlock()
	c.acquisitionMemoryWakeMu.RLock()
	wake := c.acquisitionMemoryWake
	c.acquisitionMemoryWakeMu.RUnlock()
	if wake != nil {
		wake()
	}
}

// retryAcquisitionMemoryWaiters wakes only inbound work that retained a
// reply after an acquisition-memory admission miss. Timer and housekeeping
// work remains on the periodic maintenance path.
func (c *catchupReplayCoordinator) retryAcquisitionMemoryWaiters() {
	if c == nil || c.stoppedForShutdown() {
		return
	}
	lane := c.currentAcquisitionWork()
	if lane != nil {
		lane.wakeMemoryWaiters()
	}
	if c.fetchTracker == nil {
		return
	}
	for _, ledger := range c.fetchTracker.Active() {
		if !ledger.AcquisitionMemoryWaiting() {
			continue
		}
		if lane != nil && lane.has(ledger) {
			continue
		}
		c.submitAcquisitionWork(ledger, acquisitionWorkEvent{kind: acquisitionWorkContinue})
	}
}

func (c *catchupReplayCoordinator) setFloor(floor MinimumOnlineFloor) {
	c.floor = floor
}

func (c *catchupReplayCoordinator) minimumOnline() uint32 {
	if floor := c.floor; floor != nil {
		return floor.MinimumOnline()
	}
	return 0
}

func (c *catchupReplayCoordinator) lifecycleContext() context.Context {
	c.lifecycleMu.RLock()
	defer c.lifecycleMu.RUnlock()
	if c.lifecycleCtx == nil {
		return context.Background()
	}
	return c.lifecycleCtx
}

func (c *catchupReplayCoordinator) runLifecycleTask(fn func(context.Context)) bool {
	c.lifecycleMu.Lock()
	if c.stopped.Load() || c.lifecycleCtx == nil || c.lifecycleCancel == nil {
		c.lifecycleMu.Unlock()
		return false
	}
	ctx := c.lifecycleCtx
	c.lifecycleWG.Add(1)
	c.lifecycleMu.Unlock()
	go func() {
		defer c.lifecycleWG.Done()
		fn(ctx)
	}()
	return true
}

func (c *catchupReplayCoordinator) startTasks(parent context.Context) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.lifecycleCancel != nil {
		return
	}
	c.lifecycleCtx, c.lifecycleCancel = context.WithCancel(parent)
	c.completionResults = make(chan *acquisitionCompletionResult)
	c.completionWake = make(chan struct{}, 1)
	if c.stopped.Load() {
		c.lifecycleCancel()
		c.lifecycleCancel = nil
	}
}

func (c *catchupReplayCoordinator) stopTasks() {
	c.lifecycleMu.Lock()
	cancel := c.lifecycleCancel
	c.lifecycleCancel = nil
	c.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.lifecycleWG.Wait()
}

// startAcquisitionWork drains processing before persistence during cleanup.
func (c *catchupReplayCoordinator) startAcquisitionWork(ctx context.Context) (*acquisitionWorkLane, func()) {
	if c == nil {
		return nil, func() {}
	}
	c.acquisitionWorkMu.Lock()
	store := c.acquisitionStore
	if store != nil {
		store.start(ctx)
	}
	work := c.acquisitionWork
	if work == nil {
		work = newAcquisitionWorkLane(acquisitionWorkQueueDepth)
		c.acquisitionWork = work
	}
	c.acquisitionWorkMu.Unlock()
	work.flush = c.flushAcquisitionStore
	work.start(ctx)
	return work, func() {
		work.stop()
		c.acquisitionWorkMu.Lock()
		if c.acquisitionWork == work {
			c.acquisitionWork = nil
		}
		c.acquisitionWorkMu.Unlock()
		if store != nil {
			store.stopDrain()
		}
	}
}

func (c *catchupReplayCoordinator) standardReplayDrainWakeChannel() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.standardReplayDrainWake
}

func (c *catchupReplayCoordinator) standardReplayResultChannel() <-chan *standardReplayDrainResult {
	if c == nil {
		return nil
	}
	return c.standardReplayResults
}

// stopAcquisitions is the sole terminal transition for acquisition state. It
// takes the publication lock before the acquisition lock so no replay apply or
// canonical store can race retirement, then releases both before waiting for
// persistence retirement.
func (c *catchupReplayCoordinator) stopAcquisitions() (legacy, replay int) {
	if c == nil || !c.beginShutdown() {
		return 0, 0
	}
	c.replayCommitMu.Lock()
	c.acquisitionMu.Lock()
	var legacyLedgers []*inbound.Ledger
	if c.fetchTracker != nil {
		legacyLedgers = c.fetchTracker.Stop()
	}
	legacy = len(legacyLedgers)
	if c.replayer != nil {
		replay = c.replayer.Stop()
	}
	retirement := c.cancelStandardReplayPipelineLocked("shutdown")
	c.consensusRecovery = consensusRecovery{}
	c.pendingFrozenPivot = frozenPivotPendingIntent{}
	c.lastHandoffSeq = 0
	c.acquisitionMu.Unlock()
	c.replayCommitMu.Unlock()
	c.localReplayMu.Lock()
	c.localReplayCandidates = nil
	c.localReplayMu.Unlock()

	c.catchupMu.Lock()
	c.catchup = catchupTarget{}
	c.catchupFailures = nil
	c.linkageWait = catchupLinkageWait{}
	c.peerStatusEvidence = false
	c.catchupMu.Unlock()
	c.cancelHeaderDiscovery()
	c.retireLegacyAcquisitions(legacyLedgers)
	if releaseDone := c.retireStandardReplay(retirement); releaseDone != nil {
		<-releaseDone
	}
	for {
		select {
		case <-c.standardReplayDrainWake:
		default:
			return legacy, replay
		}
	}
}

func (c *catchupReplayCoordinator) belowFloor(seq uint32) bool {
	floor := c.floor
	if floor == nil {
		return false
	}
	minimum := floor.MinimumOnline()
	return minimum != 0 && seq < minimum
}

func (c *catchupReplayCoordinator) admitInboundHeader(seq uint32) error {
	if !c.belowFloor(seq) {
		return nil
	}
	return fmt.Errorf("ledger %d is below the minimum online floor", seq)
}

func (c *catchupReplayCoordinator) acquisitionOpts() []inbound.Option {
	opts := []inbound.Option{inbound.WithHeaderAdmission(c.admitInboundHeader), inbound.WithClock(c.inboundClock)}
	c.acquisitionWorkMu.RLock()
	store := c.acquisitionStore
	memory := c.acquisitionMemory
	c.acquisitionWorkMu.RUnlock()
	if store != nil {
		opts = append(opts, inbound.WithFamily(store.scope()))
	}
	if memory != nil {
		opts = append(opts, inbound.WithAcquisitionBudget(memory))
	}
	return opts
}

func (c *catchupReplayCoordinator) findAcquisition(hash [32]byte) *inbound.Ledger {
	if c == nil || c.fetchTracker == nil {
		return nil
	}
	return c.fetchTracker.Find(hash)
}

func (c *catchupReplayCoordinator) abandonTimedOutReplay(entry inbound.TimedOutEntry) {
	if c == nil || c.replayer == nil {
		return
	}
	c.acquisitionMu.Lock()
	c.requireReplayFullStateLocked(entry.Seq, entry.Hash)
	c.replayer.Abandon(entry.Hash)
	c.acquisitionMu.Unlock()
}

func (c *catchupReplayCoordinator) removePeerFromAcquisitions(peerID uint64) {
	if c.fetchTracker == nil {
		return
	}
	for _, il := range c.fetchTracker.Active() {
		il.RemovePeer(peerID)
	}
}

func (c *catchupReplayCoordinator) handlePeerDisconnect(peerID peermanagement.PeerID) {
	c.objectRequests.disconnect(uint64(peerID))
	if c.stoppedForShutdown() {
		return
	}
	c.forgetPeer(peerID)
	c.removePeerFromAcquisitions(uint64(peerID))
	if adaptor := c.adaptor; adaptor != nil {
		adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID{})
	}
	if c.forgetValidatorPeer != nil {
		c.forgetValidatorPeer(uint64(peerID))
	}
}

func (c *catchupReplayCoordinator) invalidFutureLedgerSequence(seq uint32) bool {
	adaptor := c.adaptor
	if adaptor == nil {
		return false
	}
	svc := adaptor.LedgerService()
	if svc == nil || svc.GetValidatedLedgerAge() > 10*time.Second {
		return false
	}
	validated := svc.GetValidatedLedgerIndex()
	return seq > validated && seq-validated > 10
}

func (c *catchupReplayCoordinator) forgetPeer(peerID peermanagement.PeerID) {
	if c.stoppedForShutdown() {
		return
	}
	c.peersMu.Lock()
	delete(c.peerStates, peerID)
	delete(c.peerAvailabilityMisses, uint64(peerID))
	delete(c.peerStatusCandidates, peerID)
	c.peersMu.Unlock()
	c.invalidateCatchupPeer(uint64(peerID))
	c.headerDiscoveryPeerDisconnected(uint64(peerID))
	c.invalidateHistoryPeer(uint64(peerID))
}

func (c *catchupReplayCoordinator) stoppedForShutdown() bool {
	return c.stopped.Load()
}

func newCatchupReplayCoordinator(engine consensus.RouterEngine, adaptor *Adaptor, network routerNetworkConfig, logger *slog.Logger) *catchupReplayCoordinator {
	if network.inboundClock == nil {
		network.inboundClock = inbound.SystemClock
	}
	return &catchupReplayCoordinator{
		engine:                    engine,
		adaptor:                   adaptor,
		acquisition:               network.acquisition,
		logger:                    logger,
		historyBackfill:           true,
		historyDepth:              256,
		peerStates:                make(map[peermanagement.PeerID]*peerLedgerState),
		peerStatusCandidates:      make(map[peermanagement.PeerID]peerStatusCandidate),
		replayer:                  inbound.NewReplayer(logger, network.inboundClock, inbound.DefaultMaxInFlightReplays),
		fetchTracker:              inbound.NewTrackerWithClockAndSweepInterval(network.inboundClock, network.inboundSweepInterval),
		fetchPacks:                newFetchPackCache(),
		inboundClock:              network.inboundClock,
		catchupFailures:           make(map[[32]byte]time.Time),
		replayAvailabilityRetries: make(map[[32]byte]replayAvailabilityRetryState),
		replayFallbackRequired:    make(map[[32]byte]uint32),
		standardReplayDrainWake:   make(chan struct{}, 1),
		standardReplayResults:     make(chan *standardReplayDrainResult, 1),
		seqHash:                   make(map[uint32]ledgerHashEntry),
		lifecycleCtx:              context.Background(),
	}
}

func (c *catchupReplayCoordinator) acquireReplayParent(seq uint32, hash [32]byte) error {
	c.acquisitionMu.Lock()
	defer c.unlockAcquisition()
	c.startLedgerAcquisitionLegacyModeLocked(seq, hash, 0, true)
	if !c.isAcquiringLocked(hash) {
		return fmt.Errorf("could not acquire replay parent %x", hash)
	}
	return nil
}

func (c *catchupReplayCoordinator) maintenanceTick() {
	if c.stoppedForShutdown() {
		return
	}
	c.expireReplayAvailabilityRetries()
	c.retryAcquisitionCompletions()

	// Sub-task retry loop: rotate peers on silent-peer timeouts BEFORE
	// the outer budget kicks in (250ms × 10 rotations inside a larger
	// outer budget). Without rotation, a single silent peer burns the
	// full 10s before the legacy fallback fires.
	for _, rd := range c.replayer.SubTaskTimedOut() {
		tried := rd.TriedPeers()
		excluded := make(map[uint64]struct{}, len(tried))
		for _, peer := range tried {
			excluded[peer] = struct{}{}
		}
		newPeer, found := c.chooseAcquisitionPeer(rd.Seq(), rd.Hash(), 0, excluded, true)
		if !found {
			peer, available := c.resolveAcquisitionPeer(rd.Seq(), rd.Hash(), 0)
			parentUsable := false
			parent := rd.Parent()
			if svc := c.adaptor.LedgerService(); parent != nil && svc != nil {
				held, ok := svc.GetCachedLedgerByHash(parent.Hash())
				parentUsable = ok && held.IsClosed() && held.Sequence()+1 == rd.Seq()
			}
			if available && c.acquisitionPeerRank(peer, rd.Seq(), rd.Hash(), time.Now()) == peerAdvertised &&
				parentUsable {
				abandoned := false
				c.acquisitionMu.Lock()
				if c.replayer.Find(rd.Hash()) == rd && rd.IsSubTaskTimedOut() {
					c.replayer.Abandon(rd.Hash())
					c.clearReplayAvailabilityRetryLocked(rd.Hash())
					abandoned = true
				}
				c.acquisitionMu.Unlock()
				if abandoned {
					c.replayDeltaAvailabilityFallbacks.Add(1)
					c.fallbackReplayAvailability(rd.Seq(), rd.Hash(), peer, parent, tried)
				}
				continue
			}
			// No fresh peer available — can't rotate; the outer
			// budget below will eventually time this out and fall
			// back to the legacy path. Log so operators can see
			// replay-capacity exhaustion in diagnostics.
			c.logger.Debug("replay-delta sub-task timed out but no fresh peer available",
				"seq", rd.Seq(),
				"hash", fmt.Sprintf("%x", rd.Hash()),
				"retry_count", rd.RetryCount(),
			)
			continue
		}
		rd.NoteSubTaskRetry(newPeer)
		// Dispatch the actual network send in a goroutine so a slow or
		// back-pressured overlay write doesn't block router message dispatch.
		// Replayer-state mutation (NoteSubTaskRetry above) already
		// happened on the loop goroutine, preserving the single-writer
		// invariant against handleMessage; on send failure the next
		// tick will rotate to another peer (the per-hash timeout
		// continues to run).
		seq := rd.Seq()
		hash := rd.Hash()
		c.runLifecycleTask(func(context.Context) {
			c.replayDeltaRequested.Add(1)
			if err := c.acquisition.RequestReplayDelta(newPeer, hash); err != nil {
				c.logger.Debug("replay-delta retry request failed",
					"seq", seq,
					"hash", fmt.Sprintf("%x", hash),
					"peer", newPeer,
					"err", err,
				)
			}
		})
	}

	// Reap acquisitions that exceeded the OUTER budget. At this point
	// either the sub-task loop exhausted retries or the overall
	// replayDeltaTimeout fired — either way, abandon and fall back.
	for _, entry := range c.replayer.TimedOut() {
		c.logger.Warn("replay delta acquisition timed out, falling back to legacy",
			"seq", entry.Seq,
			"hash", fmt.Sprintf("%x", entry.Hash[:8]),
			"peer", entry.PeerID,
		)
		c.abandonTimedOutReplay(entry)
		c.fallbackReplayAcquisition(entry.Seq, entry.Hash, entry.PeerID)
	}

	// Drive the timer-based retry loop over every in-flight legacy acquisition,
	// porting rippled's TimeoutCounter/InboundLedger::onTimer. A no-progress
	// interval escalates (broaden peers, re-request, fetch-pack, and once
	// aggressive ask for the missing nodes by content hash); an exhausted retry
	// budget fails the acquisition cleanly instead of re-arming the same stall
	// forever. Reaping here also unblocks legacy full-ledger acquisition and the
	// replay-delta path, both of which refuse to arm while the hash is in flight.
	now := time.Now()

	c.fetchTracker.Sweep()
	// Retry the actionable standard-replay head before rearming unrelated
	// acquisitions or extending the prepared suffix.
	c.retryStandardReplayAvailability(now)
	if generation, seq, hash, peerID, ok := c.standardReplayAvailabilityExhaustedState(); ok {
		c.reserveStandardReplayReplacement(generation, seq, hash, peerID, now)
	}
	c.retryInboundLedgerAcquisitions(c.inboundClock.Now())
	c.retryReplayHeadTail(now)
	c.reportReplayHead(now)
	c.tickHeaderDiscovery(now)
	c.retryStandardReplayReplacement(now)
	c.rebootstrapFrozenPivotIfStalled(now)

	// Timer-driven catch-up re-arm (rippled LedgerMaster::doAdvance cadence): a
	// reaped/failed sole acquisition (cap=1) can't park catch-up until the next
	// gossip event. No-ops while an acquisition is in flight or the target is
	// reached; startLedgerAcquisition dedups the in-flight hash.
	c.armConsensusCatchup()

	// History backfill of the newest missing ledger (rippled fetchForHistory
	// from doAdvance), off the consensus catch-up slot.
	c.armHistoryBackfill()

	// Expire stale fetch-pack nodes so the cache doesn't retain a stalled
	// acquisition's nodes past their usefulness.
	c.fetchPacks.sweep(time.Now())
}

func (c *catchupReplayCoordinator) retryInboundLedgerAcquisitions(now time.Time) {
	workLane := c.currentAcquisitionWork()
	for _, il := range c.fetchTracker.Active() {
		if workLane != nil && !workLane.has(il) && !workLane.canAcceptNew() {
			il.RearmTimer(now)
			continue
		}
		if il.State() == inbound.StateFailed {
			if !c.submitAcquisitionWork(il, acquisitionWorkEvent{kind: acquisitionWorkFailure}) {
				c.logger.Warn("inbound ledger: failure snapshot deferred; acquisition worker saturated", "seq", il.Seq())
			}
			continue
		}
		if !il.TimerDue(now) {
			continue
		}
		if !c.submitAcquisitionWork(il, acquisitionWorkEvent{kind: acquisitionWorkTimerCheck, at: now}) {
			il.RearmTimer(now)
			c.logger.Warn("inbound ledger: timer check deferred; acquisition worker saturated", "seq", il.Seq())
		}
	}
}

func (c *catchupReplayCoordinator) flushAcquisitionStore(ctx context.Context, ledger *inbound.Ledger) error {
	if c.acquisitionStore == nil || ledger == nil {
		return nil
	}
	return ledger.FlushPersistence(ctx)
}

func (c *catchupReplayCoordinator) retireAcquisitionStore(ctx context.Context, ledger *inbound.Ledger) {
	if ledger == nil {
		return
	}
	c.completionMu.Lock()
	for _, task := range c.completionTasks {
		if task != nil && task.ledger == ledger {
			task.cancel()
		}
	}
	c.completionMu.Unlock()
	if err := ledger.RetirePersistence(ctx); err != nil && !errors.Is(err, context.Canceled) {
		c.logger.Warn("inbound ledger: failed to retire persistence scope", "error", err, "seq", ledger.Seq())
	}
}

func (c *catchupReplayCoordinator) promoteAcquisitionStore(ctx context.Context, ledger *inbound.Ledger) error {
	if ledger == nil {
		return nil
	}
	return ledger.PromotePersistence(ctx)
}
