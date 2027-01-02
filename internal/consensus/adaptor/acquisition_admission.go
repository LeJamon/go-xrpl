package adaptor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/shamap"
)

type acquisitionAdmission struct {
	*acquisitionRuntime
	registry        *acquisitionRegistry
	peerSessions    peerSessionView
	floor           MinimumOnlineFloor
	inboundClock    inbound.Clock
	budget          *shamap.AcquisitionBudget
	catchupFailures map[[32]byte]time.Time
}

func (a *acquisitionAdmission) minimumOnline() uint32 {
	if floor := a.floor; floor != nil {
		return floor.MinimumOnline()
	}
	return 0
}

func (a *acquisitionAdmission) belowFloor(seq uint32) bool {
	return seq < a.minimumOnline()
}

func (a *acquisitionAdmission) admitInboundHeader(seq uint32) error {
	if !a.belowFloor(seq) {
		return nil
	}
	return fmt.Errorf("ledger %d is below the minimum online floor", seq)
}

func (a *acquisitionAdmission) acquisitionOpts() []inbound.Option {
	return append(a.baseAcquisitionOpts(), inbound.WithHeaderAdmission(a.admitInboundHeader))
}

func (a *acquisitionAdmission) baseAcquisitionOpts() []inbound.Option {
	opts := []inbound.Option{inbound.WithClock(a.inboundClock)}
	if a.acquisitionStore != nil {
		opts = append(opts, inbound.WithFamily(a.acquisitionStore.scope()))
	}
	if a.budget != nil {
		opts = append(opts, inbound.WithAcquisitionBudget(a.budget))
	}
	return opts
}

func (a *acquisitionAdmission) invalidFutureLedgerSequence(seq uint32) bool {
	svc := a.ledgers
	if svc == nil || svc.GetValidatedLedgerAge() > 10*time.Second {
		return false
	}
	validated := svc.GetValidatedLedgerIndex()
	return seq > validated && seq-validated > 10
}

func (a *acquisitionAdmission) acquireReplayParent(seq uint32, hash [32]byte) error {
	a.acquisitionMu.Lock()
	defer a.unlockAcquisition()
	a.admitFullStateLocked(seq, hash, 0, fullStateAdmissionRepair)
	if !a.registry.isAcquiringLocked(hash) {
		return fmt.Errorf("could not acquire replay parent %x", hash)
	}
	return nil
}

const acquisitionFailureCooldown = time.Minute

func (a *acquisitionAdmission) markFailedCatchupAcquisition(hash [32]byte) {
	a.acquisitionMu.Lock()
	defer a.acquisitionMu.Unlock()
	if a.catchupFailures == nil {
		a.catchupFailures = make(map[[32]byte]time.Time)
	}
	now := time.Now()
	for failedHash, retryAfter := range a.catchupFailures {
		if !now.Before(retryAfter) {
			delete(a.catchupFailures, failedHash)
		}
	}
	a.catchupFailures[hash] = now.Add(acquisitionFailureCooldown)
}

func (a *acquisitionAdmission) catchupRetryBlocked(hash [32]byte, now time.Time) bool {
	a.acquisitionMu.Lock()
	defer a.acquisitionMu.Unlock()
	return a.catchupRetryBlockedLocked(hash, now)
}

// Caller holds acquisitionMu.
func (a *acquisitionAdmission) catchupRetryBlockedLocked(hash [32]byte, now time.Time) bool {
	retryAfter, ok := a.catchupFailures[hash]
	if ok && !now.Before(retryAfter) {
		delete(a.catchupFailures, hash)
		return false
	}
	return ok
}

// canAdmitCatchupLocked atomically combines hash deduplication with capacity
// admission. Gossip and validation paths use the speculative limit so the exact
// WrongLedger target can always claim the final slot.
func (a *acquisitionAdmission) canAdmitCatchupLocked(hash [32]byte, limit int) bool {
	if a.registry.isAcquiringLocked(hash) {
		return true
	}
	return a.registry.protectedCatchupInFlightLocked() < limit
}

func (a *acquisitionAdmission) startWithParentLocked(seq uint32, hash [32]byte, peerID uint64, parent *ledger.Ledger) {
	if a.stoppedForShutdown() || a.catchupRetryBlockedLocked(hash, time.Now()) || a.registry.isAcquiringLocked(hash) {
		return
	}
	if svc := a.ledgers; svc != nil {
		if _, held := svc.GetCachedLedgerByHash(hash); held {
			return
		}
	}

	if parent == nil {
		parent = a.adaptor.GetParentLedgerForReplay(seq)
	}
	if selected, ok := a.resolveAcquisitionPeer(seq, hash, peerID); ok {
		peerID = selected
	}
	if parent != nil && a.acquisition.PeerSupportsReplay(peerID) &&
		a.acquisitionPeerRank(peerID, seq, hash, time.Now()) >= peerUnknown {
		if err := a.startReplayDeltaAcquisition(seq, hash, peerID, parent); err == nil {
			return
		}
	}
	if parent != nil {
		a.startTransactionOnlyLocked(seq, hash, peerID)
		return
	}
	a.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionCatchup)
}

// Caller holds acquisitionMu. A failed send releases the reserved slot.
func (a *acquisitionAdmission) startReplayDeltaAcquisition(seq uint32, hash [32]byte, peerID uint64, parent *ledger.Ledger) error {
	if a.stoppedForShutdown() {
		return context.Canceled
	}
	if a.replayFaultBlocked() {
		return replayfault.ErrBlocked
	}
	if a.registry.replayNeedsFullStateLocked(hash) {
		return errors.New("ledger requires full-state acquisition after replay failure")
	}
	if a.registry.replay.ownsEntryLocked(hash) {
		return inbound.ErrAcquisitionExists
	}
	if _, err := a.registry.deltas.Acquire(hash, peerID, parent); err != nil {
		return err
	}
	a.logger.Info("starting replay delta acquisition",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
	)
	a.replayDeltaRequested.Add(1)
	if err := a.acquisition.RequestReplayDelta(peerID, hash); err != nil {
		a.logger.Warn("failed to request replay delta from peer", "error", err)
		a.registry.deltas.Abandon(hash)
		return err
	}
	return nil
}

// Caller holds acquisitionMu.
func (a *acquisitionAdmission) startTransactionOnlyLocked(seq uint32, hash [32]byte, peerID uint64) (*inbound.Ledger, bool) {
	if a.replayFaultBlocked() {
		return nil, false
	}
	replay := a.registry.replay
	if entry := replay.entries[seq]; replay.phase.isActive() && entry != nil &&
		entry.generation == replay.generation && entry.hash == hash &&
		(!entry.readyAt.IsZero() || entry.replayMemoryPending || entry.replayMemoryActive != 0) {
		return nil, false
	}
	if a.registry.replayNeedsFullStateLocked(hash) {
		a.admitFullStateLocked(seq, hash, peerID, fullStateAdmissionRepair)
		return a.registry.Find(hash), false
	}
	if seq != 0 && a.belowFloor(seq) {
		return nil, false
	}
	if a.registry.handingOffLocked(hash) {
		return nil, false
	}
	if a.registry.deltas.Has(hash) {
		return nil, false
	}
	if svc := a.ledgers; svc != nil {
		if _, held := svc.GetCachedLedgerByHash(hash); held {
			return nil, false
		}
	}

	opts := append(a.acquisitionOpts(), inbound.WithTransactionOnly())
	il, created := a.registry.GetOrCreateWithSequence(hash, seq, func() *inbound.Ledger {
		return inbound.New(hash, seq, peerID, a.logger, opts...)
	})
	if !created {
		return il, false
	}

	a.logger.Info("starting ledger replay acquisition (standard tx-only)",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
	)

	a.requestInitialLedgerBaseLocked(il, "failed to request replay ledger base from peer")
	return il, true
}

type fullStateAdmissionPurpose uint8

const (
	fullStateAdmissionCatchup fullStateAdmissionPurpose = iota
	fullStateAdmissionRepair
	fullStateAdmissionReplacement
)

type fullStateAdmissionOutcome uint8

const (
	fullStateAdmissionRejected fullStateAdmissionOutcome = iota
	fullStateAdmissionDeferred
	fullStateAdmissionJoined
	fullStateAdmissionStarted
)

type fullStateAdmission struct {
	outcome     fullStateAdmissionOutcome
	acquisition *inbound.Ledger
}

func joinFullState(il *inbound.Ledger) fullStateAdmission {
	outcome := fullStateAdmissionDeferred
	if il != nil && !il.TransactionOnly() && il.Reason() == inbound.ReasonConsensus {
		outcome = fullStateAdmissionJoined
	}
	return fullStateAdmission{outcome: outcome, acquisition: il}
}

// Caller holds acquisitionMu. Deferred admission leaves replay ownership intact.
func (a *acquisitionAdmission) admitFullStateLocked(
	seq uint32,
	hash [32]byte,
	peerID uint64,
	purpose fullStateAdmissionPurpose,
) fullStateAdmission {
	if a.stoppedForShutdown() {
		return fullStateAdmission{outcome: fullStateAdmissionRejected}
	}
	blocked := a.replayFaultBlocked()
	repairParent := blocked && purpose != fullStateAdmissionCatchup && a.ledgers.ReplayRecoveryParent(hash)
	if blocked && !repairParent {
		return fullStateAdmission{outcome: fullStateAdmissionRejected}
	}
	if a.catchupRetryBlockedLocked(hash, time.Now()) {
		return fullStateAdmission{outcome: fullStateAdmissionDeferred}
	}
	if !repairParent && seq != 0 && a.belowFloor(seq) {
		return fullStateAdmission{outcome: fullStateAdmissionRejected}
	}
	if a.registry.handingOffLocked(hash) {
		return fullStateAdmission{outcome: fullStateAdmissionDeferred}
	}
	if svc := a.ledgers; svc != nil && !repairParent && purpose != fullStateAdmissionReplacement {
		if held, ok := svc.GetCachedLedgerByHash(hash); ok {
			heldSeq := seq
			if heldSeq == 0 {
				heldSeq = held.Sequence()
			}
			if svc.HasCompleteLedgerHash(heldSeq, hash) {
				return fullStateAdmission{outcome: fullStateAdmissionRejected}
			}
		}
	}
	if a.registry.deltas.Has(hash) {
		return fullStateAdmission{outcome: fullStateAdmissionDeferred}
	}

	if existing := a.registry.Find(hash); existing != nil {
		if existing.Reason() != inbound.ReasonConsensus {
			return fullStateAdmission{outcome: fullStateAdmissionDeferred}
		}
		if seq != 0 && existing.Seq() != 0 && existing.Seq() != seq {
			return fullStateAdmission{outcome: fullStateAdmissionRejected}
		}
		il, _ := a.registry.GetOrCreateWithSequence(hash, seq, func() *inbound.Ledger { return nil })
		return joinFullState(il)
	}

	// Prepared successors and targets also belong to the replay owner.
	if a.registry.replay.phase.isActive() && purpose == fullStateAdmissionCatchup {
		return fullStateAdmission{outcome: fullStateAdmissionDeferred}
	}
	if !a.canAdmitProvisionalFullStateLocked(hash) {
		return fullStateAdmission{outcome: fullStateAdmissionDeferred}
	}
	peerID, found := a.resolveAcquisitionPeer(seq, hash, peerID)
	if !found {
		peers := a.acquisition.SelectLedgerPeers(hash, seq, nil, 1)
		if len(peers) == 0 {
			return fullStateAdmission{outcome: fullStateAdmissionDeferred}
		}
		peerID = peers[0]
	}

	il, created := a.registry.GetOrCreateWithSequence(hash, seq, func() *inbound.Ledger {
		return inbound.New(hash, seq, peerID, a.logger, a.acquisitionOpts()...)
	})
	if !created {
		return joinFullState(il)
	}

	a.logger.Info("starting ledger acquisition (legacy)",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
	)

	a.requestInitialLedgerBaseLocked(il, "failed to request ledger base from peer")
	return fullStateAdmission{outcome: fullStateAdmissionStarted, acquisition: il}
}

// Caller holds acquisitionMu.
func (a *acquisitionAdmission) canAdmitProvisionalFullStateLocked(hash [32]byte) bool {
	return a.ledgers == nil || !a.ledgers.IsFastLoadProvisional() ||
		a.registry.Find(hash) != nil || a.registry.handingOffLocked(hash) ||
		a.registry.fullStateCountLocked() < maxConcurrentProvisionalFullStateCatchup
}

const acquisitionPeerStart = 5

func (a *acquisitionAdmission) requestInitialLedgerBaseLocked(il *inbound.Ledger, logMessage string) {
	a.requestInitialLedgerBase(il, logMessage, a.disconnectedPeers, a.deferPeerDisconnectLocked)
}

func (a *acquisitionAdmission) requestInitialLedgerBase(
	il *inbound.Ledger,
	logMessage string,
	disconnectedPeers []peermanagement.PeerID,
	disconnected func(peermanagement.PeerID),
) {
	attempted := make(map[uint64]struct{}, len(disconnectedPeers))
	for _, peerID := range disconnectedPeers {
		id := uint64(peerID)
		attempted[id] = struct{}{}
		il.RemovePeer(id)
	}
	excluded := il.Peers()
	remaining := acquisitionPeerStart - len(excluded)
	if remaining > 0 {
		for id := range attempted {
			excluded = append(excluded, id)
		}
		for _, peerID := range a.acquisition.SelectLedgerPeers(il.Hash(), il.Seq(), excluded, remaining) {
			il.AddPeerBounded(peerID, acquisitionPeerStart)
		}
	}
	requested := false
	for _, candidate := range il.Peers() {
		if _, disconnected := attempted[candidate]; disconnected {
			il.RemovePeer(candidate)
			continue
		}
		attempted[candidate] = struct{}{}
		if a.requestLedgerBaseFromPeer(il, candidate, logMessage, disconnected) {
			requested = true
		}
	}
	if !requested {
		a.requestLedgerBaseExcluding(il, 0, logMessage, attempted, disconnected)
	}
}

func (a *acquisitionAdmission) requestLedgerBase(il *inbound.Ledger, peerID uint64, logMessage string) bool {
	return a.requestLedgerBaseExcluding(il, peerID, logMessage, make(map[uint64]struct{}), a.onPeerDisconnect)
}

func (a *acquisitionAdmission) requestLedgerBaseExcluding(il *inbound.Ledger, peerID uint64, logMessage string, excluded map[uint64]struct{}, disconnected func(peermanagement.PeerID)) bool {
	for {
		if peerID == 0 {
			var ok bool
			peerID, ok = a.chooseAcquisitionPeer(il.Seq(), il.Hash(), 0, excluded, false)
			if !ok {
				return false
			}
		}

		if a.requestLedgerBaseFromPeer(il, peerID, logMessage, disconnected) {
			return true
		}
		excluded[peerID] = struct{}{}
		peerID = 0
	}
}

func (a *acquisitionAdmission) requestLedgerBaseFromPeer(il *inbound.Ledger, peerID uint64, logMessage string, disconnected func(peermanagement.PeerID)) bool {
	if a.stoppedForShutdown() {
		return false
	}
	il.AddPeer(peerID)
	err := a.acquisition.RequestLedgerBaseFromPeer(peerID, il.Hash(), il.Seq(), il.Timeouts() > 0)
	if err == nil {
		return true
	}
	a.logger.Warn(logMessage, "error", err, "peer", peerID)
	if !isAcquisitionDisconnectError(err) {
		return true
	}
	il.RemovePeer(peerID)
	disconnected(peermanagement.PeerID(peerID))
	return false
}

// Maintenance can select a peer later if none is connected at creation time.
func (a *acquisitionAdmission) startGenericAcquisition(hash [32]byte, seq uint32) (map[string]any, bool) {
	_, progress, _ := a.startGenericAcquisitionWithLocal(hash, seq, nil, nil)
	return progress, progress != nil
}

func (a *acquisitionAdmission) startGenericAcquisitionWithLocal(
	hash [32]byte, seq uint32, local inbound.LocalLookup, requestNodes func(*inbound.Ledger),
) (*ledger.Ledger, map[string]any, error) {
	if a.stoppedForShutdown() {
		return nil, nil, nil
	}
	if svc := a.ledgers; svc != nil {
		status := svc.ReplayFaultStatus()
		if status.Blocked && (status.Fault == nil || hash == status.Fault.ParentHash || hash == status.Fault.TargetHash) {
			return nil, nil, nil
		}
	}
	return a.registry.RequestLocal(hash, seq, func() *inbound.Ledger {
		// Only scheduled work with a known sequence uses the online-delete floor.
		opts := a.baseAcquisitionOpts
		if local == nil && seq != 0 {
			opts = a.acquisitionOpts
		}
		return inbound.NewGeneric(hash, seq, 0, a.logger, opts()...)
	}, func(il *inbound.Ledger) {
		if il.NeedsHeader() {
			a.requestInitialLedgerBase(il, "ledger_request: failed to request ledger base", nil, a.onPeerDisconnect)
		} else if requestNodes != nil {
			for _, peer := range a.acquisition.SelectLedgerPeers(hash, il.Seq(), nil, acquisitionPeerStart) {
				il.AddPeerBounded(peer, acquisitionPeerStart)
			}
			if il.PeerID() == 0 {
				if peer, ok := a.resolveAcquisitionPeer(il.Seq(), hash, 0); ok {
					il.AddPeer(peer)
				}
			}
			requestNodes(il)
		}
		a.logger.Info("starting ledger acquisition (generic, ledger_request)",
			"seq", seq,
			"hash", fmt.Sprintf("%x", hash[:8]),
			"peer", il.PeerID(),
		)
	}, local)
}
