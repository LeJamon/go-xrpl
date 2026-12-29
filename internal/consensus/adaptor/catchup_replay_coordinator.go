package adaptor

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/shamap"
)

// catchupReplayCoordinator coordinates acquisition, recovery, and replay. Router
// delivers peer events and worker results and drives bounded replay batches.
// Configuration, dependencies, the store lane and the memory budget are fixed at
// construction; Run publishes the work lane atomically. RPC acquisition requests
// and ledger callbacks may execute concurrently with the router loop.
//
// acquisitionMu guards replay generations, retries, recovery, and drain ownership.
// lockCommit takes replayCommitMu before acquisitionMu; unlockCommit releases
// both. Publication holds replayCommitMu only through storage, after releasing
// acquisitionMu early or having taken replayCommitMu alone (lockCommitContext
// polls for it). Router-side completion rechecks the generation before
// advancing the anchor. Acquisition retirement and worker waits occur after
// releasing these locks. A request that fails with a peer disconnect under
// acquisitionMu queues the peer in disconnectedPeers; the holder reports it
// once the locks are released.
// acquisitionMu also guards the failed catch-up cooldown. The network view
// (peers, ancestry, target) locks itself as a leaf: it may be taken under
// acquisitionMu or the header discovery lock and never calls out. Header
// discovery is never locked under a coordinator lock and calls back into the
// coordinator only after releasing its own. History backfill's lock is never
// nested with another coordinator lock.
// lifecycleMu serializes task admission with cancellation; tasks are joined before
// the acquisition work lane and persistence lane are drained on Router shutdown.
type catchupReplayCoordinator struct {
	acquisitionRuntime
	registry  acquisitionRegistry
	admission acquisitionAdmission
	replay    replayPipeline
	recovery  acquisitionRecovery

	engine              consensus.RouterEngine
	forgetValidatorPeer func(uint64)
	headerDiscovery     *headerDiscovery
	historyBackfill     *historyBackfill
	publicationRunning  atomic.Bool
	storedHistoryTip    uint32
	lastHandoffSeq      uint32
	fetchPacks          *fetchPackCache
	objectRequests      peerObjectRequests

	// The router loop owns the cached budget wake channels.
	acquisitionMemoryCh      <-chan struct{}
	acquisitionMemoryLocalCh <-chan struct{}
	acquisitionWork          atomic.Pointer[acquisitionWorkLane]
	completionMu             sync.Mutex
	completionTasks          [2]*acquisitionCompletionTask
	legacyDeltaTask          *legacyDeltaTask
	legacyDeltaRetryAt       time.Time
	completionResults        chan *acquisitionCompletionResult
	completionWake           chan struct{}
}

// The components share services and one lock order. Session state belongs
// to the components and is never copied with the runtime.
type acquisitionRuntime struct {
	adaptor          *Adaptor
	ledgers          catchupLedgers
	acquisition      ledgerAcquisitionNetwork
	acquisitionStore *acquisitionStoreLane
	logger           *slog.Logger
	view             *networkView
	fastSyncCounters

	lifecycleMu     sync.RWMutex
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	lifecycleWG     sync.WaitGroup
	stopped         atomic.Bool

	acquisitionMu     sync.Mutex
	replayCommitMu    sync.Mutex
	disconnectedPeers []peermanagement.PeerID
	onPeerDisconnect  func(peermanagement.PeerID)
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

func (c *acquisitionRuntime) beginShutdown() bool {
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

func (c *catchupReplayCoordinator) closeAcquisitionMemoryBudget() bool {
	return c == nil || c.admission.budget.Close()
}

func (c *catchupReplayCoordinator) acquisitionMemoryChangedChannel() <-chan struct{} {
	if c == nil {
		return nil
	}
	budget := c.admission.budget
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
	budget := c.admission.budget
	if budget == nil {
		return nil
	}
	if c.acquisitionMemoryLocalCh == nil {
		c.acquisitionMemoryLocalCh = budget.LocalChanged()
	}
	return c.acquisitionMemoryLocalCh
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
	c.acquisitionMemoryCh = nil
	c.acquisitionMemoryLocalCh = nil
	if budget := c.admission.budget; budget != nil {
		c.acquisitionMemoryCh = budget.Changed()
		c.acquisitionMemoryLocalCh = budget.LocalChanged()
	}
	if c.replay.memoryWake.Load() {
		c.replay.retryMemory()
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
	if c.registry.Tracker == nil {
		return
	}
	for _, ledger := range c.registry.Active() {
		if !ledger.AcquisitionMemoryWaiting() {
			continue
		}
		if lane != nil && lane.has(ledger) {
			continue
		}
		c.submitAcquisitionWork(ledger, acquisitionWorkEvent{kind: acquisitionWorkContinue})
	}
}

func (c *acquisitionRuntime) lifecycleContext() context.Context {
	c.lifecycleMu.RLock()
	defer c.lifecycleMu.RUnlock()
	if c.lifecycleCtx == nil {
		return context.Background()
	}
	return c.lifecycleCtx
}

func (c *acquisitionRuntime) runLifecycleTask(fn func(context.Context)) bool {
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

func (c *acquisitionRuntime) stopTasks() {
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
	store := c.acquisitionStore
	if store != nil {
		store.start(ctx)
	}
	work := c.acquisitionWork.Load()
	if work == nil {
		work = newAcquisitionWorkLane(acquisitionWorkQueueDepth)
		c.acquisitionWork.Store(work)
	}
	work.flush = c.flushAcquisitionStore
	work.start(ctx)
	return work, func() {
		work.stop()
		c.acquisitionWork.CompareAndSwap(work, nil)
		if store != nil {
			store.stopDrain()
		}
	}
}

// stopAcquisitions is the sole terminal transition for acquisition state. It
// takes the publication lock before the acquisition lock so no replay apply or
// canonical store can race retirement, then releases both before waiting for
// persistence retirement.
func (c *catchupReplayCoordinator) stopAcquisitions() (legacy, replay int) {
	if c == nil || !c.beginShutdown() {
		return 0, 0
	}
	c.lockCommit()
	legacyLedgers, replay := c.registry.stopLocked()
	legacy = len(legacyLedgers)
	retirement := c.replay.cancelLocked("shutdown")
	c.recovery.consensus = consensusRecovery{}
	c.recovery.pendingFrozenPivot = frozenPivotPendingIntent{}
	c.lastHandoffSeq = 0
	c.admission.catchupFailures = nil
	c.unlockCommit()
	c.recovery.localReplayMu.Lock()
	c.recovery.localReplayCandidates = nil
	c.recovery.localReplayMu.Unlock()

	c.view.ClearTarget()
	c.headerDiscovery.Cancel()
	c.retireLegacyAcquisitions(legacyLedgers)
	if releaseDone := c.replay.retire(retirement); releaseDone != nil {
		<-releaseDone
	}
	for {
		select {
		case <-c.replay.drainWake:
		default:
			return legacy, replay
		}
	}
}

func (c *catchupReplayCoordinator) handlePeerDisconnect(peerID peermanagement.PeerID) {
	c.objectRequests.disconnect(uint64(peerID))
	if c.stoppedForShutdown() {
		return
	}
	c.forgetPeer(peerID)
	c.registry.removePeerFromAcquisitions(uint64(peerID))
	if adaptor := c.adaptor; adaptor != nil {
		adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID{})
	}
	if c.forgetValidatorPeer != nil {
		c.forgetValidatorPeer(uint64(peerID))
	}
}

func (c *catchupReplayCoordinator) forgetPeer(peerID peermanagement.PeerID) {
	if c.stoppedForShutdown() {
		return
	}
	c.view.ForgetPeer(peerID)
	c.headerDiscovery.PeerGone(uint64(peerID))
	c.historyBackfill.PeerGone(uint64(peerID))
}

func (c *acquisitionRuntime) stoppedForShutdown() bool {
	return c.stopped.Load()
}

// catchupLedgers is the ledger service as the coordinator drives it: reading
// the local chain, admitting state work, preparing and publishing acquired or
// replayed ledgers, and recording replay faults.
type catchupLedgers interface {
	GetClosedLedger() *ledger.Ledger
	GetClosedLedgerIndex() uint32
	GetValidatedLedger() *ledger.Ledger
	GetValidatedLedgerIndex() uint32
	GetValidatedLedgerAge() time.Duration
	GetCachedLedgerByHash(hash [32]byte) (*ledger.Ledger, bool)
	GetLedgerByHash(hash [32]byte) (*ledger.Ledger, error)
	GetLedgerByHashContext(ctx context.Context, hash [32]byte) (*ledger.Ledger, error)
	GetLedgerBySequence(seq uint32) (*ledger.Ledger, error)
	HasCompleteLedger(seq uint32) bool
	HasCompleteLedgerHash(seq uint32, hash [32]byte) bool
	HasSavedHistoryOnly(seq uint32, hash [32]byte) bool
	HasLedgerPublicationGap() bool
	RetryLedgerPublication(ctx context.Context) (uint32, [32]byte)
	CompleteLedgerBelow(seq uint32) (uint32, bool)
	NewestMissingLedger(below uint32) (uint32, bool)
	FillStoredHistory(ctx context.Context, seq uint32) bool
	CleanerReacquireTarget(ctx context.Context, seq uint32) ([32]byte, uint32, bool, error)
	ValidatedPersistFailures() (consecutive, lastFailed uint32)
	IsFastLoadProvisional() bool
	NeedsInitialSync() bool

	AcquireStateAdmission(ctx context.Context) (func(), error)
	AcquireValidatedStateBase(ctx context.Context) ([32]byte, func(), bool, error)
	VerifyDetachedMaps(ctx context.Context, stateMap, txMap *shamap.SHAMap) error
	NewDetachedMapVerification(stateMap, txMap *shamap.SHAMap) *service.DetachedMapVerification
	PrepareAcquiredLedger(ctx context.Context, h *header.LedgerHeader, stateMap, txMap *shamap.SHAMap) (*service.PreparedLedger, error)
	EngineConfigForReplay(ctx context.Context, parent *ledger.Ledger) (tx.EngineConfig, error)
	PrepareReplayParent(ctx context.Context, parent *ledger.Ledger) (*service.PreparedReplayParent, error)
	ApplyReplay(ctx context.Context, replay *inbound.ReplayDelta, cfg tx.EngineConfig, authenticated bool) (*ledger.Ledger, error)
	PrepareReplayLedger(ctx context.Context, derived *ledger.Ledger, parent *service.PreparedReplayParent) (*service.PreparedLedger, error)
	StorePreparedLedger(ctx context.Context, prepared *service.PreparedLedger) error
	BootstrapPreparedLedger(ctx context.Context, prepared *service.PreparedLedger) (bool, error)
	BootstrapLedgerWithState(ctx context.Context, h *header.LedgerHeader, stateMap, txMap *shamap.SHAMap) (bool, error)
	IngestHistoricalPreparedLedger(ctx context.Context, prepared *service.PreparedLedger) error
	IngestHistoricalLedgerWithState(ctx context.Context, h *header.LedgerHeader, stateMap, txMap *shamap.SHAMap) error
	RequeueResidentLedger(seq uint32, hash [32]byte) bool
	PromoteStoredValidatedLedgerAtContext(ctx context.Context, seq uint32, expectedHash [32]byte, signTime time.Time)

	ReplayBlocked() bool
	ReplayFaultStatus() replayfault.Status
	ReplayRecoveryParent(hash [32]byte) bool
	RecordReplayAcquisitionFailure(hash [32]byte, cause error)
	RecordReplayPreparationFailure(ctx context.Context, h header.LedgerHeader, txMap *shamap.SHAMap, parent *ledger.Ledger, authenticated bool, cause error)
}

// catchupDeps are the coordinator's collaborators, fixed at construction.
type catchupDeps struct {
	ledgers             catchupLedgers
	peerSessions        peerSessionView
	floor               MinimumOnlineFloor
	forgetValidatorPeer func(uint64)
	onPeerDisconnect    func(peermanagement.PeerID)
	// history nil keeps the default 256-ledger backfill.
	history *historyPolicy
	// family nil leaves acquisitions unbacked.
	family            shamap.Family
	acquisitionMemory *shamap.AcquisitionBudget
}

func newCatchupReplayCoordinator(engine consensus.RouterEngine, adaptor *Adaptor, network routerNetworkConfig, deps catchupDeps, logger *slog.Logger) *catchupReplayCoordinator {
	if network.inboundClock == nil {
		network.inboundClock = inbound.SystemClock
	}
	history := historyPolicy{backfill: true, depth: 256}
	if deps.history != nil {
		history = *deps.history
		logger.Info("Historical ledger backfill configured", "backfill", history.backfill,
			"ledger_history", history.depth, "online_delete", history.onlineDelete)
	}
	c := &catchupReplayCoordinator{
		acquisitionRuntime: acquisitionRuntime{
			adaptor:          adaptor,
			acquisition:      network.acquisition,
			ledgers:          deps.ledgers,
			logger:           logger,
			onPeerDisconnect: deps.onPeerDisconnect,
			view:             newNetworkView(),
			lifecycleCtx:     context.Background(),
		},
		engine:              engine,
		forgetValidatorPeer: deps.forgetValidatorPeer,
		historyBackfill:     &historyBackfill{policy: history},
		fetchPacks:          newFetchPackCache(),
	}
	runtime := &c.acquisitionRuntime
	c.registry = acquisitionRegistry{
		acquisitionRuntime: runtime,
		replay:             &c.replay.replaySession,
		consensus:          &c.recovery.consensus,
		Tracker:            inbound.NewTrackerWithClockAndSweepInterval(network.inboundClock, network.inboundSweepInterval),
		deltas:             inbound.NewReplayer(logger, network.inboundClock, inbound.DefaultMaxInFlightReplays),
	}
	c.admission = acquisitionAdmission{
		acquisitionRuntime: runtime,
		registry:           &c.registry,
		peerSessions:       deps.peerSessions,
		floor:              deps.floor,
		inboundClock:       network.inboundClock,
		budget:             deps.acquisitionMemory,
	}
	if deps.family != nil {
		if c.admission.budget == nil {
			c.admission.budget = shamap.NewAcquisitionBudget(0)
		}
		c.acquisitionStore = newAcquisitionStoreLane(deps.family, logger, acquisitionStoreQueueDepth)
		c.acquisitionStore.memory = c.admission.budget
	}
	headers, _ := c.acquisition.(headerDiscoveryNetwork)
	c.headerDiscovery = &headerDiscovery{
		view:            c.view,
		network:         headers,
		host:            c,
		findAcquisition: c.registry.findAcquisition,
		choosePeer:      c.admission.chooseAcquisitionPeer,
		stopped:         &c.stopped,
		logger:          logger,
	}
	c.recovery = acquisitionRecovery{
		acquisitionRuntime: runtime,
		registry:           &c.registry,
		admission:          &c.admission,
		replay:             &c.replay,
		headerDiscovery:    c.headerDiscovery,
		host:               c,
	}
	c.replay = replayPipeline{
		acquisitionRuntime: runtime,
		registry:           &c.registry,
		admission:          &c.admission,
		host:               c,
		fallback:           c.recovery.fallbackStandardReplayAcquisition,
		drainWake:          make(chan struct{}, 1),
		results:            make(chan *standardReplayDrainResult, 1),
	}
	if c.admission.budget != nil {
		c.registry.deltas.SetMemoryBudget(c.admission.budget)
	}
	return c
}

func (c *catchupReplayCoordinator) maintenanceTick() {
	if c.stoppedForShutdown() {
		return
	}
	c.recovery.expireReplayAvailabilityRetries()
	c.retryAcquisitionCompletions()

	c.recovery.retryReplayDeltas()
	now := time.Now()

	c.registry.Sweep()
	// Retry the actionable standard-replay head before rearming unrelated
	// acquisitions or extending the prepared suffix.
	c.recovery.retryAvailability(now)
	if generation, seq, hash, peerID, ok := c.recovery.exhaustedHead(); ok {
		c.recovery.reserveReplacement(generation, seq, hash, peerID, now)
	}
	c.retryInboundLedgerAcquisitions(c.admission.inboundClock.Now())
	c.retryReplayHeadTail(now)
	c.replay.reportReplayHead(now)
	c.headerDiscovery.Tick(now)
	c.recovery.retryReplacement(now)
	c.recovery.rebootstrapFrozenPivotIfStalled(now)

	// Timer-driven catch-up re-arm (rippled LedgerMaster::doAdvance cadence): a
	// reaped/failed sole acquisition (cap=1) can't park catch-up until the next
	// gossip event. No-ops while an acquisition is in flight or the target is
	// reached; startLedgerAcquisition dedups the in-flight hash.
	c.armConsensusCatchup()
	c.retryLedgerPublication()

	// History backfill of the newest missing ledger (rippled fetchForHistory
	// from doAdvance), off the consensus catch-up slot.
	c.armHistoryBackfill()

	// Expire stale fetch-pack nodes so the cache doesn't retain a stalled
	// acquisition's nodes past their usefulness.
	c.fetchPacks.sweep(time.Now())
}

func (c *catchupReplayCoordinator) retryLedgerPublication() {
	svc := c.ledgers
	if svc == nil || !svc.HasLedgerPublicationGap() || !c.publicationRunning.CompareAndSwap(false, true) {
		return
	}
	if !c.runLifecycleTask(func(ctx context.Context) {
		defer c.publicationRunning.Store(false)
		seq, hash := svc.RetryLedgerPublication(ctx)
		if seq != 0 && ctx.Err() == nil {
			c.admission.startGenericAcquisition(hash, seq)
		}
	}) {
		c.publicationRunning.Store(false)
	}
}

func (c *catchupReplayCoordinator) retryInboundLedgerAcquisitions(now time.Time) {
	workLane := c.currentAcquisitionWork()
	for _, il := range c.registry.Active() {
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
