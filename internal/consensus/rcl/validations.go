package rcl

import (
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrie"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
)

// safeTrieCall runs fn under a deferred recover so a ledgertrie
// invariant panic (LedgerTrie.h:553-style XRPL_ASSERT or our equivalent
// at trie.go:143/173/306) does not fail-stop the consensus goroutine.
// rippled responds to these with a process abort; in Go we'd rather
// log + continue and let the caller replace the derived state from tracked
// validations. Returns true if the call panicked. Caller must already hold
// the lock that protects the trie state.
func safeTrieCall(fn string, op func()) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			slog.Error("ledgertrie panic recovered",
				"t", "consensus",
				"event", "trie-panic",
				"fn", fn,
				"err", r,
			)
		}
	}()
	op()
	return false
}

// valStatus classifies the outcome of addStatus, mirroring rippled's
// ValStatus (Validations.h:169-180).
type valStatus int

const (
	// valStatusCurrent — added; counts toward quorum and steers the trie.
	valStatusCurrent valStatus = iota
	// valStatusStale — outside the freshness window, below the sequence
	// floor, or superseded by the node's tracked tip.
	valStatusStale
	// valStatusBadSeq — violates the increasing-seq requirement without
	// double-sign evidence.
	valStatusBadSeq
	// valStatusMultiple — same seq and ledger signed with different
	// cookies (likely two servers sharing a validator key).
	valStatusMultiple
	// valStatusConflicting — same seq signed for different ledgers, or
	// re-signed with a different sign time.
	valStatusConflicting
)

func (s valStatus) String() string {
	switch s {
	case valStatusCurrent:
		return "current"
	case valStatusStale:
		return "stale"
	case valStatusBadSeq:
		return "badSeq"
	case valStatusMultiple:
		return "multiple"
	case valStatusConflicting:
		return "conflicting"
	default:
		return "unknown"
	}
}

// seqEnforcer tracks the largest validation seq a node issued within the
// validationSetExpires window; the floor resets after that long idle. A
// validation must exceed the floor to be considered monotonic.
type seqEnforcer struct {
	seq  uint32
	when time.Time
}

// advance reports whether seq exceeds the non-expired floor, bumping the
// floor when it does.
func (s *seqEnforcer) advance(now time.Time, seq uint32) bool {
	if now.Sub(s.when) > validationSetExpires {
		s.seq = 0
	}
	if seq <= s.seq {
		return false
	}
	s.seq = seq
	s.when = now
	return true
}

// seqValidations is one bySequence bucket: the validation each node
// signed at a given seq, plus the last-access time driving expiry.
type seqValidations struct {
	touched time.Time
	byNode  map[consensus.NodeID]*consensus.Validation
}

// ledgerValidations is one per-ledger validation set plus the
// access-age bookkeeping ExpireOld needs. lastAccess holds unix-nanos
// of the set's creation or last read touch — writes into an existing
// set do not refresh it, matching rippled's aged byLedger_ container,
// which stamps on insert and touches on read only. Stored atomically
// so query paths holding only vt.mu.RLock can refresh it. Aging
// deliberately follows the tracker clock (adaptor.Now in production)
// rather than rippled's monotonic steady_clock: touch and the
// ExpireOld cutoff share that clock — consistent with the engine's
// other validationSetExpires windows — so a close-offset adjustment
// shifts retention by at most the adjustment.
type ledgerValidations struct {
	vals       map[consensus.NodeID]*consensus.Validation
	lastAccess atomic.Int64
}

type voteSet struct {
	first   consensus.NodeID
	touched time.Time
	byNode  map[consensus.NodeID]*consensus.Validation
}

type finalityKey struct {
	ledgerID  consensus.LedgerID
	ledgerSeq uint32
}

type finalityNotification struct {
	ledgerID   consensus.LedgerID
	ledgerSeq  uint32
	generation uint64
}

// retainedQuorumProof is the highest sequence at which the tracker observed
// a full, trusted, non-negative-UNL quorum while the live safety gate was
// open. The proof is deliberately a single monotonic entry: once a sequence
// is recorded, a different ledger at that sequence cannot replace it, and a
// lower sequence cannot move the floor backwards.
type retainedQuorumProof struct {
	ledgerID  consensus.LedgerID
	ledgerSeq uint32
	valid     bool
}

func (lv *ledgerValidations) touch(now time.Time) {
	lv.lastAccess.Store(now.UnixNano())
}

// ValidationTracker tracks validations and determines ledger finality.
type ValidationTracker struct {
	mu sync.RWMutex
	// publicationQuorumMu fences validation admission and quorum configuration
	// while the service publishes a consensus-built frontier, preventing the
	// exact-sequence snapshot from changing before the frontier mutation.
	publicationQuorumMu sync.RWMutex

	// now returns the clock used for freshness checks in isCurrent.
	// Defaults to time.Now; the engine rewires it to adaptor.Now so
	// freshness comparisons honor the network-adjusted close offset —
	// mirrors rippled's app_.timeKeeper().closeTime() call in
	// Validations.h. Using wall time.Now against a validator's own
	// freshly-signed SignTime (which uses adaptor.Now) would reject
	// the self-add by exactly the accumulated offset.
	now func() time.Time

	// validations maps ledger ID to validations for that ledger
	validations map[consensus.LedgerID]*ledgerValidations

	// Votes share immutable validation records with the retained history.
	// Their lifetime follows the steady clock, independent of the archive floor.
	votes           map[consensus.LedgerID]*voteSet
	steadyNow       func() time.Time
	nextVoteRefresh time.Time

	// A generic download can satisfy quorum before its local handoff.
	// Keep its timing for subsequent checks without pinning the ledger.
	acceptedVoteTip ledgerTiming
	onFeeSample     func(uint32, []uint32)

	// byNode maps node ID to their latest validation
	byNode map[consensus.NodeID]*consensus.Validation

	// bySequence tracks, per ledger seq, the validation each node signed
	// at that seq — the evidence the Byzantine cross-check runs against
	// when a node submits a non-monotonic seq, so equivocation is caught
	// even at seqs the node has already superseded. Buckets age out after
	// validationSetExpires without access (flushStale sweep).
	bySequence map[uint32]*seqValidations

	// seqEnforcers holds the per-remote-node monotonic-seq floor with
	// idle reset. Distinct from the engine's local enforcer, which gates
	// what WE sign; these gate what each remote node may submit.
	seqEnforcers map[consensus.NodeID]*seqEnforcer

	// trusted is the set of trusted validators
	trusted map[consensus.NodeID]bool

	// negUNL is the set of validators disabled via the negative-UNL
	// mechanism. They are excluded from full-validation quorum counts but
	// still steer preferred-ledger selection through the trie.
	negUNL map[consensus.NodeID]bool

	// quorum is the number of validations needed for finality
	quorum int

	// quorumUnavailable is a live safety gate. It closes the brief window
	// between a publisher-status change and installation of the corresponding
	// trusted/quorum snapshot.
	quorumUnavailable func() bool

	// retainedQuorum is the last authenticated quorum proof observed while
	// quorumUnavailable was open. It survives trust/gate changes, validation
	// expiry, and flush, matching rippled's lastValidLedger_ safety floor. Guarded by
	// publicationQuorumMu followed by mu on mutation and by mu on reads made
	// under a publication snapshot.
	retainedQuorum retainedQuorumProof

	// fired records ledgers we've already reported as fully validated,
	// so the callback fires exactly once per ledger even if more
	// validations keep arriving after the threshold is crossed.
	fired map[finalityKey]struct{}

	// pendingFinality is the small, deduplicated queue of notifications that
	// have crossed quorum but have not yet entered their callback. The queue is
	// drained outside mu; pendingGeneration lets a cancelled/re-queued key's
	// old queue node be discarded without racing the drainer.
	pendingFinality     []finalityNotification
	pendingGeneration   map[finalityKey]uint64
	finalityGeneration  uint64
	dispatchingFinality bool
	finalityDeferrals   int

	// minSeq is the sequence floor for accepting new validations.
	// Validations with LedgerSeq < minSeq are rejected in Add(). The
	// gate prevents a flood of far-stale validations from a broken peer
	// from inflating memory or tripping old-ledger quorum firings.
	// Caller (the engine) advances minSeq as ledgers accept.
	minSeq uint32

	// The next Negative UNL vote needs [keepLow, keepHigh).
	keepLow  uint32
	keepHigh uint32

	// callbacks
	onFullyValidated func(ledgerID consensus.LedgerID, ledgerSeq uint32)

	// onStale is fired once per validation dropped by ExpireOld, after
	// the tracker's internal maps have been mutated but before returning
	// to the caller. Invoked outside vt.mu so callbacks (e.g. the archive
	// writer's channel send) may do I/O without risking lock-order
	// inversion. Nil means "no archive wired."
	onStale func(*consensus.Validation)

	// ancestry resolves LedgerID → ancestry for the trie. nil disables
	// the trie; the tracker then falls back to flat hash-count support.
	ancestry LedgerAncestryProvider

	// trie tracks the last acquired tips for branch selection, including
	// negative-UNL validators. Quorum counts use the current trusted set.
	trie *ledgertrie.Trie

	// trieTips records each validator's current trie tip so a newer
	// validation can remove the old before inserting the new.
	trieTips map[consensus.NodeID]ledgertrie.Ledger

	// acquiring parks trusted validations whose ledger isn't locally
	// resolvable yet, keyed by (seq, id) → waiting validators — rippled's
	// acquiring_ map. Entries drain via checkAcquired once the
	// ledger is acquired, and expire with the validations that reference
	// them (supersede, ExpireOld, flushStale, trust rotation). nil when
	// the trie is disabled.
	acquiring map[acquiringKey]map[consensus.NodeID]struct{}
}

// NewValidationTracker creates a new validation tracker.
// The tracker's freshness clock defaults to time.Now; wire it to
// adaptor.Now via SetNow before use so isCurrent honors the network
// close-time offset.
func NewValidationTracker(quorum int) *ValidationTracker {
	return &ValidationTracker{
		now:               time.Now,
		steadyNow:         time.Now,
		votes:             make(map[consensus.LedgerID]*voteSet),
		validations:       make(map[consensus.LedgerID]*ledgerValidations),
		byNode:            make(map[consensus.NodeID]*consensus.Validation),
		bySequence:        make(map[uint32]*seqValidations),
		seqEnforcers:      make(map[consensus.NodeID]*seqEnforcer),
		trusted:           make(map[consensus.NodeID]bool),
		negUNL:            make(map[consensus.NodeID]bool),
		quorum:            quorum,
		fired:             make(map[finalityKey]struct{}),
		pendingGeneration: make(map[finalityKey]uint64),
	}
}

func cloneValidation(validation *consensus.Validation) *consensus.Validation {
	if validation == nil {
		return nil
	}
	clone := *validation
	clone.Signature = append([]byte(nil), validation.Signature...)
	clone.Amendments = append([][32]byte(nil), validation.Amendments...)
	clone.SigningData = append([]byte(nil), validation.SigningData...)
	clone.Raw = append([]byte(nil), validation.Raw...)
	return &clone
}

// SetNow replaces the clock used by isCurrent for freshness checks.
// Production use: wire to adaptor.Now so the freshness window honors
// the network-adjusted close offset (matches rippled's
// app_.timeKeeper().closeTime() usage in Validations.h). Tests pass
// fixed-time functions to get deterministic accept/reject behavior.
// Passing nil resets to time.Now.
func (vt *ValidationTracker) SetNow(fn func() time.Time) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	if fn == nil {
		vt.now = time.Now
		return
	}
	vt.now = fn
}

// SetTrustedAndQuorum updates the trusted set and its quorum atomically.
func (vt *ValidationTracker) SetTrustedAndQuorum(nodes []consensus.NodeID, quorum int) {
	vt.publicationQuorumMu.RLock()
	vt.mu.Lock()
	vt.setTrustedLocked(nodes)
	vt.quorum = quorum
	vt.recheckFinalityLocked()
	vt.mu.Unlock()
	vt.publicationQuorumMu.RUnlock()
	vt.drainFinality()
	vt.checkAcquired()
}

func (vt *ValidationTracker) updateTrustedQuorumAndNegativeUNL(
	nodes []consensus.NodeID,
	quorum int,
	negativeUNL []consensus.NodeID,
) {
	vt.publicationQuorumMu.RLock()
	vt.mu.Lock()
	vt.setTrustedLocked(nodes)
	vt.quorum = quorum
	vt.setNegativeUNLLocked(negativeUNL)
	vt.recheckFinalityLocked()
	vt.mu.Unlock()
	vt.publicationQuorumMu.RUnlock()
}

func (vt *ValidationTracker) setTrustedLocked(nodes []consensus.NodeID) {
	previous := vt.trusted
	vt.trusted = make(map[consensus.NodeID]bool, len(nodes))
	for _, node := range nodes {
		vt.trusted[node] = true
	}
	vt.trustChangedLocked(previous)
}

// setQuorumUnavailableFunc installs the live finality safety gate.
func (vt *ValidationTracker) setQuorumUnavailableFunc(fn func() bool) {
	vt.publicationQuorumMu.Lock()
	vt.mu.Lock()
	vt.quorumUnavailable = fn
	vt.recheckFinalityLocked()
	vt.mu.Unlock()
	vt.publicationQuorumMu.Unlock()
	vt.drainFinality()
}

// recheckFinality reevaluates stored validation buckets against the current
// quorum, trust, negative-UNL, and live-unavailable state. Callers that own a
// dynamic quorum-unavailable source should invoke this after that source
// transitions open so evidence collected while the gate was closed can be
// promoted without waiting for another validation message.
func (vt *ValidationTracker) recheckFinality() {
	vt.publicationQuorumMu.RLock()
	vt.mu.Lock()
	vt.recheckFinalityLocked()
	vt.mu.Unlock()
	vt.publicationQuorumMu.RUnlock()
	vt.drainFinality()
}

// SetSeqToKeep protects [low, high) on future sweeps. A range with high <= low
// clears the pin. Moving the range cannot restore votes that already expired.
func (vt *ValidationTracker) SetSeqToKeep(low, high uint32) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	if high <= low {
		vt.keepLow, vt.keepHigh = 0, 0
		return
	}
	vt.keepLow, vt.keepHigh = low, high
}

func (vt *ValidationTracker) setNegativeUNLLocked(nodes []consensus.NodeID) {
	vt.negUNL = make(map[consensus.NodeID]bool, len(nodes))
	for _, n := range nodes {
		vt.negUNL[n] = true
	}
}

// setMinSeq advances the sequence floor below which incoming
// validations are rejected. Called by the engine after a ledger is
// accepted to discard far-stale validations without holding them in
// memory. Passing a value <= current minSeq is a no-op.
func (vt *ValidationTracker) setMinSeq(seq uint32) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	if seq > vt.minSeq {
		vt.minSeq = seq
	}
}

// SetFullyValidatedCallback sets the callback for when a ledger is fully validated.
// Fired once per ledger the first time trusted-validation count crosses the quorum
// threshold. Seq is passed alongside the ledger ID so the callee can look up or
// stamp the ledger without a secondary map lookup.
func (vt *ValidationTracker) SetFullyValidatedCallback(fn func(ledgerID consensus.LedgerID, ledgerSeq uint32)) {
	vt.publicationQuorumMu.RLock()
	vt.mu.Lock()
	vt.onFullyValidated = fn
	if fn != nil {
		vt.recheckFinalityLocked()
	}
	vt.mu.Unlock()
	vt.publicationQuorumMu.RUnlock()
	vt.drainFinality()
}

// SetOnStale installs a callback invoked once per validation dropped by
// ExpireOld. Mirrors rippled's Validations<Adaptor>::onStale contract —
// consumed by the on-disk validation archive to persist stale validations
// before they leave memory. Callback runs outside the tracker's mutex so it
// may do blocking work (channel send to a batched writer); callers must
// ensure it does not call back into the tracker. Pass nil to disable.
func (vt *ValidationTracker) SetOnStale(fn func(*consensus.Validation)) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	vt.onStale = fn
}

// Validation freshness windows mirror rippled's Validations.h:626
// isCurrent gate:
//   - validationCurrentWall: SignTime must be within this window of
//     wall-clock NOW (both past and future). A validation signed too
//     long ago is stale; one signed too far ahead is either clock-
//     skewed or forged. Rippled default: 5 minutes.
//   - validationCurrentLocal: SeenTime must be within this window of
//     wall-clock NOW (local-clock sanity). Rippled default: 3 minutes.
//   - validationCurrentEarly: negative — how far into the FUTURE a
//     SignTime may drift before we reject. Separately bounded because
//     the forward bound is normally tighter than the backward one.
//     Rippled default: 3 minutes.
const (
	validationCurrentWall  = 5 * time.Minute
	validationCurrentLocal = 3 * time.Minute
	validationCurrentEarly = 3 * time.Minute
)

// IsCurrent reports whether a validation's sign-time and seen-time are
// close enough to now to be considered "current" in rippled's sense.
// Exact mirror of Validations.h:148-166 isCurrent:
//
//	signTime > (now - validationCURRENT_EARLY) &&
//	signTime < (now + validationCURRENT_WALL) &&
//	(seenTime == 0 || seenTime < (now + validationCURRENT_LOCAL))
//
// Note on constant names: rippled's EARLY bounds the PAST on signTime
// (not "early" in the usual sense of future-side); WALL bounds the
// FUTURE on signTime. The prior go-xrpl implementation had the two
// swapped and used a past-bound on seenTime — three wire-parity bugs
// that would desync freshness decisions between Go and rippled peers
// under clock skew.
//
// `now` is the network-adjusted time from the adaptor so the freshness
// window honors the close-offset consensus has converged on.
func IsCurrent(now, signTime, seenTime time.Time) bool {
	// Past bound on signTime (rippled uses EARLY=3m here, NOT WALL=5m):
	// a validation signed more than EARLY in the past is stale —
	// interoperating peers already moved on.
	if !signTime.After(now.Add(-validationCurrentEarly)) {
		return false
	}
	// Future bound on signTime (rippled uses WALL=5m, NOT EARLY=3m):
	// a validation signed beyond WALL in the future indicates clock
	// skew or forgery.
	if !signTime.Before(now.Add(validationCurrentWall)) {
		return false
	}
	// Future bound on seenTime (rippled uses LOCAL=3m): detects a peer
	// with a fast local clock queuing validations "from the future"
	// and dumping them on us. SeenTime == 0 for self-built validations
	// — skip the check since there's no delivery moment to bound.
	if !seenTime.IsZero() && !seenTime.Before(now.Add(validationCurrentLocal)) {
		return false
	}
	return true
}

// Add adds a validation to the tracker.
// Returns true if this is a new validation (not duplicate).
func (vt *ValidationTracker) Add(validation *consensus.Validation) bool {
	return vt.addStatus(validation) == valStatusCurrent
}

// addStatus adds a validation and classifies the outcome. Only
// Current validations enter the quorum/trie indexes; every
// non-stale one is recorded in the by-seq evidence index first, so a
// double-sign is detected even at a seq the node has already superseded.
//
// Inbound filters match rippled's Validations::add (Validations.h:
// 623-707) and isCurrent:
//   - Both full and partial validations are tracked. A trusted partial
//     (Full=false) — emitted by a recovering validator that has not
//     fully applied the ledger — still steers branch selection through
//     the trie, mirroring rippled where updateTrie runs for every
//     trusted validation regardless of full-ness. The Full filter lives
//     in the quorum counters (countTrustedExcludingNegUNLLocked,
//     proposersValidated), not at the door — dropping partials here
//     blinds every peer's preferred-ledger steering during recovery.
//   - Stale or clock-skewed validations (outside the wall/local
//     windows defined above) are rejected via isCurrent.
//   - A non-monotonic seq (per-node enforcer floor, idle-reset after
//     validationSetExpires) is rejected: as conflicting when the node
//     already signed a different ledger — or the same ledger with a
//     different sign time — at that seq, as multiple on a cookie
//     mismatch, else as badSeq.
//   - Validations with seq below minSeq are rejected. Once a ledger
//     accepts, validations for seqs many rounds back are noise that
//     can never retroactively become quorum; keeping them in memory
//     wastes work on every checkFullValidation pass.
//   - The current/by-node tip follows rippled's signing-time rule: a
//     validation replaces the current tip only when its sign time is newer.
//     Sequence monotonicity and equivocation remain enforced independently by
//     bySequence/seqEnforcers.
//
// onFullyValidated is fired outside vt.mu. Engine callers defer finality so
// tracker and round state remain linearized until the engine mutex is released.
func (vt *ValidationTracker) addStatus(validation *consensus.Validation) valStatus {
	return vt.addStatusWithFinality(validation, true)
}

func (vt *ValidationTracker) addStatusWithFinality(validation *consensus.Validation, drainFinality bool) valStatus {
	if validation == nil {
		return valStatusStale
	}
	// The tracker owns every validation it admits. Clone before reading any
	// mutable field so later caller mutations cannot alter indexed state.
	validation = cloneValidation(validation)

	vt.mu.RLock()
	nowFn := vt.now
	vt.mu.RUnlock()
	now := nowFn()
	if !IsCurrent(now, validation.SignTime, validation.SeenTime) {
		return valStatusStale
	}

	vt.checkAcquired()

	// Pre-resolve ancestry outside vt.mu — cold-LRU walks would otherwise
	// serialise concurrent Add()s behind us.
	vt.mu.RLock()
	ancestrySnap := vt.ancestry
	trieSnap := vt.trie
	vt.mu.RUnlock()
	var preResolvedLedger ancestryResolution
	if trieSnap != nil && ancestrySnap != nil {
		preResolvedLedger, _ = resolveAncestry(ancestrySnap, validation.LedgerID, &validation.LedgerSeq)
	}

	// Admission is fenced only for the state mutation. Freshness checks,
	// ancestry resolution, and the finality callback all stay outside the
	// publication lease so a slow ingress path cannot extend the service
	// frontier's critical section.
	vt.publicationQuorumMu.RLock()
	defer func() {
		vt.publicationQuorumMu.RUnlock()
		if drainFinality {
			vt.drainFinality()
		}
	}()
	vt.mu.Lock()
	defer vt.mu.Unlock()

	// validation.NodeID is already master-shaped on entry — the
	// consensus router resolved the ephemeral signing pubkey through
	// the manifest cache before calling OnValidation. We can use it
	// directly as the map key, matching rippled's RCLValidations.cpp:
	// 165-186 calcNodeID(masterKey ?? signingKey) (the resolution now
	// happens at the wire seam, not here).
	resolvedID := validation.NodeID

	// Byzantine detector (Validations.h:637-681). Record the validation
	// as by-seq evidence, then enforce monotonically increasing seqs per
	// node. On a non-monotonic seq, classify against the entry already
	// tracked at that exact seq — catching a double-sign even after the
	// node's tip moved past it. Runs before the minSeq gate: rippled
	// classifies anything inside the freshness window.
	tracked := vt.trackBySequenceLocked(resolvedID, validation, now)
	enf := vt.seqEnforcers[resolvedID]
	if enf == nil {
		enf = &seqEnforcer{}
		vt.seqEnforcers[resolvedID] = enf
	}
	if !enf.advance(now, validation.LedgerSeq) {
		if tracked.LedgerID != validation.LedgerID {
			return valStatusConflicting
		}
		if !tracked.SignTime.Equal(validation.SignTime) {
			return valStatusConflicting
		}
		if tracked.Cookie != validation.Cookie {
			return valStatusMultiple
		}
		return valStatusBadSeq
	}

	// Reject far-stale validations below the sequence floor.
	if vt.minSeq > 0 && validation.LedgerSeq < vt.minSeq {
		return valStatusStale
	}

	existing, hasExisting := vt.byNode[resolvedID]

	// Add to ledger validations
	ledgerVals, exists := vt.validations[validation.LedgerID]
	if !exists {
		ledgerVals = &ledgerValidations{vals: make(map[consensus.NodeID]*consensus.Validation)}
		ledgerVals.touch(vt.now())
		vt.validations[validation.LedgerID] = ledgerVals
	}
	ledgerVals.vals[resolvedID] = validation
	votes := vt.votes[validation.LedgerID]
	if votes == nil {
		votes = &voteSet{
			first:   resolvedID,
			touched: vt.steadyNow(),
			byNode:  make(map[consensus.NodeID]*consensus.Validation),
		}
		vt.votes[validation.LedgerID] = votes
	}
	votes.byNode[resolvedID] = validation

	// Rippled's current_ map is replaced by signing time, not by sequence.
	// A higher-sequence validation with an older/equal sign time remains in
	// byLedger (and can therefore support its exact ledger) but does not move
	// the node's current tip or trie position.
	replaceCurrent := !hasExisting || validation.SignTime.After(existing.SignTime)
	if !replaceCurrent {
		// Rippled records the by-ledger evidence before returning Stale, but
		// only a Current validation drives checkAccept. A later trust/quorum
		// recheck can still promote this exact ledger without another message.
		return valStatusStale
	}
	vt.byNode[resolvedID] = validation

	// Steer the trie on trusted() alone — negUNL validators included —
	// mirroring rippled's updateTrie precondition. negUNL exclusion lives
	// on the quorum/support read paths, not on trie membership.
	if vt.trusted[resolvedID] {
		var prior *acquiringKey
		if hasExisting {
			prior = &acquiringKey{seq: existing.LedgerSeq, id: existing.LedgerID}
		}
		vt.updateTrieLocked(resolvedID, validation, preResolvedLedger, trieSnap, prior)
	}

	// Queue the fire-tuple under the lock; the deferred drainer revalidates
	// eligibility and invokes the callback only after vt.mu is released.
	vt.checkFullValidationLocked(validation.LedgerID, validation.LedgerSeq, true)
	return valStatusCurrent
}

// trackBySequenceLocked records validation in the by-seq evidence index
// and returns the entry tracked for (seq, node) — the prior validation
// when one exists, else validation itself. A prior entry signed more
// than validationCurrentWall before a newer one is disregarded and
// replaced, so an ancient double-sign no longer reads as conflicting
// (Validations.h:640-651). Caller must hold vt.mu.
func (vt *ValidationTracker) trackBySequenceLocked(
	nodeID consensus.NodeID,
	validation *consensus.Validation,
	now time.Time,
) *consensus.Validation {
	bucket := vt.bySequence[validation.LedgerSeq]
	if bucket == nil {
		bucket = &seqValidations{byNode: make(map[consensus.NodeID]*consensus.Validation)}
		vt.bySequence[validation.LedgerSeq] = bucket
	}
	bucket.touched = now
	tracked, ok := bucket.byNode[nodeID]
	if !ok || validation.SignTime.Sub(tracked.SignTime) > validationCurrentWall {
		bucket.byNode[nodeID] = validation
		return validation
	}
	return tracked
}

// checkFullValidationLocked records that a ledger crossed the quorum
// threshold and enqueues one exact (hash, sequence) notification. The queue
// is drained outside vt.mu; the drainer revalidates the live gate and current
// evidence immediately before invoking the callback.
//
// Zero-quorum edge case (empty UNL): requires at least one tracked
// validation for the ledger before firing, so we don't spuriously
// promote a ledger hash we haven't seen any validator sign.
//
// Negative-UNL filter: a validator on the negUNL is trusted for
// message acceptance but excluded from the quorum count here, matching
// rippled's LedgerMaster.cpp:952. Same-quorum with a validator
// temporarily disabled shouldn't require one MORE validation to finalize.
//
// Caller MUST hold publicationQuorumMu (read or write) followed by vt.mu.
func (vt *ValidationTracker) checkFullValidationLocked(
	ledgerID consensus.LedgerID,
	ledgerSeq uint32,
	respectUnavailable bool,
) bool {
	key := finalityKey{ledgerID: ledgerID, ledgerSeq: ledgerSeq}
	ledgerVals, exists := vt.validations[ledgerID]
	if !exists {
		vt.cancelFinalityLocked(key)
		return false
	}
	trustedCount := countTrustedAtSeqLocked(ledgerVals.vals, vt.trusted, vt.negUNL, ledgerSeq)
	// A zero quorum is only safe when there is at least one trusted full
	// validation for this exact hash/sequence. Untrusted and partial evidence
	// must never promote a ledger merely because the configured threshold is 0.
	if trustedCount == 0 || trustedCount < vt.quorum {
		vt.cancelFinalityLocked(key)
		return false
	}
	quorumUnavailable := vt.quorumUnavailableLocked()
	if !quorumUnavailable {
		vt.retainQuorumLocked(ledgerID, ledgerSeq)
	}
	// Keep a delivered marker intact while the live safety gate is closed, but
	// cancel an event that is still pending so a later gate reopening can
	// enqueue it again.
	if respectUnavailable && quorumUnavailable {
		if _, pending := vt.pendingGeneration[key]; pending {
			vt.cancelFinalityLocked(key)
		}
		return false
	}
	if vt.onFullyValidated == nil {
		return false
	}
	if _, done := vt.fired[key]; done {
		return false
	}
	vt.fired[key] = struct{}{}
	vt.enqueueFinalityLocked(key)
	return true
}

// retainQuorumLocked records the first proof at a sequence and advances only
// to a higher sequence. Caller must hold vt.mu and the publication quorum
// lease (read or write) that fences admission/configuration mutations.
func (vt *ValidationTracker) retainQuorumLocked(ledgerID consensus.LedgerID, ledgerSeq uint32) {
	if vt.retainedQuorum.valid && ledgerSeq <= vt.retainedQuorum.ledgerSeq {
		return
	}
	vt.retainedQuorum = retainedQuorumProof{
		ledgerID:  ledgerID,
		ledgerSeq: ledgerSeq,
		valid:     true,
	}
}

// recheckFinalityLocked reevaluates every stored hash/sequence pair after a
// trust, quorum, negative-UNL, or live-gate mutation. Caller must hold
// publicationQuorumMu (read or write) followed by vt.mu.
// Keys are sorted so enqueue order is deterministic despite map-backed
// storage.
func (vt *ValidationTracker) recheckFinalityLocked() {
	keys := make(map[finalityKey]struct{})
	for ledgerID, ledgerVals := range vt.validations {
		for _, validation := range ledgerVals.vals {
			if validation == nil {
				continue
			}
			keys[finalityKey{ledgerID: ledgerID, ledgerSeq: validation.LedgerSeq}] = struct{}{}
		}
	}
	ordered := make([]finalityKey, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].ledgerSeq != ordered[j].ledgerSeq {
			return ordered[i].ledgerSeq < ordered[j].ledgerSeq
		}
		return lexLessLgrID(ordered[i].ledgerID, ordered[j].ledgerID)
	})

	for _, key := range ordered {
		vt.checkFullValidationLocked(key.ledgerID, key.ledgerSeq, true)
	}
}

// enqueueFinalityLocked appends one notification and keeps the pending queue
// ordered by (sequence, hash). Caller must hold vt.mu.
func (vt *ValidationTracker) enqueueFinalityLocked(key finalityKey) {
	if _, exists := vt.pendingGeneration[key]; exists {
		return
	}
	vt.finalityGeneration++
	generation := vt.finalityGeneration
	vt.pendingGeneration[key] = generation
	vt.pendingFinality = append(vt.pendingFinality, finalityNotification{
		ledgerID:   key.ledgerID,
		ledgerSeq:  key.ledgerSeq,
		generation: generation,
	})
	sort.SliceStable(vt.pendingFinality, func(i, j int) bool {
		left, right := vt.pendingFinality[i], vt.pendingFinality[j]
		if left.ledgerSeq != right.ledgerSeq {
			return left.ledgerSeq < right.ledgerSeq
		}
		if left.ledgerID != right.ledgerID {
			return lexLessLgrID(left.ledgerID, right.ledgerID)
		}
		return left.generation < right.generation
	})
}

// cancelFinalityLocked removes a key's fired marker and pending generation.
// Queue compaction keeps repeated gate/trust churn from accumulating stale
// notifications while a callback is in flight.
func (vt *ValidationTracker) cancelFinalityLocked(key finalityKey) {
	delete(vt.fired, key)
	delete(vt.pendingGeneration, key)
	if len(vt.pendingFinality) == 0 {
		return
	}
	filtered := vt.pendingFinality[:0]
	for _, notification := range vt.pendingFinality {
		if notification.ledgerID == key.ledgerID && notification.ledgerSeq == key.ledgerSeq {
			continue
		}
		filtered = append(filtered, notification)
	}
	vt.pendingFinality = filtered
}

// drainFinality is the sole callback dispatcher. It claims the drainer role
// under vt.mu, then repeatedly pops and revalidates one notification before
// unlocking for the callback. Reentrant mutations only enqueue work; the
// active drainer observes and processes it after the callback returns.
func (vt *ValidationTracker) drainFinality() {
	vt.mu.Lock()
	if vt.dispatchingFinality || vt.finalityDeferrals > 0 {
		vt.mu.Unlock()
		return
	}
	vt.dispatchingFinality = true
	vt.mu.Unlock()

	for {
		vt.mu.Lock()
		if vt.finalityDeferrals > 0 {
			vt.dispatchingFinality = false
			vt.mu.Unlock()
			return
		}
		if len(vt.pendingFinality) == 0 {
			vt.dispatchingFinality = false
			vt.mu.Unlock()
			return
		}
		notification := vt.pendingFinality[0]
		vt.pendingFinality = vt.pendingFinality[1:]
		key := finalityKey{ledgerID: notification.ledgerID, ledgerSeq: notification.ledgerSeq}
		generation, pending := vt.pendingGeneration[key]
		if !pending || generation != notification.generation {
			vt.mu.Unlock()
			continue
		}
		delete(vt.pendingGeneration, key)

		// Demotion, trust removal, negative-UNL changes, or a closed live gate
		// can invalidate a queued callback while another goroutine is running.
		if !vt.finalityEligibleLocked(key, true) || vt.onFullyValidated == nil {
			vt.cancelFinalityLocked(key)
			vt.mu.Unlock()
			continue
		}
		callback := vt.onFullyValidated
		vt.mu.Unlock()
		callback(key.ledgerID, key.ledgerSeq)
	}
}

func (vt *ValidationTracker) beginFinalityDeferral() {
	vt.mu.Lock()
	vt.finalityDeferrals++
	vt.mu.Unlock()
}

func (vt *ValidationTracker) endFinalityDeferral() {
	vt.mu.Lock()
	if vt.finalityDeferrals == 0 {
		vt.mu.Unlock()
		panic("validation finality deferral underflow")
	}
	vt.finalityDeferrals--
	ready := vt.finalityDeferrals == 0
	vt.mu.Unlock()
	if ready {
		vt.drainFinality()
	}
}

func (vt *ValidationTracker) finalityEligibleLocked(key finalityKey, respectUnavailable bool) bool {
	ledgerVals, exists := vt.validations[key.ledgerID]
	if !exists {
		return false
	}
	trustedCount := countTrustedAtSeqLocked(ledgerVals.vals, vt.trusted, vt.negUNL, key.ledgerSeq)
	if trustedCount == 0 || trustedCount < vt.quorum {
		return false
	}
	return !respectUnavailable || !vt.quorumUnavailableLocked()
}

func (vt *ValidationTracker) quorumUnavailableLocked() bool {
	return vt.quorumUnavailable != nil && vt.quorumUnavailable()
}

// The hash lookup also happens at the tip and below quorum. Only a newer
// ledger with quorum can advance acceptance.
func (vt *ValidationTracker) readHashVotes(id consensus.LedgerID, seq, validatedSeq uint32) bool {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	tip := max(validatedSeq, vt.acceptedVoteTip.seq)
	if seq < tip {
		return false
	}
	vt.votesLocked(id)
	return seq > tip && vt.hasLiveQuorumLocked(id, seq)
}

// SetFeeSampleCallback receives fees from trusted full validations of a ledger
// and its parent after a live acceptance check, outside the tracker lock.
func (vt *ValidationTracker) SetFeeSampleCallback(fn func(uint32, []uint32)) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	vt.onFeeSample = fn
}

// ReadLedgerVotes refreshes the candidate before testing quorum. Only a
// successful check reads the parent. It reports whether the accepted tip
// has reached the candidate's height.
func (vt *ValidationTracker) ReadLedgerVotes(candidate, validated consensus.Ledger, now time.Time) bool {
	if candidate == nil || candidate.Seq() == 0 {
		return false
	}
	id, parent, seq := candidate.ID(), candidate.ParentID(), candidate.Seq()
	tip := timingOf(validated)
	vt.mu.Lock()
	if vt.acceptedVoteTip.seq > tip.seq {
		tip = vt.acceptedVoteTip
	}
	if seq <= tip.seq {
		vt.mu.Unlock()
		return true
	}
	if !canBeCurrent(candidate, tip, now.Truncate(time.Second)) {
		vt.mu.Unlock()
		return false
	}
	votes := vt.votesLocked(id)
	if !vt.hasLiveQuorumLocked(id, seq) {
		vt.mu.Unlock()
		return false
	}
	vt.acceptedVoteTip = timingOf(candidate)
	previous := vt.votesLocked(parent)
	callback := vt.onFeeSample
	var sample []uint32
	if callback != nil {
		sample = make([]uint32, 0, len(votes)+len(previous))
		sample = vt.appendFeesLocked(sample, votes)
		sample = vt.appendFeesLocked(sample, previous)
	}
	vt.mu.Unlock()
	if callback != nil {
		callback(seq, sample)
	}
	return true
}

// Fees are selected by hash alone. Quorum additionally checks the sequence
// and filters validators on the Negative UNL.
func (vt *ValidationTracker) appendFeesLocked(fees []uint32, votes map[consensus.NodeID]*consensus.Validation) []uint32 {
	for node, v := range votes {
		if !v.Full || !vt.trusted[node] {
			continue
		}
		fee := feetrack.LoadBase
		if v.HasLoadFee() {
			fee = v.LoadFee
		}
		fees = append(fees, fee)
	}
	return fees
}

// An alternative must have strictly more than quorum, even when the
// directly built ledger would need only quorum.
func (vt *ValidationTracker) alternativeLedger(validatedSeq uint32) (consensus.LedgerID, uint32) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	if vt.quorumUnavailableLocked() {
		return consensus.LedgerID{}, 0
	}

	type tally struct {
		seq   uint32
		count int
	}
	counts := make(map[consensus.LedgerID]tally)
	floor := max(validatedSeq, vt.acceptedVoteTip.seq)
	bestSeq := floor
	var best consensus.LedgerID
	vt.visitCurrentLocked(vt.now(), func(node consensus.NodeID, v *consensus.Validation) {
		if !v.Full || !vt.trusted[node] || vt.negUNL[node] {
			return
		}
		t := counts[v.LedgerID]
		if t.seq == 0 {
			t.seq = v.LedgerSeq
		}
		t.count++
		counts[v.LedgerID] = t
		if t.count > vt.quorum && t.seq > bestSeq {
			best, bestSeq = v.LedgerID, t.seq
		}
	})
	if bestSeq == floor {
		return consensus.LedgerID{}, 0
	}
	return best, bestSeq
}

func (vt *ValidationTracker) expireVotes() {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	now := vt.steadyNow()
	refresh := vt.keepLow < vt.keepHigh && !now.Before(vt.nextVoteRefresh)
	if refresh {
		vt.nextVoteRefresh = now.Add(validationSetExpires - validationLaggardFreshness)
	}
	for id, set := range vt.votes {
		seq := set.byNode[set.first].LedgerSeq
		if refresh && vt.keepLow <= seq && seq < vt.keepHigh {
			set.touched = now
		} else if now.Sub(set.touched) >= validationSetExpires {
			delete(vt.votes, id)
		}
	}
}

func (vt *ValidationTracker) votesLocked(id consensus.LedgerID) map[consensus.NodeID]*consensus.Validation {
	set := vt.votes[id]
	if set == nil {
		return nil
	}
	set.touched = vt.steadyNow()
	if retained := vt.validations[id]; retained != nil {
		retained.touch(vt.now())
	}
	return set.byNode
}

// GetTrustedFullValidations returns deep-cloned trusted full validations for
// exactly (ledgerID, ledgerSeq). The sequence filter is deliberately enforced
// inside the tracker so every protocol voting caller sees the same evidence.
func (vt *ValidationTracker) GetTrustedFullValidations(
	ledgerID consensus.LedgerID,
	ledgerSeq uint32,
) []*consensus.Validation {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	return vt.cloneTrustedFullLocked(vt.votesLocked(ledgerID), ledgerSeq)
}

// ArchivedTrustedFullValidations samples the same evidence as finality
// without extending the lifetime of any votes.
func (vt *ValidationTracker) ArchivedTrustedFullValidations(
	ledgerID consensus.LedgerID,
	ledgerSeq uint32,
) []*consensus.Validation {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	set := vt.validations[ledgerID]
	if set == nil {
		return nil
	}
	return vt.cloneTrustedFullLocked(set.vals, ledgerSeq)
}

// HasLiveQuorum checks eligibility for fee sampling without refreshing a
// surviving minority of votes after an archived quorum has been published.
func (vt *ValidationTracker) HasLiveQuorum(ledgerID consensus.LedgerID, seq uint32) bool {
	vt.mu.RLock()
	defer vt.mu.RUnlock()
	return vt.hasLiveQuorumLocked(ledgerID, seq)
}

func (vt *ValidationTracker) hasLiveQuorumLocked(ledgerID consensus.LedgerID, seq uint32) bool {
	set := vt.votes[ledgerID]
	if set == nil || vt.quorumUnavailableLocked() {
		return false
	}
	count := countTrustedAtSeqLocked(set.byNode, vt.trusted, vt.negUNL, seq)
	return count > 0 && count >= vt.quorum
}

func (vt *ValidationTracker) cloneTrustedFullLocked(
	votes map[consensus.NodeID]*consensus.Validation,
	ledgerSeq uint32,
) []*consensus.Validation {
	if votes == nil {
		return nil
	}
	result := make([]*consensus.Validation, 0, len(votes))
	for nodeID, validation := range votes {
		if validation == nil || !validation.Full || validation.LedgerSeq != ledgerSeq || !vt.trusted[nodeID] {
			continue
		}
		result = append(result, cloneValidation(validation))
	}
	return result
}

// RecheckFullyValidated returns the validations that currently count toward
// finality for ledgerID together with the quorum from the same tracker state.
// When the set no longer reaches quorum it removes the prior firing marker
// before unlocking, so a concurrent or later validation can notify again.
func (vt *ValidationTracker) RecheckFullyValidated(
	ledgerID consensus.LedgerID,
	seq uint32,
) ([]*consensus.Validation, int, bool) {
	vt.publicationQuorumMu.RLock()
	defer vt.publicationQuorumMu.RUnlock()
	vt.mu.Lock()
	defer vt.mu.Unlock()

	quorum := vt.quorum
	ledgerVals, exists := vt.validations[ledgerID]
	if !exists {
		vt.cancelFinalityLocked(finalityKey{ledgerID: ledgerID, ledgerSeq: seq})
		return nil, quorum, false
	}
	ledgerVals.touch(vt.now())

	result := make([]*consensus.Validation, 0, len(ledgerVals.vals))
	for nodeID, validation := range ledgerVals.vals {
		if validation == nil || !validation.Full || validation.LedgerSeq != seq ||
			validation.SignTime.IsZero() || !vt.trusted[nodeID] || vt.negUNL[nodeID] {
			continue
		}
		result = append(result, cloneValidation(validation))
	}
	accepted := len(result) > 0 && len(result) >= quorum
	key := finalityKey{ledgerID: ledgerID, ledgerSeq: seq}
	if !accepted {
		vt.cancelFinalityLocked(key)
		return result, quorum, false
	}
	quorumUnavailable := vt.quorumUnavailableLocked()
	if !quorumUnavailable {
		vt.retainQuorumLocked(ledgerID, seq)
	}
	if quorumUnavailable {
		// A queued event that has not reached its callback must be re-armed
		// when the live gate reopens. A previously delivered marker remains
		// idempotent across a temporary outage.
		if _, pending := vt.pendingGeneration[key]; pending {
			vt.cancelFinalityLocked(key)
		}
		return result, quorum, false
	}
	if vt.onFullyValidated != nil {
		if _, fired := vt.fired[key]; !fired {
			vt.fired[key] = struct{}{}
		}
	} else {
		delete(vt.fired, key)
	}
	return result, quorum, accepted
}

// BeginValidationPublication fences validation admission and configuration
// changes until the caller commits its publication decision and releases it.
// The returned snapshot includes a retained authenticated proof even when
// Available is false; Available describes only the live safety gate.
func (vt *ValidationTracker) BeginValidationPublication(
	seq uint32,
) consensus.ValidationPublicationSnapshot {
	vt.publicationQuorumMu.Lock()
	snapshot := vt.quorumValidatedLedgers(seq)
	return consensus.ValidationPublicationSnapshot{
		ValidationQuorumSnapshot: snapshot,
		Release:                  vt.publicationQuorumMu.Unlock,
	}
}

// QuorumValidatedLedgers returns current exact-sequence full-validation
// quorums under current trust and negative-UNL rules, plus the highest
// authenticated retained proof. Available reports whether the live quorum
// safety gate is open.
func (vt *ValidationTracker) QuorumValidatedLedgers(seq uint32) consensus.ValidationQuorumSnapshot {
	vt.publicationQuorumMu.RLock()
	defer vt.publicationQuorumMu.RUnlock()
	return vt.quorumValidatedLedgers(seq)
}

func (vt *ValidationTracker) quorumValidatedLedgers(seq uint32) consensus.ValidationQuorumSnapshot {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	quorum := vt.quorum
	available := !vt.quorumUnavailableLocked()
	result := make([]consensus.LedgerID, 0)
	if available {
		for ledgerID, ledgerVals := range vt.validations {
			if ledgerVals == nil {
				continue
			}
			count := countTrustedAtSeqLocked(ledgerVals.vals, vt.trusted, vt.negUNL, seq)
			if count > 0 && count >= quorum {
				result = append(result, ledgerID)
			}
		}
	}
	if vt.retainedQuorum.valid && vt.retainedQuorum.ledgerSeq == seq {
		seen := false
		for _, ledgerID := range result {
			if ledgerID == vt.retainedQuorum.ledgerID {
				seen = true
				break
			}
		}
		if !seen {
			result = append(result, vt.retainedQuorum.ledgerID)
		}
	}
	sort.Slice(result, func(i, j int) bool { return lexLessLgrID(result[i], result[j]) })
	snapshot := consensus.ValidationQuorumSnapshot{
		LedgerIDs: result,
		Quorum:    quorum,
		Available: available,
	}
	if vt.retainedQuorum.valid {
		snapshot.RetainedLedgerID = vt.retainedQuorum.ledgerID
		snapshot.RetainedLedgerSeq = vt.retainedQuorum.ledgerSeq
	}
	return snapshot
}

// countTrustedExcludingNegUNLLocked counts validators in ledgerVals
// that are trusted, not on the negUNL, AND issued a FULL validation.
// The Full filter is the quorum-side gate that lets Add track trusted
// partials (for trie steering) without letting them cross the
// finality threshold — mirroring rippled's numTrustedForLedger
// (Validations.h:1037-1050), which counts full validations only.
// Caller must hold vt.mu.
func countTrustedExcludingNegUNLLocked(
	ledgerVals map[consensus.NodeID]*consensus.Validation,
	trusted map[consensus.NodeID]bool,
	negUNL map[consensus.NodeID]bool,
	seq *uint32,
) int {
	count := 0
	for nodeID, v := range ledgerVals {
		if v != nil && v.Full && trusted[nodeID] && !negUNL[nodeID] && (seq == nil || v.LedgerSeq == *seq) {
			count++
		}
	}
	return count
}

func countTrustedAtSeqLocked(
	ledgerVals map[consensus.NodeID]*consensus.Validation,
	trusted map[consensus.NodeID]bool,
	negUNL map[consensus.NodeID]bool,
	seq uint32,
) int {
	return countTrustedExcludingNegUNLLocked(ledgerVals, trusted, negUNL, &seq)
}

// GetPreferred returns the network-preferred ledger and its parent as
// decided by the ancestry trie. Parked validations whose ledger has been
// acquired since the last poll are replayed into the trie first, so the
// trie decides unconditionally (rippled getPreferred via withTrie,
// Validations.h:849-879). When the trie yields no tip at all, falls back
// to the majority over still-acquiring ledgers; ok is false only when
// the trie is unwired or both sources are empty. largestIssued is the
// highest sequence this node has validated; it seeds uncommitted support
// from earlier seqs.
func (vt *ValidationTracker) GetPreferred(largestIssued uint32) (consensus.PreferredLedger, bool) {
	vt.checkAcquired()

	vt.mu.Lock()
	defer vt.mu.Unlock()
	if vt.trie == nil {
		return consensus.PreferredLedger{}, false
	}
	var (
		tip consensus.PreferredLedger
		ok  bool
	)
	if safeTrieCall("GetPreferred", func() {
		tip, ok = vt.trie.GetPreferred(largestIssued)
	}) {
		vt.resetTrieLocked()
		return consensus.PreferredLedger{}, false
	}
	if !ok {
		return vt.acquiringMajorityLocked()
	}
	return tip, true
}

// acquiringMajorityLocked is GetPreferred's fallback when the trie holds
// no tip: the still-acquiring ledger backed by the most trusted
// validators, ties broken by greater ledger ID (Validations.h:857-878).
// Caller must hold vt.mu.
func (vt *ValidationTracker) acquiringMajorityLocked() (consensus.PreferredLedger, bool) {
	var (
		bestKey acquiringKey
		bestN   int
	)
	for key, parked := range vt.acquiring {
		n := len(parked)
		if n > bestN || (n == bestN && lexLessLgrID(bestKey.id, key.id)) {
			bestKey = key
			bestN = n
		}
	}
	if bestN == 0 {
		return consensus.PreferredLedger{}, false
	}
	return consensus.PreferredLedger{ID: bestKey.id, Seq: bestKey.seq}, true
}

// proposersValidated returns the count of trusted validators whose
// MOST RECENT (highest-seq) full validation points at ledgerID. This
// is the peer-pressure signal rippled uses in shouldCloseLedger via
// adaptor_.proposersValidated(prevLedgerID_) at RCLConsensus.cpp:281.
//
// Mirrors numTrustedForLedger at Validations.h:1037-1050 — filters on
// trusted && full and intentionally does NOT filter negUNL (negUNL
// adjusts quorum, not the count).
func (vt *ValidationTracker) proposersValidated(ledgerID consensus.LedgerID) int {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	// Per-ledger map, not byNode — byNode overwrites once a validator
	// advances, but shouldCloseLedger's peer-pressure short-circuit needs
	// the historical count. Mirrors rippled's byLedger in RCLValidations.
	count := 0
	for nodeID, v := range vt.votesLocked(ledgerID) {
		if !vt.trusted[nodeID] {
			continue
		}
		if !v.Full {
			continue
		}
		count++
	}
	return count
}

// proposersFinished counts trusted validators whose latest validation is
// strictly past prev. Equivalent to rippled's proposersFinished →
// getNodesAfter used by checkConsensus to return MovedOn. Like
// getNodesAfter it reads the trie, so negUNL validators ARE counted here
// (they steer just like any trusted validator); negUNL only adjusts the
// quorum threshold, not this "have the peers moved on" signal.
func (vt *ValidationTracker) proposersFinished(prev consensus.Ledger) int {
	if prev == nil {
		return 0
	}
	// Support can expire between the pause decision and the successor query.
	vt.mu.Lock()
	vt.expireCurrentLocked(vt.now().Truncate(time.Second))
	vt.mu.Unlock()
	prevID := prev.ID()
	prevSeq := prev.Seq()
	for attempt := 0; attempt < 2; attempt++ {
		vt.checkAcquired()

		vt.mu.RLock()
		trie := vt.trie
		ancestry := vt.ancestry
		vt.mu.RUnlock()
		if trie == nil || ancestry == nil {
			break
		}
		if resolved, ok := resolveAncestry(ancestry, prevID, &prevSeq); ok && !resolved.retryable {
			vt.mu.Lock()
			current := vt.trie == trie
			var branch, tip uint32
			panicked := false
			if current {
				if safeTrieCall("BranchSupport", func() {
					branch = trie.BranchSupport(resolved.ledger)
				}) {
					panicked = true
				} else if safeTrieCall("TipSupport", func() {
					tip = trie.TipSupport(resolved.ledger)
				}) {
					panicked = true
				}
			}
			if panicked {
				vt.resetTrieLocked()
				vt.mu.Unlock()
				continue
			}
			vt.mu.Unlock()
			if current {
				if branch <= tip {
					return 0
				}
				return int(branch - tip)
			}
		}
		break
	}

	// Seq-only fallback when trie/ancestry isn't wired for prev (boot or
	// post-switch). Mirrors getNodesAfter's trie semantics, which count
	// every trusted tip past prev regardless of full-ness OR negUNL
	// membership — so partials and negUNL validators are included here
	// too, matching the trie fast-path above. Can over-count fork
	// validations — caller already gates on roundTime > LedgerMinConsensus.
	vt.mu.RLock()
	defer vt.mu.RUnlock()
	count := 0
	for nodeID, v := range vt.byNode {
		if !vt.trusted[nodeID] {
			continue
		}
		if v.LedgerSeq > prevSeq {
			count++
		}
	}
	return count
}

// PreferredFromValidations returns the most-popular trusted-validator
// tip at seq >= minSeq, ignoring local ancestry — the no-trie fallback
// for GetPreferred during deep catch-up. negUNL validators are counted,
// matching the trie-backed GetPreferred (rippled steers on trusted()
// alone). Ties resolved by higher seq then lexicographic ID.
func (vt *ValidationTracker) PreferredFromValidations(minSeq uint32) (consensus.LedgerID, uint32, bool) {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	type tally struct {
		count int
		seq   uint32
	}
	tips := make(map[consensus.LedgerID]tally)
	for nodeID, v := range vt.byNode {
		if !vt.trusted[nodeID] {
			continue
		}
		if v.LedgerSeq < minSeq {
			continue
		}
		t := tips[v.LedgerID]
		t.count++
		t.seq = v.LedgerSeq
		tips[v.LedgerID] = t
	}
	if len(tips) == 0 {
		return consensus.LedgerID{}, 0, false
	}
	var bestID consensus.LedgerID
	var best tally
	first := true
	for id, t := range tips {
		better := first ||
			t.count > best.count ||
			(t.count == best.count && t.seq > best.seq) ||
			(t.count == best.count && t.seq == best.seq && lexLessLgrID(id, bestID))
		if better {
			bestID = id
			best = t
			first = false
		}
	}
	return bestID, best.seq, true
}

func lexLessLgrID(a, b consensus.LedgerID) bool {
	for i := range len(a) {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// latestValidation returns the latest validation from a node.
func (vt *ValidationTracker) latestValidation(nodeID consensus.NodeID) *consensus.Validation {
	vt.mu.RLock()
	defer vt.mu.RUnlock()
	return cloneValidation(vt.byNode[nodeID])
}

// currentNodeIDs returns the node IDs of every validator whose latest
// tracked validation still passes the IsCurrent freshness gate — the set
// observed actively validating right now, partial or full, trusted or not.
// The gate matches Add()'s admission check, so a node appears iff its most
// recent validation is neither stale nor clock-skewed against the
// network-adjusted clock. Enumeration only; flushStale does the paired
// eviction that rippled folds into its current() sweep. Mirrors rippled's
// Validations::getCurrentNodeIDs — the live-participation set gathered when
// the engine refreshes the trusted set and quorum each round.
func (vt *ValidationTracker) currentNodeIDs() []consensus.NodeID {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	now := vt.now()
	ids := make([]consensus.NodeID, 0, len(vt.byNode))
	for nodeID, v := range vt.byNode {
		if IsCurrent(now, v.SignTime, v.SeenTime) {
			ids = append(ids, nodeID)
		}
	}
	return ids
}

func (vt *ValidationTracker) expireCurrentLocked(now time.Time) {
	vt.visitCurrentLocked(now, nil)
}

func (vt *ValidationTracker) visitCurrentLocked(now time.Time, visit func(consensus.NodeID, *consensus.Validation)) {
	for nodeID, v := range vt.byNode {
		if IsCurrent(now, v.SignTime, v.SeenTime) {
			if visit != nil {
				visit(nodeID, v)
			}
			continue
		}
		delete(vt.byNode, nodeID)
		vt.removeTrieValidationLocked(nodeID, acquiringKey{seq: v.LedgerSeq, id: v.LedgerID})
	}
}

// flushStale removes stale current validations and their matching trie tips.
// The engine heartbeat runs this even when finality stalls and ExpireOld stops.
func (vt *ValidationTracker) flushStale() {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	now := vt.now()
	vt.expireCurrentLocked(now)

	// Age out by-seq evidence and idle enforcer floors — rippled's
	// beast::expire(bySequence_) sweep. An enforcer idle past the window
	// would self-reset on next use, so deleting it is equivalent.
	for seq, bucket := range vt.bySequence {
		if now.Sub(bucket.touched) > validationSetExpires {
			delete(vt.bySequence, seq)
		}
	}
	for nodeID, enf := range vt.seqEnforcers {
		if now.Sub(enf.when) > validationSetExpires {
			delete(vt.seqEnforcers, nodeID)
		}
	}
}

// ExpireOld drops old validation sets below minSeq and fires onStale
// outside the mutex.
//
// A set created or read within validationSetExpires is retained even
// below the sequence floor — rippled's access-age expiry
// (validationSET_EXPIRES with byLedger touch) — so hot ledgers stay
// queryable for RPC and late peers. Memory stays bounded: Add rejects
// below the engine's minSeq gate, so a below-floor set cannot reheat
// from the network, and it drops on the first ExpireOld after going
// cold. Voting history expires separately during the periodic sweep.
func (vt *ValidationTracker) ExpireOld(minSeq uint32) {
	vt.mu.Lock()

	onStale := vt.onStale
	var stale []*consensus.Validation

	cutoff := vt.now().Add(-validationSetExpires).UnixNano()

	for ledgerID, ledgerVals := range vt.validations {
		var sample *consensus.Validation
		for _, v := range ledgerVals.vals {
			sample = v
			break
		}
		if sample == nil || sample.LedgerSeq >= minSeq {
			continue
		}
		if vt.keepLow < vt.keepHigh &&
			sample.LedgerSeq >= vt.keepLow && sample.LedgerSeq < vt.keepHigh {
			continue
		}
		if ledgerVals.lastAccess.Load() > cutoff {
			continue
		}
		for nodeID, v := range ledgerVals.vals {
			stale = append(stale, v)
			if latest, ok := vt.byNode[nodeID]; ok && latest == v {
				delete(vt.byNode, nodeID)
				vt.removeTrieValidationLocked(nodeID, acquiringKey{seq: v.LedgerSeq, id: v.LedgerID})
			}
		}
		delete(vt.validations, ledgerID)
		for key := range vt.fired {
			if key.ledgerID == ledgerID {
				vt.cancelFinalityLocked(key)
			}
		}
	}

	vt.mu.Unlock()

	if onStale == nil {
		return
	}
	for _, v := range stale {
		onStale(cloneValidation(v))
	}
}

// flush discards all current validation state — the latest validation per node,
// the per-ledger maps, the fully-validated firing set, and the trie — while
// preserving the retained quorum proof and configuration (trusted set, negUNL,
// quorum, freshness, clock, callbacks, ancestry, and sequence
// floor). Called on orderly shutdown and to reset for a clean
// restart-in-process. It does not fire onStale: the state is dropped,
// not archived.
func (vt *ValidationTracker) flush() {
	vt.publicationQuorumMu.Lock()
	defer vt.publicationQuorumMu.Unlock()
	vt.mu.Lock()
	defer vt.mu.Unlock()

	vt.validations = make(map[consensus.LedgerID]*ledgerValidations)
	clear(vt.votes)
	vt.acceptedVoteTip = ledgerTiming{}
	vt.nextVoteRefresh = time.Time{}
	vt.keepLow, vt.keepHigh = 0, 0
	vt.byNode = make(map[consensus.NodeID]*consensus.Validation)
	vt.bySequence = make(map[uint32]*seqValidations)
	vt.seqEnforcers = make(map[consensus.NodeID]*seqEnforcer)
	vt.fired = make(map[finalityKey]struct{})
	vt.pendingFinality = nil
	vt.pendingGeneration = make(map[finalityKey]uint64)
	vt.rebuildTrieLocked()
}
