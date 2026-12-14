package adaptor

import (
	"context"
	"errors"
	"sync"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// NewRouter takes its network roles from the adaptor's sender; only
// dependency options apply.
func NewRouter(engine consensus.RouterEngine, adaptor *Adaptor, inbox <-chan *peermanagement.InboundMessage, opts ...fixtureOption) *Router {
	var cfg fixtureConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	deps := cfg.routerDeps()
	if adaptor != nil {
		if deps.ledgers == nil {
			deps.ledgers = adaptor.routerLedgers
		}
		if deps.catchupDeps.ledgers == nil {
			deps.catchupDeps.ledgers = adaptor.catchupLedgers
		}
	}
	network := routerNetworkConfig{}
	if adaptor != nil {
		network.gossip, _ = adaptor.sender.(gossipNetwork)
		network.txSet, _ = adaptor.sender.(txSetNetwork)
		network.acquisition, _ = adaptor.sender.(ledgerAcquisitionNetwork)
		network.serve, _ = adaptor.sender.(ledgerServeNetwork)
	}
	return newRouter(engine, adaptor, inbox, network, deps)
}

func (r *Router) lifecycleContext() context.Context {
	r.lifecycleMu.RLock()
	defer r.lifecycleMu.RUnlock()
	return r.lifecycleCtx
}

func (r *Router) cachedManifestFrames() [][]byte {
	frames, _ := r.cachedManifestSnapshot()
	return frames
}

// claim atomically reserves the expensive ingress processing for one worker.
// Duplicates refresh cache retention but do not extend the process interval.
func (s *transactionSuppression) claim(hash [32]byte, peerID uint64) (shouldProcess, bad bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.evictExpiredLocked(now)
	entry := s.entryLocked(hash, peerID, now)
	return s.claimContextLocked(entry, now, 0, entry.bad)
}

func (s *messageSuppression) seenRecently(hash [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry, ok := s.entries[hash]
	if !ok {
		return false
	}
	if s.expired(entry, now) {
		s.removeLocked(hash)
		return false
	}
	entry.seenAt = now
	s.order.MoveToBack(entry.order)
	return true
}

// catchupInFlight counts active consensus-reason acquisitions across both the
// legacy fetchTracker and the replay-delta replayer. Generic (RPC-driven)
// acquisitions are excluded so an arbitrary fetch never consumes a catch-up slot.
func (c *catchupReplayCoordinator) catchupInFlight() int {
	return c.registry.CountReason(inbound.ReasonConsensus) + c.registry.deltas.Count()
}

func (c *catchupReplayCoordinator) startLedgerAcquisitionLegacy(seq uint32, hash [32]byte, peerID uint64) {
	if c.stoppedForShutdown() {
		return
	}
	if _, _, _, err := c.recovery.localReplayReplacementCandidate(seq, hash); err == nil {
		return
	}
	c.acquisitionMu.Lock()
	defer c.unlockAcquisition()
	c.admission.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionCatchup)
}

// holdCommit holds the publication lock alone, as an in-flight store does.
func (c *catchupReplayCoordinator) holdCommit() (release func()) {
	c.replayCommitMu.Lock()
	return sync.OnceFunc(c.replayCommitMu.Unlock)
}

func (c *catchupReplayCoordinator) commitLockFree() bool {
	if !c.replayCommitMu.TryLock() {
		return false
	}
	c.replayCommitMu.Unlock()
	return true
}

func (c *catchupReplayCoordinator) storeVerifiedLedger(l *ledger.Ledger) (header.LedgerHeader, bool, error) {
	if c.stoppedForShutdown() {
		return header.LedgerHeader{}, false, context.Canceled
	}
	svc := c.ledgers
	if svc == nil {
		return header.LedgerHeader{}, false, errors.New("no ledger service")
	}
	ctx := c.lifecycleContext()
	prepared, err := c.prepareReplayLedgerForPublication(ctx, l)
	if err != nil {
		return header.LedgerHeader{}, false, err
	}
	if !c.lockCommitContext(ctx) {
		prepared.Release()
		if err := ctx.Err(); err != nil {
			return header.LedgerHeader{}, false, err
		}
		return header.LedgerHeader{}, false, context.Canceled
	}
	defer c.replayCommitMu.Unlock()
	defer prepared.Release()
	if c.stoppedForShutdown() {
		return header.LedgerHeader{}, false, context.Canceled
	}
	initialCandidate, err := svc.BootstrapPreparedLedger(ctx, prepared)
	if err != nil {
		return header.LedgerHeader{}, false, err
	}
	return l.Header(), initialCandidate, nil
}

// prepareReplayLedgerForPublication performs parent and detached-map
// admission before replayCommitMu is acquired. A parent proof is an
// optimization; generic publication remains correct when the parent is not
// available and the service performs a complete child walk.
func (c *catchupReplayCoordinator) prepareReplayLedgerForPublication(
	ctx context.Context,
	l *ledger.Ledger,
) (*service.PreparedLedger, error) {
	if l == nil {
		return nil, errors.New("nil ledger")
	}
	svc := c.ledgers
	if svc == nil {
		return nil, errors.New("no ledger service")
	}
	var parentProof *service.PreparedReplayParent
	if parent, err := svc.GetLedgerByHash(l.ParentHash()); err == nil && parent != nil {
		parentProof, _ = svc.PrepareReplayParent(ctx, parent)
	}
	if parentProof != nil {
		defer parentProof.Release()
	}
	return svc.PrepareReplayLedger(ctx, l, parentProof)
}

func (r *Router) handleInboundLedgerData(il *inbound.Ledger, ld *message.LedgerData, peerID uint64) bool {
	consumed, _ := r.catchupReplay.handleInboundLedgerDataOwned(il, ld, peerID, nil)
	return consumed
}

// failInboundAcquisition reaps an acquisition whose retry budget is exhausted.
// For a consensus-driven acquisition it also tells the engine, so a node pinned
// in wrongLedger on an unacquirable ledger can drop to a recoverable resync
// rather than starving the ledger loop into a fatal watchdog abort (issue #985).
func (c *catchupReplayCoordinator) failInboundAcquisition(il *inbound.Ledger) {
	if il == nil {
		return
	}
	c.failInboundAcquisitionWithSnapshot(
		il,
		il.Snapshot(),
		inboundAcquisitionTimerFailure(il),
		standardReplayFailureAvailability,
	)
}
