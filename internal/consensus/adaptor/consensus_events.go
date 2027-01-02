package adaptor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
)

type operatingModeChange struct {
	mode     consensus.OperatingMode
	callback func(consensus.OperatingMode)
}

func (a *Adaptor) GetOperatingMode() consensus.OperatingMode {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.operatingMode
}

func (a *Adaptor) SetOperatingMode(mode consensus.OperatingMode) {
	a.mu.Lock()

	// A blocked node is never more than connected: it cannot safely
	// participate in consensus, so it must not claim to be synced.
	if mode > consensus.OpModeConnected && (a.IsAmendmentBlocked() || a.IsUNLBlocked()) {
		mode = consensus.OpModeConnected
	}
	if mode >= consensus.OpModeTracking && consensus.Mode(a.consensusMode.Load()) == consensus.ModeWrongLedger {
		if a.operatingMode < consensus.OpModeTracking {
			mode = a.operatingMode
		} else {
			mode = consensus.OpModeConnected
		}
	}
	changed := a.setOperatingModeLocked(mode)
	startDraining := changed && a.enqueueOperatingModeChangeLocked(mode)
	a.mu.Unlock()
	if startDraining {
		a.drainOperatingModeChanges()
	}
}

func (a *Adaptor) setOperatingModeLocked(mode consensus.OperatingMode) bool {
	if a.operatingMode == mode {
		return false
	}
	a.operatingMode = mode
	if a.stateAcct != nil {
		// Held under a.mu so the field and the accounting transition share one
		// serialization order; the tracker's own mutex never re-enters a.mu.
		a.stateAcct.transition(mode)
	}
	return true
}

// SetOnOperatingModeChange installs a callback for effective mode changes. A
// setter because the subscriber (the RPC server-status publisher) is built
// from the consensus components.
func (a *Adaptor) SetOnOperatingModeChange(fn func(consensus.OperatingMode)) {
	a.mu.Lock()
	a.onModeChange = fn
	a.mu.Unlock()
}

func (a *Adaptor) enqueueOperatingModeChangeLocked(mode consensus.OperatingMode) bool {
	if a.onModeChange == nil {
		return false
	}
	a.modeChanges = append(a.modeChanges, operatingModeChange{mode: mode, callback: a.onModeChange})
	if a.modeDraining {
		return false
	}
	a.modeDraining = true
	return true
}

func (a *Adaptor) drainOperatingModeChanges() {
	for {
		a.mu.Lock()
		if len(a.modeChanges) == 0 {
			a.modeDraining = false
			a.mu.Unlock()
			return
		}
		change := a.modeChanges[0]
		a.modeChanges[0] = operatingModeChange{}
		a.modeChanges = a.modeChanges[1:]
		a.mu.Unlock()

		change.callback(change.mode)
	}
}

func (a *Adaptor) demoteOperatingModeForWrongLedger() {
	a.mu.Lock()
	changed := false
	if a.operatingMode == consensus.OpModeFull || a.operatingMode == consensus.OpModeTracking {
		changed = a.setOperatingModeLocked(consensus.OpModeConnected)
	}
	startDraining := changed && a.enqueueOperatingModeChangeLocked(consensus.OpModeConnected)
	a.mu.Unlock()
	if startDraining {
		a.drainOperatingModeChanges()
	}
}

// StateAccounting returns the snapshot server_info uses for state_accounting
// and the server_state_duration_us / initial_sync_duration_us fields. Zero
// value when constructed without a tracker. stateAcct is set once in New(), so
// no Adaptor lock is needed (the tracker has its own mutex).
func (a *Adaptor) StateAccounting() StateAccountingSnapshot {
	if a.stateAcct == nil {
		return StateAccountingSnapshot{}
	}
	return a.stateAcct.snapshot()
}

// OnConsensusReached logs the close; the open-ledger view is already advanced
// by AcceptConsensusResult.
//
// Does NOT mark the ledger validated — that only happens at trusted-validation
// quorum (OnLedgerFullyValidated). Local consensus != network agreement.
func (a *Adaptor) OnConsensusReached(ledger consensus.Ledger, validations []*consensus.Validation, roundTime time.Duration) {
	// A peer that has yet to close still reports our parent.
	a.forgetPeerLCL(ledger.ParentID())

	a.logger.Info("Consensus reached",
		"ledger_seq", ledger.Seq(),
		"validations", len(validations),
		"round_time", roundTime,
	)

	a.maybePromoteAfterConsensus(ledger)
	if a.events.ledgerBuilt != nil {
		a.events.ledgerBuilt(ledger.Seq(), [32]byte(ledger.ID()))
	}
}

// maybePromoteAfterConsensus auto-promotes the operating mode after a
// successful consensus close (a completed round is evidence we're aligned):
//
//	CONNECTED | SYNCING  → TRACKING
//	CONNECTED | TRACKING → FULL when the just-closed ledger is recent
//	                       (now < ledger.CloseTime() + 2 * resolution)
//
// Both branches are gated on !networkLedgerDiffers(ledger). Without this a
// fresh genesis bootstrap would deadlock at OpModeConnected (no peer to acquire
// from fires the normal Tracking transitions).
func (a *Adaptor) maybePromoteAfterConsensus(ledger consensus.Ledger) {
	if ledger == nil {
		return
	}
	current := a.GetOperatingMode()
	if current == consensus.OpModeDisconnected || current == consensus.OpModeFull {
		return
	}

	if a.networkLedgerDiffers(ledger, current) {
		a.logger.Info("operating mode promotion deferred — network prefers a different LCL",
			"mode", current.String(),
			"ledger_seq", ledger.Seq(),
		)
		return
	}

	target := current
	if current == consensus.OpModeConnected || current == consensus.OpModeSyncing {
		target = consensus.OpModeTracking
	}
	if target == consensus.OpModeConnected || target == consensus.OpModeTracking {
		resolution := a.CloseTimeResolution()
		networkSeq := a.networkValidatedSeq.Load()
		if a.Now().Before(ledger.CloseTime().Add(2*resolution)) &&
			!aheadByMoreThan(networkSeq, ledger.Seq(), 1) {
			target = consensus.OpModeFull
		} else if aheadByMoreThan(networkSeq, ledger.Seq(), 1) {
			a.logger.Info("operating mode Full promotion deferred — validated network is ahead",
				"ledger_seq", ledger.Seq(),
				"network_validated_seq", networkSeq,
			)
		}
	}
	if target == current {
		return
	}
	a.SetOperatingMode(target)
	a.logger.Info("operating mode auto-promoted after consensus",
		"from", current.String(),
		"to", target.String(),
		"ledger_seq", ledger.Seq(),
	)
}

// networkLedgerDiffers reports whether the network-preferred LCL differs from
// the one we just closed (the promotion gate's signal). False when the
// preferred LCL is our own or its parent, which we never switch back to.
func (a *Adaptor) networkLedgerDiffers(ledger consensus.Ledger, mode consensus.OperatingMode) bool {
	preferred := a.preferredLCL(ledger, mode)
	return preferred != ledger.ID() && preferred != ledger.ParentID()
}

// preferredLCL picks the network-preferred last closed ledger, mirroring
// rippled Validations::getPreferredLCL (Validations.h:935-960): the
// trie-preferred ledger first, the most-supported trusted-validation tip
// when the trie has none, and the dominant peer-reported LCL as the last
// fallback. The only sequence gate is the last fully-validated index —
// never rewinding behind it; a preferred ledger at or below our own seq on
// a different chain is still a switch (Validations.h:892-895).
func (a *Adaptor) preferredLCL(ledger consensus.Ledger, mode consensus.OperatingMode) consensus.LedgerID {
	ourLCL := ledger.ID()
	var minSeq uint32
	if a.ledgerService != nil {
		minSeq = a.ledgerService.GetValidatedLedgerIndex()
	}

	if h := a.validationHistorian; h != nil {
		// Dump the trie's support state to diagnose why a branch was preferred.
		// Debug-gated because building it walks and marshals the whole trie.
		if a.logger.Enabled(context.Background(), slog.LevelDebug) {
			if trie := h.GetJSONTrie(); trie != nil {
				if raw, err := json.Marshal(trie); err == nil {
					a.logger.Debug("ValidationTrie", "trie", string(raw))
				}
			}
		}
		if pref, ok := h.GetPreferred(a.lastIssuedValidationSeq.Load()); ok {
			id, seq := a.resolvePreferredVsCurrent(pref, ledger)
			if seq >= minSeq {
				return id
			}
			return ourLCL
		}
		// No-trie fallback over trusted-validation tips (the acquiring_
		// majority is handled inside GetPreferred); already filtered to
		// seq >= minSeq.
		if id, _, ok := h.PreferredFromValidations(minSeq); ok {
			return id
		}
	}

	// Peer-LCL fallback. Seed our own LCL at zero and increment it when
	// we are already >= TRACKING, then pick the dominant ledger (ties
	// broken by larger ID).
	counts := map[consensus.LedgerID]uint32{ourLCL: 0}
	if mode >= consensus.OpModeTracking {
		counts[ourLCL]++
	}
	for _, p := range a.PeerReportedLedgers() {
		counts[p]++
	}
	best := ourLCL
	for id, c := range counts {
		// Larger count wins; ties break on larger ID.
		if c > counts[best] || (c == counts[best] && bytes.Compare(id[:], best[:]) > 0) {
			best = id
		}
	}
	return best
}

// resolvePreferredVsCurrent applies rippled getPreferred's stay/switch rules
// (Validations.h:881-898) to the trie-preferred tip: our own immediate child
// on our chain is not a switch (we may be about to build it), a tip ahead of
// us always wins, and a tip at or below our seq wins only when our chain's
// ledger at that seq differs (a fork).
func (a *Adaptor) resolvePreferredVsCurrent(pref consensus.PreferredLedger, ledger consensus.Ledger) (consensus.LedgerID, uint32) {
	prefID, prefSeq := pref.ID, pref.Seq
	ourLCL := ledger.ID()
	ourSeq := ledger.Seq()
	if pref.IsChildOf(ledger, a.GetLedger) {
		return ourLCL, ourSeq
	}
	if prefSeq > ourSeq {
		return prefID, prefSeq
	}
	if a.ancestorOf(ledger, prefSeq) != prefID {
		return prefID, prefSeq
	}
	return ourLCL, ourSeq
}

// ancestorOf resolves our chain's ledger ID at targetSeq, starting from
// ledger's own parent link and walking locally-held parents. Returns the
// zero ID when the ancestry is not locally resolvable — treated as a
// different chain, like rippled's out-of-skip-list ID{0}
// (RCLValidations.cpp:78-95).
func (a *Adaptor) ancestorOf(ledger consensus.Ledger, targetSeq uint32) consensus.LedgerID {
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
		l, err := a.GetLedger(cur)
		if err != nil || l == nil {
			return consensus.LedgerID{}
		}
		cur = l.ParentID()
	}
	return cur
}

// OnLedgerFullyValidated fires at trusted-validation quorum. It advances the
// service's validated_ledger only if our stored ledger at that seq has the
// matching hash (fork safety, keyed on the ledger not seq alone), then refreshes
// LoadFeeTrack's remoteFee from the median sfLoadFee across trusted validations.
func (a *Adaptor) OnLedgerFullyValidated(ledgerID consensus.LedgerID, seq uint32) {
	for {
		current := a.networkValidatedSeq.Load()
		if seq <= current || a.networkValidatedSeq.CompareAndSwap(current, seq) {
			break
		}
	}
	if closed := a.ledgerService.GetClosedLedger(); closed != nil && a.GetOperatingMode() == consensus.OpModeFull &&
		aheadByMoreThan(seq, closed.Sequence(), 1) {
		a.SetOperatingMode(consensus.OpModeConnected)
		a.logger.Info("operating mode demoted — validated network is ahead",
			"closed_seq", closed.Sequence(),
			"network_validated_seq", seq,
		)
	}

	var hash [32]byte
	copy(hash[:], ledgerID[:])
	a.ledgerService.AuthenticateReplayFault(seq, hash)
	if validated := a.ledgerService.GetValidatedLedger(); validated != nil {
		tipSeq, tipHash := validated.Sequence(), validated.Hash()
		startupConfirmation := (a.ledgerService.NeedsInitialSync() || a.ledgerService.IsFastLoadProvisional()) &&
			seq == tipSeq && hash == tipHash
		if seq <= tipSeq && (seq < tipSeq || hash == tipHash) && !startupConfirmation {
			return
		}
	}
	if a.events.ledgerFullyValidated != nil {
		a.events.ledgerFullyValidated(seq, hash)
	}
	startupConfirmation := a.ledgerService.NeedsInitialSync() ||
		a.ledgerService.IsFastLoadProvisional()
	a.ledgerService.SetValidatedLedgerAt(seq, hash, a.validatedSignTime(ledgerID, seq))
	if startupConfirmation {
		// This callback runs on validation dispatch. The acquisition callback
		// above owns missing data; confirmation must not wait for a SQL reader.
		held, cached := a.ledgerService.GetCachedLedgerByHash(hash)
		if !cached {
			a.sender.CheckTracking(seq)
		} else if closed := a.ledgerService.GetClosedLedger(); held != nil && closed != nil &&
			held.Sequence() == seq && held.Sequence() == closed.Sequence() &&
			held.Hash() == closed.Hash() {
			if err := a.ledgerService.SwitchToPreferredLedger(held); err != nil {
				a.logger.Warn("failed to confirm current network ledger", "seq", seq, "error", err)
			} else if a.GetOperatingMode() < consensus.OpModeTracking {
				a.SetOperatingMode(consensus.OpModeTracking)
			}
		}
	}
	a.logger.Info("trusted validation quorum observed",
		"seq", seq,
		"hash", fmt.Sprintf("%x", hash[:8]),
	)
}

func (a *Adaptor) validatedSignTime(ledgerID consensus.LedgerID, seq uint32) time.Time {
	a.mu.Lock()
	historian := a.validationHistorian
	a.mu.Unlock()
	if historian == nil {
		return time.Time{}
	}
	read := historian.GetTrustedFullValidations
	if snapshot, ok := historian.(interface {
		ArchivedTrustedFullValidations(consensus.LedgerID, uint32) []*consensus.Validation
	}); ok {
		read = snapshot.ArchivedTrustedFullValidations
	}
	validations := a.filterNegativeUNL(read(ledgerID, seq))
	signTime, count := sampleValidatedSignTime(validations, seq)
	if count == 0 || count < a.GetQuorum() {
		return time.Time{}
	}
	return signTime
}

func sampleValidatedSignTime(validations []*consensus.Validation, seq uint32) (time.Time, int) {
	times := make([]time.Time, 0, len(validations))
	for _, validation := range validations {
		if validation != nil && validation.Full && validation.LedgerSeq == seq && !validation.SignTime.IsZero() {
			times = append(times, time.Unix(validation.SignTime.Unix(), 0).UTC())
		}
	}
	if len(times) == 0 {
		return time.Time{}, 0
	}
	slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
	t0 := times[(len(times)-1)/2]
	t1 := times[len(times)/2]
	return t0.Add(t1.Sub(t0) / 2), len(times)
}

func (a *Adaptor) refreshRemoteFee(seq uint32, ledgerID, parentID consensus.LedgerID) {
	if a.ledgerService == nil {
		return
	}

	a.mu.Lock()
	historian := a.validationHistorian
	a.mu.Unlock()

	a.remoteFeeMu.Lock()
	defer a.remoteFeeMu.Unlock()
	if seq <= a.remoteFeeSeq {
		return
	}
	if historian == nil {
		return
	}
	if live, ok := historian.(interface {
		HasLiveQuorum(consensus.LedgerID, uint32) bool
	}); ok && !live.HasLiveQuorum(ledgerID, seq) {
		return
	}

	base := feetrack.LoadBase
	fees := collectValidationFees(historian, ledgerID, seq, base)
	if seq > 0 {
		fees = append(fees, collectValidationFees(historian, parentID, seq-1, base)...)
	}
	ft := a.ledgerService.FeeTrack()
	if ft == nil {
		return
	}
	fee := base
	if len(fees) > 0 {
		slices.Sort(fees)
		fee = fees[len(fees)/2]
	}
	ft.SetRemoteFee(fee)
	a.remoteFeeSeq = seq
}

func collectValidationFees(
	historian consensus.ValidationHistorian,
	ledgerID consensus.LedgerID,
	seq uint32,
	base uint32,
) []uint32 {
	vals := historian.GetTrustedFullValidations(ledgerID, seq)
	fees := make([]uint32, 0, len(vals))
	for _, v := range vals {
		if v == nil || !v.Full || v.LedgerSeq != seq {
			continue
		}
		fee := v.LoadFee
		if !v.HasLoadFee() {
			fee = base
		}
		fees = append(fees, fee)
	}
	return fees
}

func (a *Adaptor) OnModeChange(oldMode, newMode consensus.Mode) {
	a.consensusMode.Store(int32(newMode))
	if newMode == consensus.ModeWrongLedger {
		a.demoteOperatingModeForWrongLedger()
	}
	a.logger.Info("Consensus mode changed",
		"from", oldMode.String(),
		"to", newMode.String(),
	)

	// The engine pins in wrongLedger without running rounds, so no
	// phase-driven status would go out; tell peers directly that our
	// advertised LCL is stale.
	if newMode == consensus.ModeWrongLedger {
		a.broadcastStatus(message.NodeEventLostSync)
	}
}

// NeedsInitialSync reports whether startup still requires a network ledger.
func (a *Adaptor) NeedsInitialSync() bool {
	return a.ledgerService.NeedsInitialSync()
}

// IsFastLoadProvisional reports whether FastLoad startup still requires trusted
// network confirmation.
func (a *Adaptor) IsFastLoadProvisional() bool {
	return a.ledgerService != nil && a.ledgerService.IsFastLoadProvisional()
}

func (a *Adaptor) OnPhaseChange(oldPhase, newPhase consensus.Phase) {
	a.logger.Debug("Consensus phase changed",
		"from", oldPhase.String(),
		"to", newPhase.String(),
	)

	// Broadcast status change so peers learn our ledger state.
	switch newPhase {
	case consensus.PhaseEstablish:
		a.broadcastStatus(message.NodeEventClosingLedger)
	case consensus.PhaseAccepted:
		a.broadcastStatus(message.NodeEventAcceptedLedger)
	}
}

// OnLedgerSwitched tells peers we abandoned our previous LCL for ledger.
func (a *Adaptor) OnLedgerSwitched(ledger consensus.Ledger) error {
	return a.emitLedgerSwitched(ledger, true)
}

// OnPreferredLedgerSwitched emits the relay and status side effects after a
// prepared preferred-ledger transition has already published its canonical
// frontier. It deliberately does not call SwitchToPreferredLedger again.
func (a *Adaptor) OnPreferredLedgerSwitched(ledger consensus.Ledger) error {
	if err := a.emitLedgerSwitched(ledger, false); err != nil {
		return err
	}
	a.promoteAfterPreferredLedgerSwitch()
	return nil
}

func (a *Adaptor) promoteAfterPreferredLedgerSwitch() {
	switch a.GetOperatingMode() {
	case consensus.OpModeConnected, consensus.OpModeSyncing:
		a.SetOperatingMode(consensus.OpModeTracking)
	}
}

func (a *Adaptor) emitLedgerSwitched(ledger consensus.Ledger, publishCanonical bool) error {
	return a.emitLedgerSwitchedWithHistoryFloor(ledger, publishCanonical, 0, false)
}

func (a *Adaptor) emitLedgerSwitchedWithHistoryFloor(
	ledger consensus.Ledger,
	publishCanonical bool,
	historyFloor uint32,
	historyFloorCaptured bool,
) error {
	if ledger == nil {
		return nil
	}
	switched := false
	if wrapped, ok := ledger.(*LedgerWrapper); ok {
		selected := wrapped.Unwrap()
		if !historyFloorCaptured {
			historyFloor = switchedLedgerHistoryFloor(
				selected,
				a.ledgerService.GetClosedLedger(),
				a.ledgerService.GetValidatedLedger(),
			)
		}
		if publishCanonical {
			if err := a.ledgerService.SwitchToPreferredLedger(selected); err != nil {
				return fmt.Errorf("switch canonical closed ledger at sequence %d: %w", ledger.Seq(), err)
			}
		}
		// LedgerMaster::switchLCL checks acceptance after publication.
		if !a.IsStandalone() {
			a.readCompletedVotes(ledger, a.Now())
		}
		switched = true
	}
	id := ledger.ID()
	parent := ledger.ParentID()
	if switched && a.events.ledgerSwitched != nil {
		a.events.ledgerSwitched(ledger.Seq(), [32]byte(id), [32]byte(parent), historyFloor)
	}
	a.broadcastSwitchedLedger(ledger.Seq(), id[:], parent[:])
	return nil
}

func switchedLedgerHistoryFloor(selected, closed, validated *ledger.Ledger) uint32 {
	if selected == nil || selected.Sequence() == 0 {
		return 0
	}
	if closed != nil {
		if selected.Hash() == closed.Hash() {
			return selected.Sequence() - 1
		}
		if selected.Sequence() > closed.Sequence() &&
			selected.Sequence()-closed.Sequence() == 1 &&
			selected.ParentHash() == closed.Hash() {
			return selected.Sequence() - 1
		}
	}

	var floor uint32
	for _, candidate := range []*ledger.Ledger{validated, closed} {
		if candidate == nil || candidate.Sequence() >= selected.Sequence() || candidate.Sequence() <= floor {
			continue
		}
		hash, ok, err := selected.HashOfSeq(candidate.Sequence())
		if err == nil && ok && hash == candidate.Hash() {
			floor = candidate.Sequence()
		}
	}
	return floor
}

// networkTime is the current time-adjusted clock as ripple-epoch seconds, for
// the TMStatusChange networktime field.
func (a *Adaptor) networkTime() uint64 {
	return uint64(protocol.RippleSeconds(a.Now()))
}

// broadcastSwitchedLedger sends a SWITCHED_LEDGER status change carrying the
// adopted ledger's identity. No status or validated-range fields: receivers
// inherit the prior status, and the jump says nothing about served history.
func (a *Adaptor) broadcastSwitchedLedger(seq uint32, hash, parentHash []byte) {
	sc := &message.StatusChange{
		NewEvent:           message.NodeEventSwitchedLedger,
		LedgerSeq:          seq,
		LedgerHash:         hash,
		LedgerHashPrevious: parentHash,
		NetworkTime:        a.networkTime(),
	}
	if err := a.sender.BroadcastStatusChange(sc); err != nil {
		a.logger.Warn("failed to broadcast status change", "error", err)
	}
}

// broadcastStatus sends a TMStatusChange message to all peers. While the
// engine is building on the wrong LCL the given event is replaced with
// LOST_SYNC, so peers stop counting our advertised ledger. No newstatus is
// set: peers inherit the status they last recorded for us, and the advertised
// [first, last] is the range we durably serve (0/0 when none).
func (a *Adaptor) broadcastStatus(event message.NodeEvent) {
	l := a.ledgerService.GetClosedLedger()
	if l == nil {
		return
	}

	if consensus.Mode(a.consensusMode.Load()) == consensus.ModeWrongLedger {
		event = message.NodeEventLostSync
	}

	hash := l.Hash()
	parentHash := l.ParentHash()

	var firstSeq, lastSeq uint32
	if first, last, ok := a.ledgerService.AdvertisableLedgerRange(); ok {
		firstSeq, lastSeq = first, last
	}

	sc := &message.StatusChange{
		NewEvent:           event,
		LedgerSeq:          l.Sequence(),
		LedgerHash:         hash[:],
		LedgerHashPrevious: parentHash[:],
		NetworkTime:        a.networkTime(),
		FirstSeq:           &firstSeq,
		LastSeq:            &lastSeq,
	}

	if err := a.sender.BroadcastStatusChange(sc); err != nil {
		a.logger.Warn("failed to broadcast status change", "error", err)
	}
}
