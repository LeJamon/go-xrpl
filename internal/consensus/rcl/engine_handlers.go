package rcl

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
)

// OnProposal handles an incoming proposal. originPeer (0 = self) is
// excluded from the RelayProposal gossip forward.
func (e *Engine) OnProposal(proposal *consensus.Proposal, originPeer uint64) error {
	// Rippled 3.5.0 trusts cluster peers to check proposal signatures. A peer can
	// forward another validator's proposal, so we verify the signer's identity here
	// even for cluster traffic. Doing this outside e.mu keeps round driving unblocked.
	if err := e.adaptor.VerifyProposal(proposal); err != nil {
		return fmt.Errorf("%w: %w", consensus.ErrInvalidProposalSignature, err)
	}

	e.mu.Lock()
	e.deferPostUnlock++
	defer e.unlockAndRunPending()
	e.purgePendingTrustLocked()

	// A proposal carrying our own validator identity — a duplicate-key
	// misconfiguration (two nodes sharing our key) or our own proposal routed
	// back to us — must not be absorbed as a foreign position; that double-counts
	// our vote. Checked before the trust gate because we don't list our own key
	// in our trusted set, so an unrecognised self-keyed proposal would otherwise
	// be dropped just below as "untrusted", losing the misconfiguration signal.
	if e.adaptor.IsValidator() {
		if ourKey, err := e.adaptor.GetValidatorKey(); err == nil && proposal.NodeID == ourKey {
			slog.Error("dropping proposal signed with our own validator key",
				"t", "consensus",
				"event", "self-key-proposal",
				"peer", originPeer,
				"node", fmt.Sprintf("%x", proposal.NodeID[:6]))
			return nil
		}
	}

	// Untrusted proposals never enter local consensus state. Operators may
	// still request verified gossip forwarding so peers with a different UNL
	// can admit them. Configured cluster peers may also forward verified
	// untrusted proposals; this does not admit them locally.
	if !e.adaptor.IsTrusted(proposal.NodeID) {
		relay := proposal.OriginCluster
		if policy, ok := e.adaptor.(consensus.ProposalRelayPolicy); ok {
			relay = relay || policy.RelayUntrustedProposals()
		}
		if relay {
			_ = e.adaptor.RelayProposal(proposal, originPeer)
		}
		return nil
	}
	// Trust callbacks do not take e.mu, so one may have queued a purge while
	// the trust gate was being evaluated. Apply it again immediately before
	// admitting this proposal, then re-check trust after the destructive purge.
	e.purgePendingTrustLocked()
	trusted := e.trustedPredicate()
	if !trusted(proposal.NodeID) {
		return nil
	}

	// Buffer for future playback, even between rounds.
	e.proposalTracker.bufferRecent(proposal)

	// Between rounds (accepted phase) only buffer, don't process.
	if e.phase == consensus.PhaseAccepted {
		return nil
	}

	// Reject proposals on a different previous ledger.
	if e.prevLedger != nil && proposal.PreviousLedger != e.prevLedger.ID() {
		return nil
	}

	// Ignore already-dead nodes. Must precede the bow-out arm: otherwise a
	// dead node could re-insert itself by re-sending seqLeave.
	if e.proposalTracker.isDead(proposal.NodeID) {
		return nil
	}

	// Bow-out: a validator's final position sets ProposeSeq to seqLeave.
	// Erase its position, mark it dead, and un-vote it from every dispute —
	// otherwise the seqLeave position keeps voting forever.
	const seqLeave = uint32(0xFFFFFFFF)
	if proposal.Position == seqLeave {
		e.proposalTracker.markDead(proposal.NodeID)
		// Drop its dispute votes so they stop counting toward convergence.
		if e.disputeTracker != nil {
			e.disputeTracker.unVote(proposal.NodeID)
		}
		e.adaptor.RelayProposal(proposal, originPeer)
		return nil
	}

	// Drop non-increasing positions before counting close-time votes,
	// relaying, or updating disputes — otherwise a re-sent or equivocating
	// proposal at an already-seen ProposeSeq votes again.
	if !e.proposalTracker.store(proposal) {
		return nil
	}

	// Record close time only from initial (Position == 0) proposals.
	if proposal.Position == 0 {
		e.state.CloseTimes.Peers[proposal.CloseTime]++
	}

	e.eventBus.Publish(&consensus.ProposalReceivedEvent{
		Proposal:  proposal,
		Trusted:   true,
		Timestamp: e.adaptor.Now(),
	})

	peerSet, peerCacheHit := e.acquiredTxSets[proposal.TxSet]
	if peerCacheHit {
		if e.ourTxSet != nil {
			e.updatePeerDisputes(proposal.NodeID, peerSet, trusted)
		}
	} else if cached, err := e.adaptor.GetTxSet(proposal.TxSet); err == nil && cached != nil {
		peerCacheHit = true
		e.acceptPeerSetLocked(proposal.TxSet, cached, trusted)
	} else {
		e.adaptor.RequestTxSet(proposal.TxSet)
	}
	{
		var ourTxSet consensus.TxSetID
		ourTxLen := -1
		if e.ourTxSet != nil {
			ourTxSet = e.ourTxSet.ID()
			ourTxLen = e.ourTxSet.Size()
		}
		slog.Info("proposal received",
			"t", "consensus",
			"event", "propose-recv",
			"seq", proposal.Round.Seq,
			"peer", originPeer,
			"node", fmt.Sprintf("%x", proposal.NodeID[:6]),
			"pos_seq", proposal.Position,
			"peer_txset", fmt.Sprintf("%x", proposal.TxSet[:8]),
			"our_txset", fmt.Sprintf("%x", ourTxSet[:8]),
			"our_tx_count", ourTxLen,
			"peer_txset_cache_hit", peerCacheHit,
			"diff", proposal.TxSet != ourTxSet,
		)
	}

	e.pendingPostUnlock = append(e.pendingPostUnlock, func() {
		_ = e.adaptor.RelayProposal(proposal, originPeer)
	})

	return nil
}

// OnValidation is the synchronous compatibility path used by direct engine
// callers. The network router verifies validations on its worker queues and
// calls ProcessVerifiedValidation instead.
func (e *Engine) OnValidation(validation *consensus.Validation, originPeer uint64) error {
	if err := e.adaptor.VerifyValidation(validation); err != nil {
		return fmt.Errorf("invalid validation signature: %w", err)
	}

	disposition, err := e.ProcessVerifiedValidation(validation, consensus.ValidationOrigin{PeerID: originPeer})
	if err != nil {
		return err
	}
	if disposition.Relay {
		_ = e.adaptor.RelayValidation(validation, originPeer)
	}
	if disposition.Status == consensus.ValidationMultiple ||
		disposition.Status == consensus.ValidationConflicting {
		return &consensus.ByzantineValidationError{
			NodeID:  validation.NodeID,
			Reason:  disposition.Status.String(),
			Trusted: disposition.Trusted,
		}
	}
	return nil
}

// ProcessVerifiedValidation applies a signature-verified validation to local
// consensus state. It deliberately performs no network I/O; the router acts on
// the returned disposition after this method releases the engine lock.
func (e *Engine) ProcessVerifiedValidation(
	validation *consensus.Validation,
	origin consensus.ValidationOrigin,
) (consensus.ValidationDisposition, error) {
	e.mu.Lock()

	trusted := e.adaptor.IsTrusted(validation.NodeID)

	// Track listed-but-untrusted signers too: a validator published by a
	// configured list publisher but below the trust threshold gets its
	// validations stored (untrusted — quorum and trie filter on the trusted
	// set at read time), so a later trust change promotes what was already
	// seen instead of waiting one validation interval for a fresh one.
	// Publisher lists bound the key space, so this can't grow unboundedly.
	tracked := trusted
	if !tracked && e.listedOracle != nil {
		tracked = e.listedOracle.IsListed(validation.NodeID)
	}

	disposition := consensus.ValidationDisposition{
		Status:  consensus.ValidationUntracked,
		Tracked: tracked,
		Trusted: trusted,
		Relay:   trusted || origin.Cluster,
	}

	tracker := e.validationTracker
	deferFinality := tracked && tracker != nil
	if deferFinality {
		tracker.beginFinalityDeferral()
		disposition.Status = validationDispositionStatus(e.trackValidationLocked(validation, trusted))
	}
	if !disposition.Relay && e.relayPolicy != nil && e.relayPolicy.RelayUntrustedValidations() {
		switch disposition.Status {
		case consensus.ValidationUntracked, consensus.ValidationCurrent, consensus.ValidationConflicting, consensus.ValidationMultiple:
			disposition.Relay = true
		}
	}

	if disposition.AcquireEligible() {
		e.proposalTracker.setValidation(validation)
	}

	event := &consensus.ValidationReceivedEvent{
		Validation: validation,
		Trusted:    trusted,
		Timestamp:  e.adaptor.Now(),
	}

	e.mu.Unlock()
	if deferFinality {
		tracker.endFinalityDeferral()
	}
	e.eventBus.Publish(event)
	return disposition, nil
}

func (e *Engine) trackValidationLocked(v *consensus.Validation, trusted bool) valStatus {
	tracker := e.validationTracker
	status := tracker.addStatusWithFinality(v, false)
	if status == valStatusCurrent && trusted {
		e.readValidationVotesLocked(v.LedgerID, v.LedgerSeq)
	}
	return status
}

func (e *Engine) readValidationVotesLocked(id consensus.LedgerID, seq uint32) {
	if seq == 0 {
		return
	}
	tracker := e.validationTracker
	if !tracker.readHashVotes(id, seq) || seq == e.voteBuildingSeq {
		return
	}
	var held consensus.Ledger
	if source, ok := e.adaptor.(interface {
		GetLedgerForAcceptance(consensus.LedgerID) consensus.Ledger
	}); ok {
		held = source.GetLedgerForAcceptance(id)
	} else if l, err := e.adaptor.GetLedger(id); err == nil {
		held = l
	}
	if held != nil && held.ID() == id {
		tracker.ReadLedgerVotes(held, e.adaptor.Now())
	}
}

func validationDispositionStatus(status valStatus) consensus.ValidationStatus {
	switch status {
	case valStatusCurrent:
		return consensus.ValidationCurrent
	case valStatusStale:
		return consensus.ValidationStale
	case valStatusBadSeq:
		return consensus.ValidationBadSeq
	case valStatusMultiple:
		return consensus.ValidationMultiple
	case valStatusConflicting:
		return consensus.ValidationConflicting
	default:
		return consensus.ValidationUntracked
	}
}

// OnTxSet handles receiving a transaction set we requested.
func (e *Engine) OnTxSet(id consensus.TxSetID, txs [][]byte) error {
	e.mu.Lock()
	e.deferPostUnlock++
	defer e.unlockAndRunPending()

	txSet, err := e.adaptor.BuildTxSet(txs)
	if err != nil {
		return fmt.Errorf("failed to build tx set: %w", err)
	}

	if txSet.ID() != id {
		return fmt.Errorf("tx set ID mismatch: expected %x, got %x", id, txSet.ID())
	}
	if e.phase == consensus.PhaseAccepted {
		return nil
	}
	e.acceptPeerSetLocked(id, txSet, e.trustedPredicate())
	return nil
}

func (e *Engine) acceptPeerSetLocked(id consensus.TxSetID, txSet consensus.TxSet, trusted func(consensus.NodeID) bool) {
	// Building or retrieving a set can overlap a trust callback.
	e.purgePendingTrustLocked()
	if _, already := e.acquiredTxSets[id]; already {
		return
	}
	e.acquiredTxSets[id] = txSet
	if e.ourTxSet == nil || id == e.ourTxSet.ID() {
		return
	}

	// A peer may have changed its position while the set was in flight.
	for nodeID, p := range e.proposalTracker.all() {
		if p.TxSet != id || !trusted(nodeID) {
			continue
		}
		e.updatePeerDisputes(nodeID, txSet, trusted)
	}
}

func (e *Engine) updatePeerDisputes(nodeID consensus.NodeID, txSet consensus.TxSet, trusted func(consensus.NodeID) bool) {
	e.createDisputesAgainst(txSet, trusted)
	if e.disputeTracker.updateDisputes(nodeID, txSet) {
		e.peerUnchangedCounter = 0
	}
}

type txSetComparer interface {
	VisitDifferences(consensus.TxSet, func(consensus.TxID, []byte, bool)) error
}

// Caller holds e.mu and uses the same trust snapshot for the whole comparison.
func (e *Engine) createDisputesAgainst(peerTxSet consensus.TxSet, trusted func(consensus.NodeID) bool) {
	if e.ourTxSet == nil || peerTxSet == nil {
		return
	}
	id := peerTxSet.ID()
	if _, seen := e.comparesTxSets[id]; seen {
		return
	}
	if id == e.ourTxSet.ID() {
		e.comparesTxSets[id] = struct{}{}
		return
	}
	add := func(txID consensus.TxID, blob []byte, ours bool) {
		if e.disputeTracker.has(txID) {
			return
		}
		dispute := e.disputeTracker.createDispute(txID, blob, ours)
		e.seedDisputeVotes(txID, trusted)
		e.enqueueDisputedTransactionShareLocked(dispute)
	}
	if tree, ok := e.ourTxSet.(txSetComparer); ok {
		if err := tree.VisitDifferences(peerTxSet, add); err != nil {
			slog.Error("failed to compare transaction sets", "error", err)
			return
		}
	} else {
		// The simulator uses flat transaction sets.
		visitExclusive := func(set, other consensus.TxSet, ours bool) {
			blobs := set.Txs()
			for i, txID := range set.TxIDs() {
				if other.Contains(txID) {
					continue
				}
				var blob []byte
				if i < len(blobs) {
					blob = blobs[i]
				}
				add(txID, blob, ours)
			}
		}
		visitExclusive(e.ourTxSet, peerTxSet, true)
		visitExclusive(peerTxSet, e.ourTxSet, false)
	}
	e.comparesTxSets[id] = struct{}{}
}

type disputedTransactionSharer interface {
	ShareDisputedTransaction(hash [32]byte, blob []byte)
}

func (e *Engine) enqueueDisputedTransactionShareLocked(dispute *consensus.DisputedTx) {
	sharer, ok := e.adaptor.(disputedTransactionSharer)
	if !ok || len(dispute.Tx) == 0 {
		return
	}
	// createDispute owns an immutable copy of the transaction.
	hash, blob := dispute.TxID, dispute.Tx
	e.pendingPostUnlock = append(e.pendingPostUnlock, func() {
		sharer.ShareDisputedTransaction(hash, blob)
	})
}

// seedDisputeVotes records each known peer's vote on a new dispute from
// its acquired tx set. Caller must hold e.mu.
func (e *Engine) seedDisputeVotes(txID consensus.TxID, trusted func(consensus.NodeID) bool) {
	for nodeID, p := range e.proposalTracker.all() {
		if !trusted(nodeID) {
			continue
		}
		peerSet, ok := e.acquiredTxSets[p.TxSet]
		if !ok {
			continue
		}
		if e.disputeTracker.setVote(txID, nodeID, peerSet.Contains(txID)) {
			e.peerUnchangedCounter = 0
		}
	}
}

// TrySwitchToLedger evaluates a locally-held ledger selected by consensus
// recovery, validation, or the current network view. Production adaptors may
// return Busy after admitting detached preferred-ledger preparation; adoption
// is reported only by the subsequent engine state transition.
func (e *Engine) TrySwitchToLedger(id consensus.LedgerID) (consensus.LedgerSwitchResult, error) {
	e.mu.Lock()
	e.deferPostUnlock++
	defer e.unlockAndRunPending()

	exactRecoveryTarget := e.mode == consensus.ModeWrongLedger && id == e.wrongLedgerID
	networkPreferred := e.prevLedger != nil && e.getNetworkLedger() == id

	l, err := e.adaptor.GetLedger(id)
	if err != nil {
		return consensus.LedgerSwitchIrrelevant, err
	}
	if l == nil {
		return consensus.LedgerSwitchIrrelevant, nil
	}
	validatedCandidate := e.adaptor.GetValidatedLedgerHash() == id ||
		e.isQuorumValidatedCandidateLocked(l)
	if !exactRecoveryTarget && !validatedCandidate && !networkPreferred {
		return consensus.LedgerSwitchIrrelevant, nil
	}
	if e.buildInProgress {
		return consensus.LedgerSwitchBusy, nil
	}
	if e.deferAcquiredChildLocked(l) {
		if e.lastDeferredRecovery != id {
			e.lastDeferredRecovery = id
			slog.Info("Deferring acquired ledger handoff for active consensus round",
				"t", "consensus", "seq", l.Seq(), "phase", e.phase.String(),
				"round_age", e.now().Sub(e.roundStartTime),
				"grace", e.recoveryHandoffGraceLocked())
		}
		return consensus.LedgerSwitchBusy, nil
	}
	if e.mode != consensus.ModeWrongLedger && e.prevLedger != nil && e.prevLedger.ID() == l.ID() {
		return consensus.LedgerSwitchAccepted, nil
	}
	if !e.canSwitchToLedgerLocked(l) {
		return consensus.LedgerSwitchRejected, nil
	}
	if e.preparePreferredSwitchLocked(id, l, false) {
		return consensus.LedgerSwitchBusy, nil
	}
	if !e.switchToLedgerLocked(id, l) {
		return consensus.LedgerSwitchRejected, nil
	}
	return consensus.LedgerSwitchAccepted, nil
}

func (e *Engine) CanAcceptLedger(id consensus.LedgerID) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	l, err := e.adaptor.GetLedger(id)
	if err != nil || l == nil {
		return false, err
	}
	// Promotion must use the same policy as the later switch: advancing the
	// validated service frontier first can invalidate the round we are giving
	// time to finish. The router retains the verified candidate for retry.
	return !e.deferAcquiredChildLocked(l) && e.canBeCurrentLocked(l), nil
}

// isQuorumValidatedCandidateLocked rechecks the live trusted-validation set
// without advancing the adaptor's accepted validated tip. The selected ledger
// still passes canSwitchToLedgerLocked before it can become current.
func (e *Engine) isQuorumValidatedCandidateLocked(l consensus.Ledger) bool {
	if l == nil || e.validationTracker == nil || e.adaptor.IsQuorumUnavailable() {
		return false
	}
	_, _, accepted := e.validationTracker.RecheckFullyValidated(l.ID(), l.Seq())
	return accepted
}

func (e *Engine) switchToLedgerLocked(id consensus.LedgerID, l consensus.Ledger) bool {
	if !e.canSwitchToLedgerLocked(l) {
		if e.lastRefusedSwitch != id {
			e.lastRefusedSwitch = id
			validatedID := e.adaptor.GetValidatedLedgerHash()
			slog.Info("Refusing acquired recovery ledger",
				"t", "consensus",
				"event", "switch-refused",
				"seq", l.Seq(),
				"hash", fmt.Sprintf("%x", id[:8]),
				"validated_hash", fmt.Sprintf("%x", validatedID[:8]),
				"close_time", l.CloseTime(),
			)
		}
		return false
	}
	return e.switchToLedgerStateLocked(id, l, e.adaptor.Now())
}

// The caller has already checked the target's eligibility under e.mu.
func (e *Engine) switchToLedgerStateLocked(id consensus.LedgerID, l consensus.Ledger, networkNow time.Time) bool {
	return e.switchToLedgerStateLockedWithNotification(id, l, false, nil, networkNow)
}

// switchToLedgerStatePreparedLocked applies a prepared preferred-ledger
// transition. Its switched-ledger notification is staged until the service
// publication fence and e.mu have both been released.
func (e *Engine) switchToLedgerStatePreparedLocked(
	id consensus.LedgerID,
	l consensus.Ledger,
	preparation consensus.PreferredLedgerPreparation,
) {
	// Once TryPublish succeeds, this path has no fallible callback or service
	// operation left. The shared helper retains a bool for the synchronous
	// compatibility path, but a prepared publication cannot be rolled back.
	_ = e.switchToLedgerStateLockedWithNotification(id, l, true, preparation, e.adaptor.Now())
}

func (e *Engine) switchToLedgerStateLockedWithNotification(
	id consensus.LedgerID,
	l consensus.Ledger,
	prepared bool,
	preparation consensus.PreferredLedgerPreparation,
	networkNow time.Time,
) bool {
	// A validated-ledger completion can race with the normal consensus commit:
	// by the time the router hands the locally-held ledger back to us, it may
	// already be our current LCL. Treat that handoff as successfully satisfied.
	// Restarting it as a recovery round would unnecessarily enter
	// switchedLedger and turn the next validation into a partial validation.
	// Keep the WrongLedger case active: even an equal hash must restart that
	// pinned recovery state so consensus can leave WrongLedger safely.
	if e.mode != consensus.ModeWrongLedger && e.prevLedger != nil && e.prevLedger.ID() == l.ID() {
		return true
	}

	lID := l.ID()
	slog.Info("Switching to network ledger",
		"t", "consensus", "event", "switch-lcl", "seq", l.Seq(), "hash", fmt.Sprintf("%x", lID[:8]))
	previousLedger := e.prevLedger
	previousWrongLedgerID := e.wrongLedgerID
	e.prevLedger = l
	nextRound := consensus.RoundID{Seq: l.Seq() + 1, ParentHash: l.ID()}
	proposing := e.adaptor.IsValidator() &&
		e.adaptor.GetOperatingMode() == consensus.OpModeFull
	err := e.startRoundLockedWithPreferredNotification(nextRound, proposing, true, prepared, preparation, networkNow)
	if err != nil {
		e.prevLedger = previousLedger
		e.wrongLedgerID = previousWrongLedgerID
		slog.Error("Failed to switch to acquired ledger",
			"seq", l.Seq(),
			"hash", fmt.Sprintf("%x", lID[:8]),
			"err", err,
		)
		return false
	}
	e.wrongLedgerID = consensus.LedgerID{}
	if e.state != nil {
		e.state.HaveCorrectLCL = true
	}
	return true
}

// parentValidations returns the trusted full validations recorded for the
// exact parent hash/sequence, fed to GenerateFlagLedgerPseudoTxs for
// fee/amendment vote tallying. Nil when the tracker isn't wired.
func (e *Engine) parentValidations(id consensus.LedgerID, seq uint32) []*consensus.Validation {
	if e.validationTracker == nil {
		return nil
	}
	return e.validationTracker.GetTrustedFullValidations(id, seq)
}
