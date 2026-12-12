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
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/shamap"
)

// catchupReplayCoordinator owns acquisition, catch-up targets, and replay. Router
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
	// Immutable service dependencies are supplied by Router construction. They
	// are the narrow services needed by catch-up/replay transitions; the
	// coordinator never reaches back into Router for mutable state.
	engine              consensus.RouterEngine
	adaptor             *Adaptor
	ledgers             catchupLedgers
	acquisition         ledgerAcquisitionNetwork
	peerSessions        peerSessionView
	logger              *slog.Logger
	floor               MinimumOnlineFloor
	forgetValidatorPeer func(uint64)
	onPeerDisconnect    func(peermanagement.PeerID)

	view            *networkView
	headerDiscovery *headerDiscovery
	historyBackfill *historyBackfill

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

	acquisitionMemory *shamap.AcquisitionBudget
	acquisitionStore  *acquisitionStoreLane
	// acquisitionWork is published by Router.Run; without it work runs inline.
	acquisitionWork          atomic.Pointer[acquisitionWorkLane]
	standardReplayMemoryWake atomic.Bool
	// The cached budget wake channels are owned by the Router loop.
	acquisitionMemoryCh      <-chan struct{}
	acquisitionMemoryLocalCh <-chan struct{}
	completionMu             sync.Mutex
	completionTasks          [2]*acquisitionCompletionTask
	legacyDeltaTask          *legacyDeltaTask
	legacyDeltaRetryAt       time.Time
	completionResults        chan *acquisitionCompletionResult
	completionWake           chan struct{}

	fastSyncCounters

	acquisitionMu             sync.Mutex
	catchupFailures           map[[32]byte]time.Time
	disconnectedPeers         []peermanagement.PeerID
	replayFaultBlockWarningID atomic.Value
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

func (c *catchupReplayCoordinator) closeAcquisitionMemoryBudget() bool {
	return c == nil || c.acquisitionMemory.Close()
}

func (c *catchupReplayCoordinator) acquisitionMemoryChangedChannel() <-chan struct{} {
	if c == nil {
		return nil
	}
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
	budget := c.acquisitionMemory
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
	if budget := c.acquisitionMemory; budget != nil {
		c.acquisitionMemoryCh = budget.Changed()
		c.acquisitionMemoryLocalCh = budget.LocalChanged()
	}
	if c.standardReplayMemoryWake.Load() {
		c.retryStandardReplayMemory()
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
	c.lockCommit()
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
	c.catchupFailures = nil
	c.unlockCommit()
	c.localReplayMu.Lock()
	c.localReplayCandidates = nil
	c.localReplayMu.Unlock()

	c.view.ClearTarget()
	c.headerDiscovery.Cancel()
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
	if c.acquisitionStore != nil {
		opts = append(opts, inbound.WithFamily(c.acquisitionStore.scope()))
	}
	if c.acquisitionMemory != nil {
		opts = append(opts, inbound.WithAcquisitionBudget(c.acquisitionMemory))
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
	svc := c.ledgers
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
	c.view.ForgetPeer(peerID)
	c.headerDiscovery.PeerGone(uint64(peerID))
	c.historyBackfill.PeerGone(uint64(peerID))
}

func (c *catchupReplayCoordinator) stoppedForShutdown() bool {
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
	CompleteLedgerBelow(seq uint32) (uint32, bool)
	NewestMissingLedger(below uint32) (uint32, bool)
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
		engine:                    engine,
		adaptor:                   adaptor,
		acquisition:               network.acquisition,
		peerSessions:              deps.peerSessions,
		logger:                    logger,
		floor:                     deps.floor,
		forgetValidatorPeer:       deps.forgetValidatorPeer,
		onPeerDisconnect:          deps.onPeerDisconnect,
		view:                      newNetworkView(),
		historyBackfill:           &historyBackfill{policy: history},
		replayer:                  inbound.NewReplayer(logger, network.inboundClock, inbound.DefaultMaxInFlightReplays),
		fetchTracker:              inbound.NewTrackerWithClockAndSweepInterval(network.inboundClock, network.inboundSweepInterval),
		fetchPacks:                newFetchPackCache(),
		inboundClock:              network.inboundClock,
		catchupFailures:           make(map[[32]byte]time.Time),
		replayAvailabilityRetries: make(map[[32]byte]replayAvailabilityRetryState),
		replayFallbackRequired:    make(map[[32]byte]uint32),
		standardReplayDrainWake:   make(chan struct{}, 1),
		standardReplayResults:     make(chan *standardReplayDrainResult, 1),
		lifecycleCtx:              context.Background(),
		acquisitionMemory:         deps.acquisitionMemory,
	}
	if deps.family != nil {
		if c.acquisitionMemory == nil {
			c.acquisitionMemory = shamap.NewAcquisitionBudget(0)
		}
		c.acquisitionStore = newAcquisitionStoreLane(deps.family, logger, acquisitionStoreQueueDepth)
		c.acquisitionStore.memory = c.acquisitionMemory
	}
	headers, _ := c.acquisition.(headerDiscoveryNetwork)
	c.headerDiscovery = &headerDiscovery{view: c.view, network: headers, host: c, stopped: &c.stopped, logger: logger}
	if c.acquisitionMemory != nil {
		c.replayer.SetMemoryBudget(c.acquisitionMemory)
	}
	if adaptor != nil {
		c.ledgers = adaptor.ledgerService
	}
	return c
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
			if svc := c.ledgers; parent != nil && svc != nil {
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
	c.headerDiscovery.Tick(now)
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
