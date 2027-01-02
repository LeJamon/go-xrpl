package adaptor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
)

func (c *catchupReplayCoordinator) historySequenceAllowed(seq uint32) bool {
	svc := c.ledgers
	if svc == nil {
		return false
	}
	return c.historyBackfill.Allowed(svc.GetValidatedLedgerIndex(), seq, c.admission.minimumOnline(), c.completeLedgerBelow)
}

func (c *catchupReplayCoordinator) historyRetained(tip, seq uint32) bool {
	return c.historyBackfill.policy.retains(tip, seq, c.admission.minimumOnline(), c.completeLedgerBelow)
}

func (c *catchupReplayCoordinator) completeLedgerBelow(seq uint32) bool {
	if c.ledgers == nil {
		return false
	}
	_, complete := c.ledgers.CompleteLedgerBelow(seq)
	return complete
}

// pruneHistoryBackfill is called as the validated tip advances and on maintenance
// even when catch-up prevents new history work. Retirement cancels worker I/O;
// dropping only the cursor would leave a yielding full-state walk running.
func (c *catchupReplayCoordinator) pruneHistoryBackfill(tip uint32) {
	c.historyBackfill.Prune(func(seq uint32) bool { return c.historyRetained(tip, seq) })
	var retired []*inbound.Ledger
	c.acquisitionMu.Lock()
	for _, candidate := range c.registry.Active() {
		if candidate.Reason() != inbound.ReasonHistory {
			continue
		}
		if !c.historyRetained(tip, candidate.Seq()) {
			if c.registry.discardInboundAcquisitionLocked(candidate) {
				retired = append(retired, candidate)
			}
		}
	}
	c.acquisitionMu.Unlock()
	c.retireLegacyAcquisitions(retired)
	if len(retired) != 0 {
		c.logger.Info("Canceled historical acquisitions outside retention window",
			"validated_seq", tip, "minimum_seq", historyWindowMinimum(tip, c.historyBackfill.policy.depth), "canceled", len(retired))
	}
}

func (c *catchupReplayCoordinator) discardHistoryAcquisition(il *inbound.Ledger, reason string) {
	c.acquisitionMu.Lock()
	removed := c.registry.discardInboundAcquisitionLocked(il)
	c.acquisitionMu.Unlock()
	if removed {
		c.retireLegacyAcquisitions([]*inbound.Ledger{il})
		c.logger.Info("Canceled historical acquisition", "seq", il.Seq(), "reason", reason)
	}
}

// armHistoryBackfill drives one backward history-backfill acquisition from the
// maintenance tick (rippled fetchForHistory from doAdvance). Locally-held
// ledgers advance the walk without a fetch; it ends at the gap floor, the
// online-delete floor, or genesis. At most one ReasonHistory acquisition runs,
// never in the consensus catch-up slot. Nothing runs while validated persists
// are failing, since the history would fail to persist as well.
func (c *catchupReplayCoordinator) armHistoryBackfill() {
	svc := c.ledgers
	if svc == nil {
		return
	}
	tip := svc.GetValidatedLedger()
	if tip == nil {
		return
	}
	c.pruneHistoryBackfill(tip.Sequence())
	if c.view.Target().seq > svc.GetClosedLedgerIndex() {
		return
	}
	if svc.GetValidatedLedgerIndex() != svc.GetClosedLedgerIndex() {
		return
	}
	if failures, _ := svc.ValidatedPersistFailures(); failures != 0 {
		return
	}
	if c.fillStoredHistory(svc, tip.Sequence()) || !c.historyBackfill.policy.enabled() {
		return
	}
	c.retargetHistoryGap(svc, tip.Sequence())
	cursor := c.historyBackfill.Next()
	if cursor.target.seq == 0 {
		return
	}
	for skipped := 0; ; skipped++ {
		target := cursor.target
		if !c.historySequenceAllowed(target.seq) || target.seq <= cursor.floor || target.hash == ([32]byte{}) {
			c.historyBackfill.Finish(cursor)
			return
		}
		// Do not perform an unbounded history scan on the consensus router.
		if skipped == historySkipBudget {
			return
		}
		// A save can overtake an active walk. Re-resolve the next gap on
		// the next tick unless this ledger is needed as a skip-list anchor.
		if cursor.resume == 0 && svc.HasSavedHistoryOnly(target.seq, target.hash) {
			c.historyBackfill.Finish(cursor)
			return
		}
		var (
			held     *ledger.Ledger
			err      error
			notFound bool
		)
		func() {
			lookupCtx, cancelLookup := context.WithTimeout(c.lifecycleContext(), 100*time.Millisecond)
			defer cancelLookup()
			releaseAdmission, admissionErr := svc.AcquireStateAdmission(lookupCtx)
			if admissionErr != nil {
				err = admissionErr
				return
			}
			defer releaseAdmission()
			held, err = svc.GetLedgerByHashContext(lookupCtx, target.hash)
			if errors.Is(err, svcerr.ErrLedgerNotFound) || (err == nil && held == nil) {
				notFound = true
				return
			}
			if err != nil {
				return
			}
			// Fully acquired ledgers can already be stored by hash without being
			// adopted into canonical history (e.g. a previous startup candidate).
			// Preserve that local promotion path; merely cached headers are not
			// returned by this service lookup. Already-complete history needs no
			// repeated transaction indexing or persistence enqueue.
			if svc.HasCompleteLedgerHash(target.seq, target.hash) {
				return
			}
			// A resident validated ledger whose persist failed only needs it
			// queued again; its tree may not be durable yet.
			if svc.RequeueResidentLedger(target.seq, target.hash) {
				return
			}
			hdr := held.Header()
			stateMap, snapshotErr := held.StateMapSnapshotContext(lookupCtx)
			if snapshotErr != nil {
				err = snapshotErr
				return
			}
			txMap, snapshotErr := held.TxMapSnapshotContext(lookupCtx)
			if snapshotErr != nil {
				err = snapshotErr
				return
			}
			// History is optional background work. Its local verification must
			// honor the same bounded admission as the lookup, rather than park
			// Router.Run behind a foreground state-verification lease.
			if err = svc.IngestHistoricalLedgerWithState(lookupCtx, &hdr, stateMap, txMap); err != nil {
				c.logger.Warn("history backfill: held ledger ingest failed", "error", err, "seq", target.seq)
			}
		}()
		if notFound {
			break
		}
		if err != nil {
			// A transient read failure of known-complete history is not a
			// reason to start another full-state network acquisition.
			return
		}
		if held == nil {
			return
		}
		next := catchupTarget{seq: target.seq - 1, hash: held.ParentHash(), peerID: target.peerID}
		resumeSeq, ok := c.historyBackfill.Advance(cursor, next)
		if !ok {
			return
		}
		if resumeSeq != 0 && resumeSeq < target.seq {
			// The aligned anchor has been held locally. Leave the parent cursor
			// in place so the next maintenance tick can resolve the original gap
			// through the canonical lookup path without walking every parent.
			return
		}
		cursor.target = next
	}
	if !c.historyBackfill.Holds(cursor) {
		return
	}
	target := cursor.target
	// A newer jump can leave an older, still-in-window history walk alive.
	// Prefer the newest missing ledger instead of waiting for that walk.
	for _, candidate := range c.registry.Active() {
		if candidate.Reason() == inbound.ReasonHistory && candidate.Hash() != target.hash {
			c.discardHistoryAcquisition(candidate, "newer_history_target")
		}
	}
	if c.registry.CountReason(inbound.ReasonHistory) >= 1 || c.registry.isAcquiring(target.hash) ||
		c.admission.catchupRetryBlocked(target.hash, time.Now()) {
		return
	}
	peer, ok := c.admission.resolveAcquisitionPeer(target.seq, target.hash, target.peerID)
	if !ok {
		return
	}
	if !c.historyBackfill.Holds(cursor) {
		return
	}
	il := c.prepareHistoryAcquisition(target.seq, target.hash, peer)
	if il == nil {
		return
	}
	c.requestHistoryAcquisition(il, peer)
}

const storedHistoryMaxAge = time.Minute

// fillStoredHistory reports whether a fill from local storage is running.
func (c *catchupReplayCoordinator) fillStoredHistory(svc catchupLedgers, tip uint32) bool {
	missing, ok := svc.NewestMissingLedger(tip)
	if !ok || c.historySequenceAllowed(missing) || tip == c.storedHistoryTip ||
		svc.HasLedgerPublicationGap() || svc.GetValidatedLedgerAge() >= storedHistoryMaxAge {
		return false
	}
	lookupCtx, cancelLookup := context.WithTimeout(c.lifecycleContext(), 100*time.Millisecond)
	defer cancelLookup()
	for ok && !c.historySequenceAllowed(missing) {
		if svc.FillStoredHistory(lookupCtx, missing) {
			return true
		}
		// The network walk never closes this gap, so look below it.
		below, found := svc.CompleteLedgerBelow(missing)
		if !found {
			break
		}
		missing, ok = svc.NewestMissingLedger(below)
	}
	c.storedHistoryTip = tip
	return false
}

// retargetHistoryGap points the walk at the newest ledger missing from the
// completed set when the walk is idle or below it (rippled doAdvance →
// prevMissing). A failed persist opens a hole after the walk has passed, so a
// cursor that only moves backward would never revisit it. The walk stops at
// the newest completed ledger beneath the hole.
func (c *catchupReplayCoordinator) retargetHistoryGap(svc catchupLedgers, tip uint32) {
	missing, ok := svc.NewestMissingLedger(tip)
	if !ok || !c.historySequenceAllowed(missing) {
		return
	}
	gapSeq := missing
	cursor := c.historyBackfill.Next()
	current := cursor.target
	if missing < current.seq && (cursor.resume == 0 || cursor.resume != missing) {
		return
	}
	lookupCtx, cancelLookup := context.WithTimeout(c.lifecycleContext(), 100*time.Millisecond)
	hash, targetSeq, ok, err := svc.CleanerReacquireTarget(lookupCtx, missing)
	cancelLookup()
	if err != nil || !ok || targetSeq < missing || targetSeq >= tip {
		return
	}
	floor, _ := svc.CompleteLedgerBelow(gapSeq)
	retarget := historyCursor{target: catchupTarget{seq: targetSeq, hash: hash, peerID: current.peerID}, floor: floor}
	if targetSeq != gapSeq {
		retarget.resume = gapSeq
	}
	c.historyBackfill.Retarget(current, retarget)
}

func (c *catchupReplayCoordinator) prepareHistoryAcquisition(seq uint32, hash [32]byte, peerID uint64) *inbound.Ledger {
	if c.stoppedForShutdown() {
		return nil
	}
	if !c.historySequenceAllowed(seq) || c.registry.deltas.Has(hash) {
		return nil
	}
	il, created := c.registry.GetOrCreateWithSequence(hash, seq, func() *inbound.Ledger {
		return inbound.NewHistory(hash, seq, peerID, c.logger, c.admission.acquisitionOpts()...)
	})
	if !created {
		return nil
	}
	return il
}

// requestHistoryAcquisition requests a skipped historical ledger (header +
// state) over legacy mtGET_LEDGER. Replay-delta doesn't apply: the walk is
// backward, so the parent is never locally available.
func (c *catchupReplayCoordinator) requestHistoryAcquisition(il *inbound.Ledger, peerID uint64) {
	if c.stoppedForShutdown() {
		return
	}
	hash := il.Hash()
	c.logger.Info("starting history backfill acquisition",
		"seq", il.Seq(),
		"hash", fmt.Sprintf("%x", hash[:8]),
		"peer", peerID,
		"ledger_history", c.historyBackfill.policy.depth,
	)
	c.admission.requestLedgerBase(il, peerID, "failed to request history ledger base from peer")
}
