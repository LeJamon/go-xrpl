// Copyright (c) 2024-2026. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package inbound

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
)

// DefaultMaxInFlightReplays caps GLOBAL concurrent replay-delta
// acquisitions. Chosen to cover a catchup burst without monopolizing
// a peer's request-serving capacity.
const DefaultMaxInFlightReplays = 16

// MaxPerPeerReplays caps the number of in-flight replay-delta
// acquisitions issued to a SINGLE peer. This is go-xrpl's own tuning
// knob — rippled's LedgerReplayer.h has several similar-but-distinct
// constants (MAX_NO_FEATURE_PEER_COUNT, SUB_TASK_MAX_TIMEOUTS) that
// govern related but different concerns. The value 2 is chosen to
// prevent a single peer from being overloaded and to avoid the
// silent-peer failure mode where all DefaultMaxInFlightReplays=16
// global slots land on one unresponsive peer. Enforced at Acquire
// time — when the cap is reached Acquire returns
// ErrPerPeerCapacityFull and the caller picks a different peer via
// ReplayCapablePeersExcluding.
const MaxPerPeerReplays = 2

// Sentinel errors the Replayer returns so callers can distinguish
// duplicate/capacity/unmatched conditions without string-matching.
var (
	// ErrAcquisitionExists signals Acquire was called for a hash that
	// already has an in-flight acquisition. The caller is expected to
	// drop the duplicate rather than double-issue a wire request.
	ErrAcquisitionExists = errors.New("replay delta acquisition already in flight for this hash")

	// ErrCapacityFull signals Acquire was called while the coordinator
	// is at its maxInFlight cap. The caller should back off and retry
	// after some existing acquisition completes or is abandoned.
	ErrCapacityFull = errors.New("replay delta acquisition capacity full")

	// ErrPerPeerCapacityFull signals Acquire was called while the
	// peer specified already has MaxPerPeerReplays in-flight. Caller
	// picks a different peer (rippled's LedgerReplayer.h:55
	// MAX_PEERS_PER_LEDGER semantic).
	ErrPerPeerCapacityFull = errors.New("replay delta per-peer capacity full")

	// ErrAcquisitionStopped signals Acquire was called after terminal shutdown.
	ErrAcquisitionStopped = errors.New("replay delta acquisition coordinator stopped")

	// ErrNoMatchingAcquisition signals HandleResponse received a
	// response whose LedgerHash doesn't match any in-flight acquisition.
	// This is a normal race (a stale or unsolicited reply) and should
	// be dropped silently by the caller.
	ErrNoMatchingAcquisition = errors.New("no in-flight replay delta acquisition matches this response hash")

	// ErrUnexpectedReplayPeer signals that a response came from a peer other
	// than the one currently authorized for the matching acquisition.
	ErrUnexpectedReplayPeer = errors.New("replay delta response came from an unexpected peer")
)

// TimedOutEntry is a compact summary of a timed-out acquisition. Lets
// the router re-issue via the legacy path (needs hash + seq + peerID)
// without retaining a reference to the *ReplayDelta past Abandon().
type TimedOutEntry struct {
	Hash   [32]byte
	Seq    uint32
	PeerID uint64
}

// Replayer coordinates concurrent *ReplayDelta acquisitions under a
// shared cap, backed by an inFlightRegistry. Transport-agnostic; the
// caller issues the wire request via its own NetworkSender. Mirrors
// rippled's LedgerReplayer.
type Replayer struct {
	delta      *inFlightRegistry[*ReplayDelta]
	generation atomic.Uint64

	logger *slog.Logger

	// clockMu guards only the swappable clock handed to newly-armed
	// acquisitions; the registry carries its own lock.
	clockMu sync.Mutex
	clock   Clock

	memoryMu sync.Mutex
	memory   shamap.AcquisitionMemoryAccount
}

// SetMemoryBudget attaches the node-owned acquisition account used to admit
// replay working sets. Call before starting acquisitions; existing entries
// retain the account they were admitted against until terminal cleanup.
func (r *Replayer) SetMemoryBudget(account shamap.AcquisitionMemoryAccount) {
	if r == nil {
		return
	}
	r.memoryMu.Lock()
	r.memory = account
	r.memoryMu.Unlock()
}

func (r *Replayer) currentMemoryBudget() shamap.AcquisitionMemoryAccount {
	r.memoryMu.Lock()
	defer r.memoryMu.Unlock()
	return r.memory
}

func reserveReplayHead(account shamap.AcquisitionMemoryAccount, bytes uint64) bool {
	if replay, ok := account.(interface{ TryReserveReplayHead(uint64) bool }); ok {
		return replay.TryReserveReplayHead(bytes)
	}
	return account.TryReserve(bytes)
}

// PrepareReplayResponse independently authenticates a wire response before
// it can mutate acquisition state. The decoded map and transaction metadata
// stay attached to the returned immutable object; callers must either pass it
// to ApplyReplayResponse or call Release.
//
// Processing admission is reserved before the SHAMap is rebuilt. A pressure
// error is therefore resumable and never becomes ErrReplayMalformed; the
// caller can retry the same response after another owner returns capacity.
func (r *Replayer) PrepareReplayResponse(ctx context.Context, resp *message.ReplayDeltaResponse) (*PreparedReplayResponse, error) {
	if resp == nil {
		return nil, malformedReplay("nil response")
	}
	return r.prepareReplay(ctx, resp, replayDeltaResponseBytes(resp), len(resp.Transactions), slices.Values(resp.Transactions))
}

func (r *Replayer) PrepareReplayFrame(ctx context.Context, frame *message.ReplayDeltaView) (*PreparedReplayResponse, error) {
	if frame == nil {
		return nil, malformedReplay("nil response")
	}
	size := replayResponseSize(len(frame.Response.LedgerHeader), frame.TransactionCount, frame.TransactionBytes)
	return r.prepareReplay(ctx, &frame.Response, size, frame.TransactionCount, frame.Transactions)
}

func (r *Replayer) prepareReplay(ctx context.Context, resp *message.ReplayDeltaResponse, bytes uint64, count int, transactions iter.Seq[[]byte]) (*PreparedReplayResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hdr, err := replayResponseHeader(resp)
	if err != nil {
		return nil, err
	}

	account := r.currentMemoryBudget()
	if err := reserveReplayProcessing(account, bytes); err != nil {
		return nil, err
	}
	reservation := &replayProcessingReservation{account: account, bytes: bytes}
	txMap, decoded, err := verifyReplayTransactions(ctx, transactions, count, hdr.TxHash)
	if err != nil {
		reservation.release()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		reservation.release()
		return nil, err
	}
	return &PreparedReplayResponse{
		response:    resp,
		hash:        hdr.Hash,
		header:      *hdr,
		txMap:       txMap,
		txs:         decoded,
		reservation: reservation,
	}, nil
}

// Generation identifies acquisitions that existed when an incoming frame was queued.
func (r *Replayer) Generation() uint64 {
	return r.generation.Load()
}

// FindAt excludes acquisitions created while the frame was waiting for verification.
func (r *Replayer) FindAt(hash [32]byte, generation uint64) *ReplayDelta {
	rd := r.Find(hash)
	if rd != nil && rd.generation <= generation {
		return rd
	}
	return nil
}

// NewReplayer returns a Replayer configured with the given concurrency
// cap. maxInFlight <= 0 defaults to DefaultMaxInFlightReplays.
// A nil logger defaults to slog.Default(); a nil clock defaults to
// SystemClock, matching the rest of this package.
func NewReplayer(logger *slog.Logger, clock Clock, maxInFlight int) *Replayer {
	if logger == nil {
		logger = slog.Default()
	}
	if clock == nil {
		clock = SystemClock
	}
	if maxInFlight <= 0 {
		maxInFlight = DefaultMaxInFlightReplays
	}
	return &Replayer{
		delta:  newInFlightRegistry[*ReplayDelta](maxInFlight, MaxPerPeerReplays),
		logger: logger,
		clock:  clock,
	}
}

// SetClock swaps the clock driving timeout decisions for subsequent
// Acquire calls. In-flight *ReplayDelta acquisitions keep the clock they
// captured at creation, so call SetClock once before any Acquire to avoid
// a mid-flow split. Intended for tests and DI.
func (r *Replayer) SetClock(c Clock) {
	if c == nil {
		c = SystemClock
	}
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	r.clock = c
}

// currentClock returns the clock a newly-armed acquisition should
// capture. Read under clockMu so a concurrent SetClock is race-free.
func (r *Replayer) currentClock() Clock {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	return r.clock
}

// Acquire arms a new *ReplayDelta for the ledger identified by hash,
// anchored on parent and asked from peerID. Returns:
//
//   - ErrAcquisitionExists: hash is already in flight. Caller should
//     drop the duplicate.
//   - ErrCapacityFull: we're at the maxInFlight cap. Caller should
//     back off.
//
// On success the returned *ReplayDelta is already registered in the
// in-flight map; the caller then issues the wire request via its own
// NetworkSender and, on wire-send failure, calls Abandon(hash) to free
// the slot. HandleResponse later resolves the response back to this
// acquisition via its ledger hash.
func (r *Replayer) Acquire(hash [32]byte, peerID uint64, parent *ledger.Ledger) (*ReplayDelta, error) {
	account := r.currentMemoryBudget()
	if account != nil && !reserveReplayHead(account, replayDeltaAdmissionBytes) {
		return nil, ErrReplayMemory
	}
	rd, err := r.delta.add(hash, peerID, func() *ReplayDelta {
		rd := NewReplayDeltaWithClock(hash, peerID, parent, r.logger, r.currentClock())
		rd.attachMemory(account, replayDeltaAdmissionBytes)
		rd.generation = r.generation.Add(1)
		return rd
	})
	if err != nil {
		if account != nil {
			if replay, ok := account.(interface{ ReleaseReplayHead(uint64) }); ok {
				replay.ReleaseReplayHead(replayDeltaAdmissionBytes)
			} else {
				account.Release(replayDeltaAdmissionBytes)
			}
		}
		return nil, err
	}
	return rd, nil
}

// HandleResponse routes resp to the matching in-flight acquisition
// (keyed by resp.LedgerHash), runs its GotResponse verifier, and
// returns the acquisition so the caller can drive Apply + adopt.
//
// Returns ErrNoMatchingAcquisition if no in-flight entry matches
// (stale/unsolicited reply). If verification fails inside GotResponse,
// returns the underlying error AND the still-registered *ReplayDelta
// so the caller can read its Hash/Seq/PeerID before calling Abandon
// to free the slot.
//
// Does NOT remove the entry from inFlight on success: the caller
// normally runs Apply and adopts, then calls Complete to finalize.
// This gives the caller a single, explicit point at which the slot is
// freed, making misbehavior attribution cleaner (a verification
// failure leaves the slot occupied until we explicitly abandon).
func (r *Replayer) HandleResponse(resp *message.ReplayDeltaResponse) (*ReplayDelta, error) {
	return r.handleResponseFrom(0, false, resp)
}

// HandleResponseFrom routes and verifies a response only when it came from a
// peer that was sent a request for the matching replay acquisition.
func (r *Replayer) HandleResponseFrom(peerID uint64, resp *message.ReplayDeltaResponse) (*ReplayDelta, error) {
	return r.handleResponseFrom(peerID, true, resp)
}

// ApplyReplayResponse commits an independently prepared response to the
// acquisition captured by the caller. The registry identity check and the
// acquisition mutation happen under one registry lock, so a late worker
// cannot update a replacement acquisition for the same ledger hash.
//
// A nil or stale expected acquisition returns ErrNoMatchingAcquisition after
// releasing prepared. Verification errors are applied only to the still
// current expected owner; memory, cancellation, and ownership errors leave
// that owner retryable.
func (r *Replayer) ApplyReplayResponse(
	peerID uint64,
	expected *ReplayDelta,
	resp *message.ReplayDeltaResponse,
	prepared *PreparedReplayResponse,
	verifyErr error,
) (*ReplayDelta, error) {
	return r.applyReplayResponse(peerID, expected, resp, prepared, verifyErr, true)
}

func (r *Replayer) applyReplayResponse(
	peerID uint64,
	expected *ReplayDelta,
	resp *message.ReplayDeltaResponse,
	prepared *PreparedReplayResponse,
	verifyErr error,
	enforcePeer bool,
) (*ReplayDelta, error) {
	if prepared != nil {
		defer prepared.Release()
	}
	if prepared != nil && !prepared.matches(resp) {
		return expected, ErrReplayResponseMismatch
	}
	if expected == nil {
		return nil, ErrNoMatchingAcquisition
	}
	if resp == nil {
		return expected, ErrReplayResponseMismatch
	}
	hash, validHash := ToHash32(resp.LedgerHash)
	if !validHash || hash != expected.hash {
		return expected, ErrReplayResponseMismatch
	}

	current, ok := r.delta.get(expected.hash)
	if !ok || current != expected {
		return nil, ErrNoMatchingAcquisition
	}
	if current.responseFinished() {
		return current, ErrReplayResponseConsumed
	}
	if !current.responseClaimed.CompareAndSwap(false, true) {
		return current, ErrReplayResponseConsumed
	}
	defer current.responseClaimed.Store(false)
	if enforcePeer && !current.WasTried(peerID) {
		return current, ErrUnexpectedReplayPeer
	}

	// Do not hold the registry lock across ReplayDelta.mu or local ledger
	// construction. A duplicate therefore leaves registry operations
	// responsive while another response is being applied. The final identity
	// check prevents a detached worker from returning an old owner to callers
	// after a replacement acquired the same hash.
	current.mu.Lock()
	var err error
	if verifyErr != nil {
		err = current.applyVerificationErrorLocked(verifyErr)
	} else {
		err = current.applyPreparedLocked(prepared)
	}
	current.mu.Unlock()
	if !r.isCurrentReplay(current) {
		return nil, ErrNoMatchingAcquisition
	}
	return current, err
}

func (r *Replayer) isCurrentReplay(replay *ReplayDelta) bool {
	if r == nil || replay == nil {
		return false
	}
	current, ok := r.delta.get(replay.hash)
	return ok && current == replay
}

func (r *ReplayDelta) applyVerificationErrorLocked(err error) error {
	if err == nil {
		return nil
	}
	if replayResponseRetryableError(err) {
		return err
	}
	if r.responseFinished() {
		return ErrReplayResponseConsumed
	}
	r.setStateLocked(StateFailed)
	r.err = err
	return err
}

func (r *ReplayDelta) applyPreparedLocked(prepared *PreparedReplayResponse) error {
	if r.responseFinished() {
		return ErrReplayResponseConsumed
	}
	if prepared == nil || prepared.hash != r.hash {
		return ErrReplayResponseMismatch
	}
	if err := r.installPrepared(prepared); err != nil {
		if replayResponseRetryableError(err) || errors.Is(err, ErrReplayResponseConsumed) {
			return err
		}
		r.setStateLocked(StateFailed)
		r.err = err
		return err
	}
	r.setStateLocked(StateReplayReady)
	r.err = nil
	return nil
}

func replayResponseRetryableError(err error) bool {
	return errors.Is(err, ErrReplayMemory) ||
		errors.Is(err, ErrReplayOwnership) ||
		errors.Is(err, ErrReplayResponseMismatch) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (r *Replayer) handleResponseFrom(peerID uint64, enforcePeer bool, resp *message.ReplayDeltaResponse) (*ReplayDelta, error) {
	if resp == nil {
		return nil, ErrNoMatchingAcquisition
	}
	hash, ok := ToHash32(resp.LedgerHash)
	if !ok {
		return nil, ErrNoMatchingAcquisition
	}

	rd, exists := r.delta.get(hash)
	if !exists {
		return nil, ErrNoMatchingAcquisition
	}
	if enforcePeer && !rd.WasTried(peerID) {
		return rd, ErrUnexpectedReplayPeer
	}

	prepared, verifyErr := r.PrepareReplayResponse(context.Background(), resp)
	return r.applyReplayResponse(peerID, rd, resp, prepared, verifyErr, enforcePeer)
}

// Complete removes the acquisition for hash from in-flight. Called
// after a successful adoption OR after an explicit caller-driven
// abandonment. No-op on unknown hash so callers can call it
// unconditionally at the end of a handle-response path.
func (r *Replayer) Complete(hash [32]byte) {
	if replay, ok := r.delta.removeItem(hash); ok {
		replay.releaseMemory()
	}
}

// Abandon is a synonym for Complete. Kept as a separate call for
// readability at the caller site — "we're giving up on this
// acquisition" vs "we finished it" tells a clearer story.
func (r *Replayer) Abandon(hash [32]byte) {
	r.Complete(hash)
}

// AbandonIfCurrent retires an acquisition after asynchronous verification.
func (r *Replayer) AbandonIfCurrent(replay *ReplayDelta) bool {
	r.delta.mu.Lock()
	if r.delta.items[replay.hash] != replay {
		r.delta.mu.Unlock()
		return false
	}
	delete(r.delta.items, replay.hash)
	r.delta.mu.Unlock()
	replay.releaseMemory()
	return true
}

// AbandonOtherAtSequence removes replay acquisitions for competing hashes at
// seq while preserving the hash selected by trusted validation quorum.
func (r *Replayer) AbandonOtherAtSequence(seq uint32, keep [32]byte) [][32]byte {
	if r == nil {
		return nil
	}
	var hashes [][32]byte
	for hash, replay := range r.delta.snapshot() {
		if hash != keep && replay.Seq() == seq && r.AbandonIfCurrent(replay) {
			hashes = append(hashes, hash)
		}
	}
	return hashes
}

// Stop drains the coordinator's in-flight map on shutdown. Returns the
// number of acquisitions that were in flight at stop time. Intended
// to be called from Components.Stop() during graceful shutdown so
// operators have an observable "N replay-delta acquisitions still
// pending at shutdown" count, and so subsequent calls to Acquire
// from late-arriving traffic don't spuriously grow the map post-stop.
//
// Implementation: we simply clear the registry. ReplayDelta instances
// are single-struct values (no goroutines of their own); the router's
// Run() goroutine owns the message loop that was feeding them, so once
// the context cancels the router stops and nothing will try to advance
// these acquisitions further. Callers that need a softer handoff (e.g.,
// "log each outstanding replay at stop") can iterate the slice returned
// by InFlight() before calling Stop.
func (r *Replayer) Stop() int {
	removed := r.delta.stopItems()
	for _, replay := range removed {
		replay.releaseMemory()
	}
	return len(removed)
}

// InFlight returns a snapshot of hashes currently being acquired.
// Sorted by the seq of their parent (parent.Sequence()+1 per
// ReplayDelta.Seq) so iteration is stable in tests. Hashes whose
// parent is nil (shouldn't happen in production) sort to the front as
// seq 0.
func (r *Replayer) InFlight() [][32]byte {
	snap := r.delta.snapshot()
	type entry struct {
		hash [32]byte
		seq  uint32
	}
	entries := make([]entry, 0, len(snap))
	for h, rd := range snap {
		entries = append(entries, entry{hash: h, seq: rd.Seq()})
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].seq < entries[j].seq })
	out := make([][32]byte, len(entries))
	for i, e := range entries {
		out[i] = e.hash
	}
	return out
}

// TimedOut returns summaries of every acquisition whose IsTimedOut()
// reports true. Caller typically loops through the results and
// Abandons each one, re-issuing via the legacy path with the captured
// Seq + PeerID. Returning TimedOutEntry (rather than bare hashes)
// removes a round-trip to fetch Seq/PeerID after the slot is freed.
func (r *Replayer) TimedOut() []TimedOutEntry {
	var out []TimedOutEntry
	for h, rd := range r.delta.snapshot() {
		if rd.IsTimedOut() {
			out = append(out, TimedOutEntry{
				Hash:   h,
				Seq:    rd.Seq(),
				PeerID: rd.PeerID(),
			})
		}
	}
	// Stable order for deterministic test assertions.
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// SubTaskTimedOut returns acquisitions whose current peer has gone
// silent past subTaskRetryInterval but are still within the outer
// budget and have retry attempts remaining. The caller rotates each
// to a new peer by calling ReplayDelta.NoteSubTaskRetry(newPeerID)
// and re-issuing the wire request. Separated from TimedOut so the
// router handles rotation vs. abandon distinctly.
func (r *Replayer) SubTaskTimedOut() []*ReplayDelta {
	var out []*ReplayDelta
	for _, rd := range r.delta.snapshot() {
		if rd.IsSubTaskTimedOut() && !rd.IsTimedOut() && !rd.RetriesExhausted() {
			out = append(out, rd)
		}
	}
	// Stable order by seq for deterministic test assertions.
	sort.Slice(out, func(i, j int) bool { return out[i].Seq() < out[j].Seq() })
	return out
}

// Count returns the current number of in-flight acquisitions.
func (r *Replayer) Count() int {
	return r.delta.count()
}

// Has reports whether the given hash is currently in flight. Useful
// for callers that want to cheap-skip a duplicate Acquire without
// incurring the ErrAcquisitionExists round-trip.
func (r *Replayer) Has(hash [32]byte) bool {
	return r.delta.has(hash)
}

// Find preserves acquisition identity across detached preparation. Callers that
// retain the result asynchronously must also retain its memory ownership.
func (r *Replayer) Find(hash [32]byte) *ReplayDelta {
	rd, _ := r.delta.get(hash)
	return rd
}
