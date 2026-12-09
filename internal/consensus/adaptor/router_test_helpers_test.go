package adaptor

import (
	"context"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// NewRouter creates a new Router.
func NewRouter(engine consensus.RouterEngine, adaptor *Adaptor, inbox <-chan *peermanagement.InboundMessage) *Router {
	network := routerNetworkConfig{}
	if adaptor != nil {
		network.gossip, _ = adaptor.sender.(gossipNetwork)
		network.txSet, _ = adaptor.sender.(txSetNetwork)
		network.acquisition, _ = adaptor.sender.(ledgerAcquisitionNetwork)
		network.serve, _ = adaptor.sender.(ledgerServeNetwork)
	}
	return newRouter(engine, adaptor, inbox, network, routerDeps{})
}

func (r *Router) lifecycleContext() context.Context {
	r.lifecycleMu.RLock()
	defer r.lifecycleMu.RUnlock()
	return r.lifecycleCtx
}

// cachedManifestFrames returns the encoded TMManifests frames for the
// current state of the manifest cache, building it on demand and
// reusing it across calls until the cache's Sequence advances — so a
// burst of post-handshake emissions reuses the same encoded bytes
// instead of re-walking the cache per peer.
//
// Returns nil when the cache is unwired, empty, or fails to encode.
// Encode failures are NOT cached so a transient error doesn't pin a
// stale frame; the next caller re-attempts.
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
	return c.fetchTracker.CountReason(inbound.ReasonConsensus) + c.replayer.Count()
}

// startLedgerAcquisitionLegacy requests the full ledger (header + state
// tree) from a peer using the legacy mtGET_LEDGER protocol. This is the
// fallback path when the parent isn't locally available or replay-delta
// verification fails.
//
// Callers that enter via startLedgerAcquisition already consult
// isAcquiring across both paths — but we still re-check here because
// maintenanceTick and the replay-delta fallback paths can enter
// directly, bypassing the unified entry point.
func (c *catchupReplayCoordinator) startLedgerAcquisitionLegacy(seq uint32, hash [32]byte, peerID uint64) {
	if c.stoppedForShutdown() {
		return
	}
	if _, _, _, err := c.localReplayReplacementCandidate(seq, hash); err == nil {
		return
	}
	c.acquisitionMu.Lock()
	defer c.acquisitionMu.Unlock()
	c.startLedgerAcquisitionLegacyLocked(seq, hash, peerID)
}

func (c *catchupReplayCoordinator) storeVerifiedLedger(l *ledger.Ledger) (header.LedgerHeader, bool, error) {
	if c.stoppedForShutdown() {
		return header.LedgerHeader{}, false, context.Canceled
	}
	svc := c.adaptor.LedgerService()
	if svc == nil {
		return header.LedgerHeader{}, false, errors.New("no ledger service")
	}
	ctx := c.lifecycleContext()
	prepared, err := c.prepareReplayLedgerForPublication(ctx, l)
	if err != nil {
		return header.LedgerHeader{}, false, err
	}
	if !c.lockReplayCommitContext(ctx) {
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
	svc := c.adaptor.LedgerService()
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

// handleInboundLedgerData feeds LedgerData to the given InboundLedger
// acquisition (already matched by hash in handleLedgerData). Returns true if
// the data was consumed by the acquisition.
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
