package inbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
)

// Sentinel errors returned by the replay-delta apply path. R5.16 —
// callers use errors.Is for matching so the wording can evolve
// without breaking test assertions on string contents.
var (
	// ErrReplayMemory means the response's retained transaction and metadata
	// working set could not be admitted. The acquisition remains registered so
	// the caller can retry after another owner returns memory.
	ErrReplayMemory = errors.New("replay delta memory budget exhausted")

	// ErrReplayOwnership means the caller tried to advance an acquisition
	// after its owner had already released it. It is local lifecycle state,
	// not evidence that a peer sent malformed protocol data.
	ErrReplayOwnership = errors.New("replay delta ownership has ended")

	// ErrReplayResponseConsumed means a prepared response was submitted more
	// than once. A prepared response owns exactly one processing reservation
	// and cannot be applied to multiple acquisitions.
	ErrReplayResponseConsumed = errors.New("replay delta prepared response already consumed")

	// ErrReplayResponseMismatch means a prepared response does not belong to
	// the wire response or acquisition supplied by the caller.
	ErrReplayResponseMismatch = errors.New("replay delta prepared response does not match acquisition")

	// ErrReplayMalformed means the response is not self-consistent: its header
	// does not hash to the advertised ledger hash or its transactions do not
	// rebuild the header's transaction root.
	ErrReplayMalformed = errors.New("replay delta: malformed response")

	// ErrReplayParentMismatch means the requested ledger is not a child of the selected replay parent.
	ErrReplayParentMismatch = errors.New("replay delta: parent hash mismatch")
	// ErrReplaySequenceMismatch means the response is not the selected parent's direct successor.
	ErrReplaySequenceMismatch = errors.New("replay delta: ledger seq mismatch")

	// ErrReplayTxParse wraps parse failures on peer-supplied tx blobs.
	// Either a peer fork or wire corruption that escaped GotResponse.
	ErrReplayTxParse = errors.New("replay delta: parse tx failed")

	// ErrReplayTxDiverged signals the engine returned a non-applied
	// result (terRETRY / tef* / tem* / tel*) on a tx that rippled
	// successfully applied (the peer served it in the delta, so its
	// canonical ledger embedded it). Rippled's BuildLedger.cpp:246 +
	// Transactor.cpp:1108,1215-1267 only rawTxInsert's the tx leaf
	// when applied==true (tes / tec); anything else drops the tx from
	// the view. Installing the peer-supplied leaf on non-applied
	// branches was a go-xrpl-only divergence (see R6.4) that papered
	// over a real engine disagreement — when the engine rejects a tx
	// that rippled accepted, AccountHash will diverge regardless, so
	// preserving the leaf bought nothing and obscured the root cause.
	// Fail loudly instead so the replay falls back to legacy catchup.
	ErrReplayTxDiverged = errors.New("replay delta: tx result diverges from peer")

	// ErrReplayMetadataDiverged means the engine produced metadata whose
	// serialized bytes differ from the authenticated peer leaf. Metadata is
	// part of the transaction-tree value, so semantic equivalence is not
	// sufficient for replay.
	ErrReplayMetadataDiverged = errors.New("replay delta: transaction metadata diverges from peer")

	// ErrReplayStateDiverged means replay produced a different state-map root
	// from the authenticated target header.
	ErrReplayStateDiverged = errors.New("replay delta: state root diverges from peer")

	// ErrReplayHeaderDiverged means replay produced a different transaction
	// root or ledger hash from the authenticated target header.
	ErrReplayHeaderDiverged = errors.New("replay delta: header diverges from peer")

	// ErrReplayApplyPanic marks an apply panic as an unclassified operational
	// failure. It deliberately does not unwrap to an engine-divergence
	// sentinel: callers must not publish a diagnostic panic as proof of a
	// reproducible protocol disagreement.
	ErrReplayApplyPanic = errors.New("replay delta: apply panic recovered")

	// ErrReplayLeafInstall wraps SHAMap AddTransactionWithMeta
	// failures when installing a verified leaf blob into the child
	// ledger's tx map. Rare — indicates a corrupt leaf byte stream
	// that survived GotResponse's hash check, which is theoretically
	// impossible without hash-collision-level corruption.
	ErrReplayLeafInstall = errors.New("replay delta: install tx leaf failed")
)

// ReplayMemoryError records the minimum processing reservation that was
// denied. Callers can wait for that exact amount of external capacity without
// treating local resource pressure as peer misconduct.
type ReplayMemoryError struct {
	Required uint64
	Capacity uint64
}

func (e *ReplayMemoryError) Error() string {
	if e == nil {
		return ErrReplayMemory.Error()
	}
	if e.Capacity != 0 && e.Required > e.Capacity {
		return fmt.Sprintf("%s: required %d bytes exceeds processing capacity %d; increase the configured shared or acquisition allowance", ErrReplayMemory, e.Required, e.Capacity)
	}
	return fmt.Sprintf("%s: required %d bytes", ErrReplayMemory, e.Required)
}

func (e *ReplayMemoryError) Unwrap() error { return ErrReplayMemory }

// replayProcessingReservation is the ownership token for a response's
// decoded representation. A reservation can either be released by the
// preparation worker or transferred exactly once to the acquisition that
// accepted the response.
type replayProcessingReservation struct {
	account shamap.AcquisitionMemoryAccount
	bytes   uint64
}

func (r *replayProcessingReservation) release() {
	if r != nil {
		releaseReplayProcessing(r.account, r.bytes)
	}
}

func releaseReplayProcessing(account shamap.AcquisitionMemoryAccount, bytes uint64) {
	if account == nil || bytes == 0 {
		return
	}
	if replay, ok := account.(interface{ ReleaseReplayProcessing(uint64) }); ok {
		replay.ReleaseReplayProcessing(bytes)
		return
	}
	account.Release(bytes)
}

func reserveReplayProcessing(account shamap.AcquisitionMemoryAccount, bytes uint64) error {
	if account == nil || bytes == 0 {
		return nil
	}
	if replay, ok := account.(interface{ TryReserveReplayProcessing(uint64) bool }); ok {
		if replay.TryReserveReplayProcessing(bytes) {
			return nil
		}
		return replayProcessingMemoryError(account, bytes)
	}
	if account.TryReserve(bytes) {
		return nil
	}
	return replayProcessingMemoryError(account, bytes)
}

func replayProcessingMemoryError(account shamap.AcquisitionMemoryAccount, required uint64) error {
	pressure := &ReplayMemoryError{Required: required}
	if replay, ok := account.(interface{ ReplayProcessingCapacity() uint64 }); ok {
		pressure.Capacity = replay.ReplayProcessingCapacity()
	} else if account, ok := account.(interface{ Capacity() uint64 }); ok {
		pressure.Capacity = account.Capacity()
	}
	return pressure
}

// replayDeltaTimeout caps the TOTAL budget a replay-delta acquisition
// is allowed across its entire retry loop (sub-task timeouts +
// peer-swaps + legacy fallback). Crossing this budget triggers the
// outer-failure path in the router, which abandons the acquisition
// and re-arms via the legacy mtGET_LEDGER path. Sized to comfortably
// cover rippled's inner budget (SubTaskRetry × Max + FallbackTime ≈
// 2.5s + 2s = 4.5s) with safety margin for slow WAN RTTs.
const replayDeltaTimeout = 10 * time.Second

// subTaskRetryInterval is the per-peer sub-task timeout. A request
// that hasn't received a matching response within this window is
// considered dropped and the router rotates to a new peer. Matches
// rippled's LedgerReplayer.h:49 SUB_TASK_TIMEOUT.
const subTaskRetryInterval = 250 * time.Millisecond

// subTaskRetryMax caps how many distinct peers are tried before the
// outer budget kicks in and we fall back to the legacy path. Matches
// rippled's LedgerReplayer.h:51 SUB_TASK_MAX_TIMEOUTS.
const subTaskRetryMax = 10

// replayDeltaAdmissionBytes protects the processing headroom for each
// in-flight replay before a peer response arrives. Sixteen concurrent
// acquisitions therefore retain 128 MiB of replay-head capacity; response
// decoding uses its separate protected processing category.
const replayDeltaAdmissionBytes = 8 << 20

const (
	replayDeltaResponseFixedBytes = 64 << 10
	replayDeltaDecodedTxBytes     = 256
)

// DecodedTx pairs a verified transaction with its metadata-derived index.
// Returned (in TransactionIndex order) by ReplayDelta.OrderedTxs() once
// verification has succeeded — so consumers that re-apply the txs against
// the parent state map can do so in the same order rippled used when
// originally building the ledger.
type DecodedTx struct {
	// Index is sfTransactionIndex from the metadata. Mirrors the key
	// rippled uses when ordering txs at LedgerReplayMsgHandler.cpp:266.
	Index uint32 `json:"index"`
	// Hash is the canonical XRPL transaction ID
	// (sha512Half(HashPrefix::transactionID, txBytes)).
	Hash [32]byte `json:"hash"`
	// TxBytes is the canonical binary-codec serialization of the transaction.
	// LeafBlob retains the original wire representation for the SHAMap value.
	TxBytes []byte `json:"tx_bytes"`
	// MetaBytes is the binary-codec serialization of the transaction
	// metadata (includes sfTransactionIndex). Carried alongside TxBytes
	// because tec/tef metadata is required to recompute the new state.
	MetaBytes []byte `json:"meta_bytes"`
	// LeafBlob is the original wire blob (VL(tx) + VL(meta)) as inserted
	// into the tx SHAMap. Re-emitting this avoids a second VL pass when
	// the consumer wants to mirror rippled's tx-with-meta leaf format.
	LeafBlob []byte `json:"leaf_blob"`
}

// ReplayDelta tracks an outbound mtREPLAY_DELTA_REQUEST and verifies the
// matching response. Mirrors rippled's LedgerReplayMsgHandler::
// processReplayDeltaResponse algorithm at LedgerReplayMsgHandler.cpp:221-293:
//
//  1. Reject responses that carry an error or an empty header.
//  2. Deserialize the header and recompute its hash; abort on mismatch.
//  3. Reconstruct the tx SHAMap by inserting every leaf blob keyed by its
//     tx hash, using the full wire blob (tx + metadata VLs) as the value
//     so the SHAMap root matches the header's tx hash.
//  4. Compare the rebuilt root against header.TxHash; abort on mismatch.
//
// On success the verified header and the ordered tx list become available
// via Result() and OrderedTxs(); the consumer (consensus router) then
// adopts the ledger by re-applying the txs against the parent state.
type ReplayDelta struct {
	generation uint64
	hash       [32]byte
	peerID     atomic.Uint64
	parent     *ledger.Ledger
	clock      Clock
	created    time.Time
	logger     *slog.Logger

	mu              sync.Mutex
	state           atomic.Uint32
	responseClaimed atomic.Bool
	err             error
	result          *ledger.Ledger // pre-apply: parent state carried through
	derived         *ledger.Ledger // post-apply: state map re-derived by the engine
	txs             []DecodedTx

	// Admission follows the replay through application and asynchronous diagnosis.
	// Abandonment releases only the original owner.
	memory                shamap.AcquisitionMemoryAccount
	memoryHeadBytes       uint64
	processingReservation *replayProcessingReservation
	memoryRelease         sync.Once
	memoryOwners          uint64

	// subTaskStart is the time of the last wire request (initial send
	// or peer rotation). Drives IsSubTaskTimedOut without touching
	// `created` (which bounds the outer budget).
	subTaskStart time.Time
	// retryCount is the number of peer rotations performed so far. At
	// subTaskRetryMax the caller escalates to the legacy path.
	retryCount int
	// triedPeers remembers peers already asked; the router passes this
	// to ReplayCapablePeersExcluding so we don't loop back to a silent
	// peer. Stored as a slice (not a set) because subTaskRetryMax is
	// small and we need deterministic iteration.
	triedPeers []uint64
}

// NewReplayDelta creates a ReplayDelta acquisition for the ledger
// identified by hash. The acquisition is initialized in StateWantBase
// (the first State value) and transitions to StateComplete or StateFailed
// once GotResponse runs.
//
// parent is the validated ledger at seq-1. It anchors the resulting
// ledger's state map: rippled's downstream LedgerReplayer re-applies the
// verified txs against this parent's state to derive the final state.
// Phase B does not run that replay — it only verifies framing and exposes
// the ordered txs — so parent is held but not mutated here.
func NewReplayDelta(hash [32]byte, peerID uint64, parent *ledger.Ledger, logger *slog.Logger) *ReplayDelta {
	return NewReplayDeltaWithClock(hash, peerID, parent, logger, SystemClock)
}

// NewReplayDeltaWithClock is like NewReplayDelta but accepts an explicit
// Clock so tests (or any caller with its own time source) can drive
// timeout behavior without touching the wall clock.
func NewReplayDeltaWithClock(hash [32]byte, peerID uint64, parent *ledger.Ledger, logger *slog.Logger, clock Clock) *ReplayDelta {
	if logger == nil {
		logger = slog.Default()
	}
	if clock == nil {
		clock = SystemClock
	}
	now := clock.Now()
	replay := &ReplayDelta{
		hash:         hash,
		parent:       parent,
		clock:        clock,
		created:      now,
		subTaskStart: now,
		logger:       logger,
		triedPeers:   []uint64{peerID},
		memoryOwners: 1,
	}
	replay.setStateLocked(StateWantBase)
	replay.peerID.Store(peerID)
	return replay
}

func (r *ReplayDelta) setStateLocked(state State) {
	r.state.Store(uint32(state))
}

func (r *ReplayDelta) responseFinished() bool {
	switch r.State() {
	case StateComplete, StateReplayReady, StateFailed:
		return true
	default:
		return false
	}
}

func (r *ReplayDelta) attachMemory(account shamap.AcquisitionMemoryAccount, bytes uint64) {
	r.mu.Lock()
	r.memory = account
	r.memoryHeadBytes = bytes
	r.mu.Unlock()
}

func (r *ReplayDelta) attachProcessingMemory(account shamap.AcquisitionMemoryAccount) {
	r.mu.Lock()
	r.memory = account
	r.mu.Unlock()
}

// reserveResponseMemory admits the retained response representation while the
// caller holds r.mu. The wire response itself is decoded outside this type, so
// the estimate includes the original blobs, SHAMap leaf copies and decoded
// transaction slice overhead that remain reachable after GotResponse returns.
func (r *ReplayDelta) reserveResponseMemory(resp *message.ReplayDeltaResponse) error {
	bytes := replayDeltaResponseBytes(resp)
	return r.reserveProcessingMemory(bytes)
}

// reserveProcessingMemory charges decoded replay payloads to the processing
// category while the caller is retaining them. The charge is released by the
// replay owner after use or on any construction/abandonment error.
func (r *ReplayDelta) reserveProcessingMemory(bytes uint64) error {
	if r != nil && r.memoryOwners == 0 {
		return ErrReplayOwnership
	}
	if r == nil || r.memory == nil || bytes == 0 {
		return nil
	}
	var held uint64
	if r.processingReservation != nil {
		held = r.processingReservation.bytes
	}
	required := held + bytes
	if required < held {
		return &ReplayMemoryError{Required: ^uint64(0)}
	}
	if err := reserveReplayProcessing(r.memory, bytes); err != nil {
		if pressure, ok := err.(*ReplayMemoryError); ok {
			pressure.Required = required
		}
		return err
	}
	if r.processingReservation == nil {
		r.processingReservation = &replayProcessingReservation{
			account: r.memory,
		}
	}
	r.processingReservation.bytes += bytes
	return nil
}

// RetainMemory keeps the replay's admission alive for an asynchronous owner.
// A nil release means ownership has already ended.
func (r *ReplayDelta) RetainMemory() func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.memoryOwners == 0 {
		return nil
	}
	r.memoryOwners++
	return sync.OnceFunc(r.releaseMemoryOwner)
}

func (r *ReplayDelta) releaseMemory() {
	r.memoryRelease.Do(r.releaseMemoryOwner)
}

func (r *ReplayDelta) releaseMemoryOwner() {
	r.mu.Lock()
	r.memoryOwners--
	if r.memoryOwners != 0 {
		r.mu.Unlock()
		return
	}
	account := r.memory
	headBytes := r.memoryHeadBytes
	processingReservation := r.processingReservation
	r.memory = nil
	r.memoryHeadBytes = 0
	r.processingReservation = nil
	r.mu.Unlock()
	processingReservation.release()
	if account == nil {
		return
	}
	if headBytes != 0 {
		if replay, ok := account.(interface{ ReleaseReplayHead(uint64) }); ok {
			replay.ReleaseReplayHead(headBytes)
		} else {
			account.Release(headBytes)
		}
	}
}

// ReleaseMemory ends the original owner's admission. Diagnostic owners retain
// their admission until their own release function is called.
func (r *ReplayDelta) ReleaseMemory() {
	r.releaseMemory()
}

func replayDeltaResponseBytes(resp *message.ReplayDeltaResponse) uint64 {
	if resp == nil {
		return 0
	}
	payloadBytes := 0
	for _, blob := range resp.Transactions {
		payloadBytes += len(blob)
	}
	return replayResponseSize(len(resp.LedgerHeader), len(resp.Transactions), payloadBytes)
}

func replayResponseSize(headerBytes, count, transactionBytes int) uint64 {
	// The SHAMap item, the original leaf, and the canonical tx plus metadata each own their bytes.
	return replayDeltaResponseFixedBytes + uint64(headerBytes) + 3*uint64(transactionBytes) + replayDeltaDecodedTxBytes*uint64(count)
}

// PreparedReplayResponse is an immutable, independently verified replay
// response. Preparation owns a processing-memory reservation until the
// response is either released or transferred to one matching acquisition by
// Replayer.ApplyReplayResponse.
//
// The parsed map and transaction slice deliberately remain private. This
// prevents a worker from changing authenticated data between verification
// and owner-side admission, and keeps callers from accidentally retaining a
// second unaccounted representation.
type PreparedReplayResponse struct {
	response *message.ReplayDeltaResponse
	hash     [32]byte
	header   header.LedgerHeader
	txMap    *shamap.SHAMap
	txs      []DecodedTx

	mu          sync.Mutex
	reservation *replayProcessingReservation
}

// Release returns a prepared response's processing reservation when no
// acquisition accepted it. It is safe to call more than once, including after
// successful transfer to an acquisition.
func (p *PreparedReplayResponse) Release() {
	if p == nil {
		return
	}
	p.mu.Lock()
	reservation := p.reservation
	p.reservation = nil
	p.mu.Unlock()
	if reservation != nil {
		reservation.release()
	}
}

func (p *PreparedReplayResponse) takeReservation() (*replayProcessingReservation, error) {
	if p == nil {
		return nil, ErrReplayResponseConsumed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reservation == nil {
		return nil, ErrReplayResponseConsumed
	}
	reservation := p.reservation
	p.reservation = nil
	return reservation, nil
}

func (p *PreparedReplayResponse) matches(resp *message.ReplayDeltaResponse) bool {
	return p != nil && p.response == resp
}

const replayStoredWorkspaceBytes = (128 << 20) + (256 << 10)

func replayStoredEntryBytes(payload int) (uint64, bool) {
	const overhead = uint64(1024)
	if payload < 0 || uint64(payload) > (^uint64(0)-overhead)/4 {
		return 0, false
	}
	// Payload copies, derived leaves and allocator rounding; decoded slice
	// entries, transaction-index buckets and tree bookkeeping.
	return 4*uint64(payload) + overhead, true
}

// NewStoredLedgerReplay creates a complete replay from locally stored parent
// and target ledgers. The target's transaction leaves are decoded and ordered
// by sfTransactionIndex so Apply can rebuild the target deterministically.
func NewStoredLedgerReplay(parent, target *ledger.Ledger, logger *slog.Logger) (*ReplayDelta, error) {
	return NewStoredLedgerReplayWithMemory(parent, target, logger, nil)
}

// NewStoredLedgerReplayWithMemory is NewStoredLedgerReplay with an optional
// processing-memory owner. Call ReleaseMemory after the replay and its
// diagnostics no longer need the decoded transaction data.
func NewStoredLedgerReplayWithMemory(
	parent, target *ledger.Ledger,
	logger *slog.Logger,
	account shamap.AcquisitionMemoryAccount,
) (*ReplayDelta, error) {
	return NewStoredLedgerReplayWithMemoryContext(context.Background(), parent, target, logger, account)
}

// NewStoredLedgerReplayWithMemoryContext bounds and cancels stored transaction
// decoding before admitting retained payloads. The caller owns ReleaseMemory.
func NewStoredLedgerReplayWithMemoryContext(
	ctx context.Context,
	parent, target *ledger.Ledger,
	logger *slog.Logger,
	account shamap.AcquisitionMemoryAccount,
) (*ReplayDelta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parent == nil {
		return nil, errors.New("stored replay parent is nil")
	}
	if target == nil {
		return nil, errors.New("stored replay target is nil")
	}
	if !parent.IsClosed() {
		return nil, errors.New("stored replay parent is not closed")
	}
	if !target.IsClosed() {
		return nil, errors.New("stored replay target is not closed")
	}

	parentHash := parent.Hash()
	targetHeader := target.Header()
	if targetHeader.ParentHash != parentHash {
		return nil, fmt.Errorf(
			"%w: target parent %x, expected %x",
			ErrReplayParentMismatch,
			targetHeader.ParentHash[:8],
			parentHash[:8],
		)
	}
	if parent.Sequence() == ^uint32(0) {
		return nil, fmt.Errorf(
			"%w: parent sequence %d has no successor",
			ErrReplaySequenceMismatch,
			parent.Sequence(),
		)
	}
	expectedSequence := parent.Sequence() + 1
	if targetHeader.LedgerIndex != expectedSequence {
		return nil, fmt.Errorf(
			"%w: target %d, expected %d",
			ErrReplaySequenceMismatch,
			targetHeader.LedgerIndex,
			expectedSequence,
		)
	}
	parentHeader := parent.Header()
	expectedResolution := consensus.GetNextLedgerTimeResolution(
		uint32(parentHeader.CloseTimeResolution),
		parentHeader.GetCloseAgree(),
		targetHeader.LedgerIndex,
	)
	if uint32(targetHeader.CloseTimeResolution) != expectedResolution {
		return nil, fmt.Errorf(
			"stored replay target close time resolution: got %d, derived %d from parent",
			targetHeader.CloseTimeResolution,
			expectedResolution,
		)
	}
	targetHash := target.Hash()
	if calculated := header.CalculateHash(targetHeader); calculated != targetHash {
		return nil, fmt.Errorf(
			"stored replay target header hash mismatch: computed %x stored %x",
			calculated[:8],
			targetHash[:8],
		)
	}
	txRoot, err := target.TxMapHash()
	if err != nil {
		return nil, fmt.Errorf("stored replay target transaction map: %w", err)
	}
	if txRoot != targetHeader.TxHash {
		return nil, fmt.Errorf(
			"stored replay target transaction root mismatch: computed %x header %x",
			txRoot[:8],
			targetHeader.TxHash[:8],
		)
	}

	replay := NewReplayDelta(targetHash, 0, parent, logger)
	if account != nil {
		replay.attachProcessingMemory(account)
	}
	retainMemory := false
	defer func() {
		if !retainMemory {
			replay.releaseMemory()
		}
	}()

	// A backed walk holds at most one payload and its decode copy, plus the
	// bounded inner path. Reserve that workspace before reading cold nodes.
	if err := replay.reserveProcessingMemory(replayStoredWorkspaceBytes); err != nil {
		return nil, err
	}
	txMap, err := target.TxMapSnapshotContext(ctx)
	if err != nil {
		return nil, err
	}
	var count int
	var decodedBytes uint64
	var decodeErr error
	err = txMap.ForEachCtxReleasing(ctx, func(item *shamap.Item) bool {
		charge, ok := replayStoredEntryBytes(item.DataSize())
		if !ok || decodedBytes > ^uint64(0)-charge || count == int(^uint(0)>>1) {
			decodeErr = &ReplayMemoryError{Required: ^uint64(0)}
			return false
		}
		decodedBytes += charge
		count++
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("measure stored replay transactions: %w", err)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	if err := replay.reserveProcessingMemory(decodedBytes); err != nil {
		return nil, err
	}
	decoded := make([]DecodedTx, 0, count)
	seenIndices := make(map[uint32][32]byte, count)
	err = txMap.ForEachCtxReleasing(ctx, func(item *shamap.Item) bool {
		itemHash, leafBlob := item.Key(), item.Data()
		txBytes, metaBytes, err := tx.SplitTxWithMetaBlob(leafBlob)
		if err != nil {
			decodeErr = fmt.Errorf("stored replay tx %x: split leaf: %w", itemHash[:8], err)
			return false
		}
		if len(metaBytes) == 0 {
			decodeErr = fmt.Errorf("stored replay tx %x: missing metadata", itemHash[:8])
			return false
		}
		txIndex, ok := tx.TransactionIndexFromMetadata(metaBytes)
		if !ok {
			decodeErr = fmt.Errorf("stored replay tx %x: missing transaction index", itemHash[:8])
			return false
		}
		if previous, duplicate := seenIndices[txIndex]; duplicate {
			decodeErr = fmt.Errorf(
				"stored replay duplicate transaction index %d for %x and %x",
				txIndex,
				previous[:8],
				itemHash[:8],
			)
			return false
		}
		computedHash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), txBytes)
		if computedHash != itemHash {
			decodeErr = fmt.Errorf(
				"stored replay transaction hash mismatch: computed %x stored %x",
				computedHash[:8],
				itemHash[:8],
			)
			return false
		}

		seenIndices[txIndex] = itemHash
		decoded = append(decoded, DecodedTx{
			Index:     txIndex,
			Hash:      itemHash,
			TxBytes:   append([]byte(nil), txBytes...),
			MetaBytes: append([]byte(nil), metaBytes...),
			LeafBlob:  append([]byte(nil), leafBlob...),
		})
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("walk stored replay transactions: %w", err)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}

	sort.Slice(decoded, func(i, j int) bool { return decoded[i].Index < decoded[j].Index })
	for expected, dtx := range decoded {
		if dtx.Index != uint32(expected) {
			return nil, fmt.Errorf(
				"stored replay missing transaction index %d; next index is %d",
				expected,
				dtx.Index,
			)
		}
	}

	replay.result = target
	replay.txs = decoded
	replay.setStateLocked(StateReplayReady)
	retainMemory = true
	return replay, nil
}

// Hash returns the ledger hash being acquired.
func (r *ReplayDelta) Hash() [32]byte { return r.hash }

// PeerID returns the peer we asked for the delta. The atomic mirror lets the
// in-flight registry inspect peer ownership without taking ReplayDelta.mu.
func (r *ReplayDelta) PeerID() uint64 {
	return r.peerID.Load()
}

// Parent returns the parent ledger this acquisition is anchored on.
// Used by the consensus router to source per-ledger engine config (fees,
// amendment rules) before invoking Apply(). Guarded by r.mu because
// SetParent may rebind r.parent after acquisition.
func (r *ReplayDelta) Parent() *ledger.Ledger {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.parent
}

// SetParent rebinds the parent ledger AFTER acquisition. Refuses to
// overwrite an already-bound parent, so a misuse can't silently
// corrupt the apply-with-wrong-parent path.
func (r *ReplayDelta) SetParent(parent *ledger.Ledger) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.parent != nil && r.parent.Hash() != parent.Hash() {
		return fmt.Errorf("SetParent: parent already bound to %x, refusing to overwrite with %x",
			r.parent.Hash(), parent.Hash())
	}
	r.parent = parent
	return nil
}

// Seq returns the ledger sequence under acquisition. Derived from the
// parent ledger because the request itself only carries the hash.
// Guarded by r.mu because SetParent may rebind r.parent.
func (r *ReplayDelta) Seq() uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.parent == nil {
		return 0
	}
	return r.parent.Sequence() + 1
}

// State returns the current acquisition state.
func (r *ReplayDelta) State() State {
	return State(r.state.Load())
}

// IsComplete reports whether the acquisition has been verified and
// reconstructed.
func (r *ReplayDelta) IsComplete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.State() == StateComplete
}

// IsTimedOut reports whether the request has outlived its OUTER
// budget (replayDeltaTimeout) — the hard ceiling beyond which the
// router abandons the replay-delta path entirely and falls back to
// the legacy mtGET_LEDGER acquisition. The sub-task retry loop
// typically recovers long before this ceiling fires; it exists as a
// safety net for edge cases like the entire tried-peer set going
// silent simultaneously.
func (r *ReplayDelta) IsTimedOut() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.responseFinished() {
		return false
	}
	return r.clock.Now().Sub(r.created) > replayDeltaTimeout
}

// IsSubTaskTimedOut reports whether the current peer has held the
// request past the sub-task window without delivering a response.
// The router rotates peers on this signal, matching rippled's
// LedgerDeltaAcquire::onTimer rotation semantics
// (LedgerDeltaAcquire.cpp, driven by SUB_TASK_TIMEOUT at
// LedgerReplayer.h:49).
func (r *ReplayDelta) IsSubTaskTimedOut() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.responseFinished() {
		return false
	}
	return r.clock.Now().Sub(r.subTaskStart) > subTaskRetryInterval
}

// RetriesExhausted reports whether we've already rotated through
// subTaskRetryMax peers without a successful response. When true,
// the router stops rotating and waits for the outer budget (or
// bypasses it by calling Abandon directly).
func (r *ReplayDelta) RetriesExhausted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retryCount >= subTaskRetryMax
}

// RetryCount returns the number of peer rotations performed so far.
// Used by the router's maintenance tick and by tests to assert the
// retry loop ran as expected.
func (r *ReplayDelta) RetryCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retryCount
}

// TriedPeers returns a snapshot of peer IDs we've already asked.
// The router hands this to ReplayCapablePeersExcluding so the next
// rotation picks a fresh peer.
func (r *ReplayDelta) TriedPeers() []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]uint64, len(r.triedPeers))
	copy(out, r.triedPeers)
	return out
}

// WasTried reports whether a replay request for this acquisition was sent to
// peerID. Responses from earlier rotated peers remain legitimate while their
// requests are outstanding.
func (r *ReplayDelta) WasTried(peerID uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tried := range r.triedPeers {
		if tried == peerID {
			return true
		}
	}
	return false
}

// NoteSubTaskRetry advances the sub-task state to a new peer:
// updates peerID, resets the sub-task timer, and appends to
// triedPeers so subsequent rotations don't cycle back. Caller is
// responsible for issuing the new wire request to newPeerID.
// Matches rippled's LedgerDeltaAcquire::trigger-next-peer flow.
func (r *ReplayDelta) NoteSubTaskRetry(newPeerID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.peerID.Store(newPeerID)
	r.subTaskStart = r.clock.Now()
	r.retryCount++
	r.triedPeers = append(r.triedPeers, newPeerID)
}

// Result returns the ledger reconstructed from the verified delta. Only
// valid after IsComplete() returns true.
//
// Result is deliberately unavailable until Apply has successfully re-derived
// and verified the state map.
func (r *ReplayDelta) Result() (*ledger.Ledger, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.State() != StateComplete {
		return nil, fmt.Errorf("replay delta not complete (state=%d)", r.State())
	}
	if r.derived == nil {
		return nil, errors.New("replay delta complete without derived ledger")
	}
	return r.derived, nil
}

// OrderedTxs returns the verified transactions sorted by sfTransactionIndex
// so a consumer can re-apply them in the original execution order. The
// authenticated inputs remain available after Apply fails so the service can
// persist complete transaction and metadata evidence for diagnosis.
func (r *ReplayDelta) OrderedTxs() []DecodedTx {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.responseFinished() {
		return nil
	}
	out := make([]DecodedTx, len(r.txs))
	copy(out, r.txs)
	return out
}

// TargetHeader returns the authenticated target header, including after Apply
// has failed. A zero header is returned before GotResponse has verified a
// target. The returned value is a copy and is safe for callers to retain.
func (r *ReplayDelta) TargetHeader() header.LedgerHeader {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.result == nil {
		return header.LedgerHeader{}
	}
	return r.result.Header()
}

// TransactionMapSnapshotContext shares the verified, admission-accounted map
// with a detached worker without rebuilding a second uncharged transaction tree.
func (r *ReplayDelta) TransactionMapSnapshotContext(ctx context.Context) (*shamap.SHAMap, error) {
	r.mu.Lock()
	target := r.result
	r.mu.Unlock()
	if target == nil {
		return nil, errors.New("replay delta verified target is unavailable")
	}
	return target.TxMapSnapshotContext(ctx)
}

// Retry creates a fresh replay in StateReplayReady using the authenticated
// target and a newly supplied parent. It never mutates the failed replay or
// retries Apply itself; callers own the policy and must bound how often this
// method is used. The parent is revalidated against the target's linkage and
// the target transaction map is decoded again so the returned replay does not
// share mutable apply state with the original.
func (r *ReplayDelta) Retry(parent *ledger.Ledger) (*ReplayDelta, error) {
	return r.RetryContext(context.Background(), parent)
}

// RetryContext rebuilds a verified replay under the caller's cancellation scope.
func (r *ReplayDelta) RetryContext(ctx context.Context, parent *ledger.Ledger) (*ReplayDelta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release := r.RetainMemory()
	if release == nil {
		return nil, ErrReplayOwnership
	}
	defer release()
	if parent == nil {
		return nil, errors.New("replay delta retry parent is nil")
	}

	r.mu.Lock()
	state := r.State()
	target := r.result
	logger := r.logger
	account := r.memory
	peerID := r.PeerID()
	requestedHash := r.hash
	r.mu.Unlock()

	if state != StateReplayReady && state != StateFailed && state != StateComplete {
		return nil, fmt.Errorf("replay delta retry requires verified target (state=%d)", state)
	}
	if target == nil {
		return nil, errors.New("replay delta retry target is unavailable")
	}
	targetHash := target.Hash()
	if targetHash != requestedHash {
		return nil, fmt.Errorf("%w: retry target hash %x, requested %x",
			ErrReplayHeaderDiverged, targetHash[:8], requestedHash[:8])
	}

	retry, err := NewStoredLedgerReplayWithMemoryContext(ctx, parent, target, logger, account)
	if err != nil {
		return nil, err
	}
	// NewStoredLedgerReplay creates a fresh acquisition with a neutral peer;
	// retain the source peer only as provenance for evidence. The retry has
	// no outstanding network request and therefore no retry timer state.
	retry.peerID.Store(peerID)
	return retry, nil
}

// Err returns the verification error (nil unless state is StateFailed).
func (r *ReplayDelta) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// GotResponse verifies an inbound mtREPLAY_DELTA_RESPONSE against the
// expected ledger hash and reconstructs the tx SHAMap. Returns nil on
// success (state → StateReplayReady, OrderedTxs() populated)
// or the verification error on failure (state → StateFailed). Subsequent
// calls after a terminal state are no-ops.
func (r *ReplayDelta) GotResponse(resp *message.ReplayDeltaResponse) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.responseFinished() {
		return r.err
	}

	if err := r.reserveResponseMemory(resp); err != nil {
		return err
	}
	if err := r.verifyAndBuild(resp); err != nil {
		r.setStateLocked(StateFailed)
		r.err = err
		return err
	}
	r.setStateLocked(StateReplayReady)
	return nil
}

// verifyAndBuild runs the full rippled algorithm. Caller holds r.mu.
func (r *ReplayDelta) verifyAndBuild(resp *message.ReplayDeltaResponse) error {
	hdr, txMap, decoded, err := verifyReplayDeltaResponse(context.Background(), resp)
	if err != nil {
		return err
	}
	return r.installVerified(hdr, txMap, decoded)
}

// installVerified adopts parser output that has already authenticated the
// response header and transaction root. Caller holds r.mu. Keeping this
// separate from verifyAndBuild lets a worker transfer one verified map into
// the matching acquisition without parsing or storing it a second time.
func (r *ReplayDelta) installVerified(
	hdr *header.LedgerHeader,
	txMap *shamap.SHAMap,
	decoded []DecodedTx,
) error {
	if hdr == nil || txMap == nil {
		return ErrReplayResponseMismatch
	}

	// Cross-check the parent linkage when we have a parent. rippled
	// doesn't perform this check inside processReplayDeltaResponse, but
	// it's an essentially-free invariant for us and catches a peer
	// serving a different fork than we expected.
	if r.parent != nil {
		parentHash := r.parent.Hash()
		if hdr.ParentHash != parentHash {
			return fmt.Errorf("%w: header parent %x, expected %x", ErrReplayParentMismatch,
				hdr.ParentHash[:8], parentHash[:8])
		}
		if hdr.LedgerIndex != r.parent.Sequence()+1 {
			return fmt.Errorf("%w: header %d, expected %d", ErrReplaySequenceMismatch,
				hdr.LedgerIndex, r.parent.Sequence()+1)
		}
		parentHeader := r.parent.Header()
		applicationResolution := consensus.GetNextLedgerTimeResolution(
			uint32(parentHeader.CloseTimeResolution),
			parentHeader.GetCloseAgree(),
			hdr.LedgerIndex,
		)
		if uint32(hdr.CloseTimeResolution) != applicationResolution {
			return fmt.Errorf(
				"target close time resolution: got %d, derived %d from parent",
				hdr.CloseTimeResolution, applicationResolution,
			)
		}
	}

	// Build the result ledger. rippled does not commit a state map here
	// (the downstream LedgerReplayer re-applies the txs against the
	// parent state); we mirror that by carrying the parent's state map
	// snapshot through unchanged. A consumer that wants the verified
	// post-state can call ledger.NewOpen on the parent and apply
	// OrderedTxs(), then close — that round-trips through the normal
	// engine path and keeps Phase B free of replay-engine entanglement.
	stateMap, err := r.parentStateSnapshot()
	if err != nil {
		return newReplayFailure(err, "parent_state", "snapshot parent state: %v", err)
	}

	fees := drops.DefaultFees()
	if r.parent != nil {
		fees = r.parent.Fees()
	}
	r.result, err = ledger.NewFromHeader(*hdr, stateMap, txMap, fees)
	if err != nil {
		return fmt.Errorf("construct replay ledger: %w", err)
	}
	r.txs = decoded

	r.logger.Info("replay delta verified",
		"seq", hdr.LedgerIndex,
		"hash", hex.EncodeToString(hdr.Hash[:8]),
		"txs", len(decoded),
		"peer", r.PeerID(),
	)
	return nil
}

// installPrepared adopts a response whose parser and transaction-map
// verification ran on a worker. It transfers the response's reservation
// before performing local parent checks, so a failed local check retains the
// authenticated evidence under the acquisition until the owner abandons it.
// Caller holds r.mu.
func (r *ReplayDelta) installPrepared(prepared *PreparedReplayResponse) error {
	if prepared == nil {
		return ErrReplayResponseMismatch
	}
	if r.memoryOwners == 0 {
		return ErrReplayOwnership
	}
	if r.processingReservation != nil {
		return ErrReplayResponseConsumed
	}
	reservation, err := prepared.takeReservation()
	if err != nil {
		return err
	}
	if err := r.installVerified(&prepared.header, prepared.txMap, prepared.txs); err != nil {
		reservation.release()
		return err
	}
	r.processingReservation = reservation
	return nil
}

// VerifyReplayDeltaResponse checks a response without an acquisition to
// match it against. A non-nil error wraps ErrReplayMalformed unless the
// response reports a peer error.
func VerifyReplayDeltaResponse(resp *message.ReplayDeltaResponse) error {
	_, _, _, err := verifyReplayDeltaResponse(context.Background(), resp)
	return err
}

func malformedReplay(format string, args ...any) error {
	return fmt.Errorf("%w: %w", ErrReplayMalformed, fmt.Errorf(format, args...))
}

// verifyReplayDeltaResponse authenticates the header against the advertised
// hash and rebuilds the transaction map against the header's tx root.
func verifyReplayDeltaResponse(ctx context.Context, resp *message.ReplayDeltaResponse) (*header.LedgerHeader, *shamap.SHAMap, []DecodedTx, error) {
	hdr, err := replayResponseHeader(resp)
	if err != nil {
		return nil, nil, nil, err
	}
	txMap, decoded, err := verifyReplayTransactions(ctx, slices.Values(resp.Transactions), len(resp.Transactions), hdr.TxHash)
	return hdr, txMap, decoded, err
}

func replayResponseHeader(resp *message.ReplayDeltaResponse) (*header.LedgerHeader, error) {
	if resp == nil {
		return nil, malformedReplay("nil response")
	}
	if resp.HasError() {
		return nil, fmt.Errorf("peer signaled error: %d", resp.Error)
	}
	if len(resp.LedgerHeader) == 0 {
		return nil, malformedReplay("empty header")
	}
	advertised, ok := ToHash32(resp.LedgerHash)
	if !ok {
		return nil, malformedReplay("bad hash length: %d", len(resp.LedgerHash))
	}
	if len(resp.LedgerHeader) < header.SizeBase {
		return nil, malformedReplay("truncated header: got %d bytes, want at least %d",
			len(resp.LedgerHeader), header.SizeBase)
	}
	hdr, err := header.DeserializeHeader(resp.LedgerHeader[:header.SizeBase], false)
	if err != nil {
		return nil, malformedReplay("deserialize header: %w", err)
	}
	computed := header.CalculateHash(*hdr)
	if computed != advertised {
		return nil, malformedReplay("header hash mismatch: computed %x advertised %x",
			computed[:8], advertised[:8])
	}
	hdr.Hash = computed

	return hdr, nil
}

func verifyReplayTransactions(ctx context.Context, transactions iter.Seq[[]byte], count int, expectedRoot [32]byte) (*shamap.SHAMap, []DecodedTx, error) {
	// The leaf value is the full wire blob (VL(tx) + VL(metadata)), so the
	// leaf hash matches the sender's tx-with-meta leaves.
	txMap := shamap.New(shamap.TypeTransaction)
	decoded := make([]DecodedTx, 0, count)
	seenTxIDs := make(map[[32]byte]struct{}, count)
	seenIndexes := make(map[uint32]struct{}, count)
	i := 0
	for blob := range transactions {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		txBytes, metaBytes, err := splitTxWithMetaBlob(blob)
		if err != nil {
			return nil, nil, malformedReplay("tx %d: split blob: %w", i, err)
		}
		parsedTx, err := tx.ParseFromBinary(txBytes)
		if err != nil {
			return nil, nil, malformedReplay("tx %d: deserialize transaction: %w", i, err)
		}
		canonicalTxBytes := parsedTx.GetRawBytes()
		if len(canonicalTxBytes) == 0 {
			return nil, nil, malformedReplay("tx %d: canonical transaction is empty", i)
		}
		txID := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), canonicalTxBytes)
		if _, exists := seenTxIDs[txID]; exists {
			return nil, nil, malformedReplay("tx %d: duplicate transaction %x", i, txID[:8])
		}
		seenTxIDs[txID] = struct{}{}
		txIndex, err := extractTransactionIndex(metaBytes)
		if err != nil {
			return nil, nil, malformedReplay("tx %d: extract index: %w", i, err)
		}
		leaf := append([]byte(nil), blob...)
		if err := txMap.PutWithNodeType(txID, leaf, shamap.NodeTypeTransactionWithMeta); err != nil {
			return nil, nil, malformedReplay("tx %d: insert into tx map: %w", i, err)
		}
		if _, seen := seenIndexes[txIndex]; !seen {
			seenIndexes[txIndex] = struct{}{}
			decoded = append(decoded, DecodedTx{
				Index:     txIndex,
				Hash:      txID,
				TxBytes:   canonicalTxBytes,
				MetaBytes: metaBytes,
				LeafBlob:  leaf,
			})
		}
		i++
	}

	if err := txMap.SetImmutable(); err != nil {
		return nil, nil, fmt.Errorf("freeze tx map: %w", err)
	}
	rootHash, err := txMap.Hash()
	if err != nil {
		return nil, nil, fmt.Errorf("compute tx map root: %w", err)
	}
	if rootHash != expectedRoot {
		return nil, nil, malformedReplay("tx map root mismatch: computed %x header %x",
			rootHash[:8], expectedRoot[:8])
	}
	sort.Slice(decoded, func(i, j int) bool { return decoded[i].Index < decoded[j].Index })
	return txMap, decoded, nil
}

// Apply re-derives the new ledger by replaying every orderedTx through the
// engine against a mutable copy of the parent's state, then verifies the
// resulting state-map and tx-map roots match the target header.
//
// Mirrors rippled's BuildLedger.cpp::buildLedger (replay variant): build a
// child of parent at header.closeTime, apply each tx in TransactionIndex
// order (naturally assigned by the engine), commit, verify both roots.
//
// Returns the fully-derived ledger on success, or an error with a clear
// divergence marker on failure. Only call after GotResponse succeeds; errors here
// mean either the peer lied or our engine diverges from rippled.
//
// The supplied EngineConfig provides shared (non-per-ledger) settings
// (BaseFee, ReserveBase, NetworkID, Logger, etc.). Per-ledger fields
// — LedgerSequence, ParentCloseTime, ParentHash, and application close time —
// are overridden here from the verified target header / parent. A nil Rules
// value inherits the verified parent's rule set.
//
// Reference:
//   - rippled/src/xrpld/app/ledger/detail/BuildLedger.cpp:225-248
//   - rippled/src/xrpld/app/ledger/detail/BuildLedger.cpp:38-86
func (r *ReplayDelta) Apply(engineCfg tx.EngineConfig) (derived *ledger.Ledger, err error) {
	return r.ApplyContext(context.Background(), engineCfg)
}

// ApplyContext discards a canceled private replay without marking it failed,
// allowing a later caller to retry.
func (r *ReplayDelta) ApplyContext(ctx context.Context, engineCfg tx.EngineConfig) (derived *ledger.Ledger, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if r.State() == StateComplete {
		if r.derived == nil {
			return nil, errors.New("replay delta complete without derived ledger")
		}
		return r.derived, nil
	}
	if r.State() != StateReplayReady {
		return nil, fmt.Errorf("Apply called before response verified (state=%d)", r.State())
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			derived = nil
			err = newReplayFailure(ErrReplayApplyPanic, "apply_panic",
				"recovered panic while applying replay delta: %v", recovered)
		}
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			r.setStateLocked(StateFailed)
			r.err = err
		}
	}()
	if r.parent == nil {
		return nil, errors.New("cannot apply replay delta without parent ledger")
	}
	if r.result == nil {
		return nil, errors.New("verified result missing — replay delta state corrupt")
	}

	// The header verified by GotResponse is the one carried in r.result.
	// Use it as the source of truth for per-ledger fields the engine
	// needs — close time, sequence, drops baseline, target hashes.
	hdr := r.result.Header()

	// Build a mutable child through the parent constructor so its verified
	// amendment rules and inherited fee schedule are retained without a second
	// amendment-state read before execution.
	child, err := ledger.NewOpenForBuildContext(ctx, r.parent, hdr.CloseTime)
	if err != nil {
		return nil, newReplayFailure(err, "parent_state", "construct replay ledger: %v", err)
	}
	if child.Sequence() != hdr.LedgerIndex {
		return nil, fmt.Errorf(
			"target ledger sequence: got %d, derived %d from parent",
			hdr.LedgerIndex, child.Sequence(),
		)
	}
	if child.CloseTimeResolution() != uint32(hdr.CloseTimeResolution) {
		return nil, fmt.Errorf(
			"target close time resolution: got %d, derived %d from parent",
			hdr.CloseTimeResolution, child.CloseTimeResolution(),
		)
	}

	// Override per-ledger config fields from the verified header /
	// parent. The caller's EngineConfig keeps fees, network ID, logger,
	// etc.; we only stamp the values that depend on which ledger we're
	// replaying. ApplyFlags = TapNONE matches rippled's
	// `retryAssured=false` for the replay path: replay is deterministic,
	// any terRETRY indicates divergence.
	engineCfg.LedgerSequence = hdr.LedgerIndex
	engineCfg.ParentCloseTime = parentCloseTimeRippleEpoch(r.parent)
	engineCfg.ApplicationCloseTime = protocol.ToRippleTime(child.CloseTime())
	engineCfg.ApplicationCloseTimeSet = true
	engineCfg.ParentHash = r.parent.Hash()
	engineCfg.ApplyFlags = tx.TapNONE
	engineCfg.OpenLedger = false
	engineCfg.ViewOpen = false
	engineCfg.EnforceLoadFee = false
	if engineCfg.Rules == nil {
		engineCfg.Rules = r.parent.Rules()
	}

	engine := txengine.NewEngine(child, engineCfg)

	// R6b.1: on a flag ledger, apply pending ValidatorToDisable /
	// ValidatorToReEnable transitions BEFORE applying any txs. Without this,
	// every flag ledger's replay-delta produces a wrong AccountHash and falls
	// back to legacy catchup.
	if protocol.IsFlagLedger(child.Sequence()) {
		if err := child.UpdateNegativeUNL(); err != nil {
			return nil, fmt.Errorf("flag-ledger updateNegativeUNL: %w", err)
		}
	}

	// Replay each tx in TransactionIndex order. The engine assigns
	// metadata.TransactionIndex internally from its txCount counter,
	// matching rippled's OpenView::txCount() behavior — so we don't
	// need to feed an index per tx.
	var expectedBatchInners []tx.AppliedInnerTransaction
	for _, dtx := range r.txs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		txn, parseErr := tx.ParseFromBinary(dtx.TxBytes)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: tx %x: %w", ErrReplayTxParse, dtx.Hash[:8], parseErr)
		}
		txn.SetRawBytes(dtx.TxBytes)
		isBatchInner := txn.GetCommon().GetFlags()&tx.TfInnerBatchTxn != 0
		if isBatchInner {
			if len(expectedBatchInners) == 0 {
				failure := newReplayFailure(ErrReplayTxDiverged, "batch_inner_result",
					"unexpected batch inner transaction")
				failure.TxIndex = dtx.Index
				failure.TxHash = dtx.Hash
				return nil, failure
			}
			expected := expectedBatchInners[0]
			expectedHash, hashErr := tx.ComputeTransactionHash(expected.Transaction)
			if hashErr != nil || expectedHash != dtx.Hash || expected.Metadata == nil ||
				expected.Metadata.TransactionIndex != dtx.Index {
				failure := newReplayFailure(ErrReplayTxDiverged, "batch_inner_result",
					"batch inner transaction does not match outer execution")
				failure.TxIndex = dtx.Index
				failure.TxHash = dtx.Hash
				if expected.Metadata != nil {
					failure.ExpectedResult = expected.Metadata.TransactionResult.String()
				}
				return nil, failure
			}
			expectedMeta, metaErr := tx.SerializeMetadata(expected.Metadata)
			if metaErr != nil {
				failure := newReplayFailure(ErrReplayMetadataDiverged, "batch_inner_metadata",
					"serialize engine-generated batch inner metadata: %v", metaErr)
				failure.TxIndex = dtx.Index
				failure.TxHash = dtx.Hash
				failure.ExpectedMetadata = append([]byte(nil), dtx.MetaBytes...)
				failure.ActualMetadata = append([]byte(nil), expectedMeta...)
				return nil, failure
			}
			if !bytes.Equal(expectedMeta, dtx.MetaBytes) {
				failure := newReplayFailure(ErrReplayMetadataDiverged, "batch_inner_metadata",
					"batch inner metadata bytes differ from authenticated peer metadata")
				failure.TxIndex = dtx.Index
				failure.TxHash = dtx.Hash
				failure.ExpectedMetadata = append([]byte(nil), dtx.MetaBytes...)
				failure.ActualMetadata = append([]byte(nil), expectedMeta...)
				failure.ExpectedResult = transactionResultFromMetadata(dtx.MetaBytes)
				failure.ActualResult = expected.Metadata.TransactionResult.String()
				return nil, failure
			}
			if err := child.AddTransactionWithMeta(dtx.Hash, dtx.LeafBlob); err != nil {
				return nil, fmt.Errorf("%w: tx %x: %w", ErrReplayLeafInstall, dtx.Hash[:8], err)
			}
			expectedBatchInners = expectedBatchInners[1:]
			continue
		}
		if len(expectedBatchInners) != 0 {
			return nil, fmt.Errorf("%w: batch inner transactions missing before tx %x", ErrReplayTxDiverged, dtx.Hash[:8])
		}

		var result tx.ApplyResult
		if txn.TxType().IsPseudoTransaction() {
			result = engine.ApplyPseudoWithContext(ctx, txn)
		} else {
			result = engine.ApplyWithContext(ctx, txn)
			result = engine.ApplyBatchInnerTransactions(ctx, txn, result)
		}

		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// D5 — install the peer-supplied leaf only on applied==true
		// (tes / tec), matching rippled's Transactor.cpp:1108 +
		// 1215-1267 + BuildLedger.cpp:246. Anything else (ter / tef /
		// tem / tel) means the engine DROPPED the tx from the view;
		// rippled never rawTxInsert's such txs, so neither do we. If
		// the peer's canonical ledger contains that tx, AccountHash
		// will diverge at the post-Close check — but we fail here
		// instead, so the error message points at the actual engine
		// disagreement rather than a downstream hash symptom.
		//
		// Historical note: the pre-D5 switch (R5.11 + R6.4) tried to
		// paper over engine disagreements by installing the peer leaf
		// anyway and letting the AccountHash safety net catch genuine
		// divergence. The reasoning was that small preflight differences
		// were producing false-positive legacy-catchup fallbacks. That
		// trade-off was wrong — if the engine disagrees on whether a
		// tx applies, the state the peer claims we should reach is
		// unreachable from our engine regardless, so preserving the
		// leaf bought nothing and obscured the real divergence.
		if !result.Result.IsApplied() {
			cause := ErrReplayTxDiverged
			if result.Cause != nil {
				cause = errors.Join(cause, result.Cause)
			}
			failure := newReplayFailure(cause, "transaction_result",
				"engine returned a non-applied result; rippled only embeds tes/tec transactions")
			failure.TxIndex = dtx.Index
			failure.TxHash = dtx.Hash
			failure.ExpectedResult = transactionResultFromMetadata(dtx.MetaBytes)
			failure.ActualResult = result.Result.String()
			return nil, failure
		}
		engineMeta, metaErr := tx.SerializeMetadata(result.Metadata)
		if metaErr != nil {
			failure := newReplayFailure(ErrReplayMetadataDiverged, "transaction_metadata",
				"serialize engine-generated transaction metadata: %v", metaErr)
			failure.TxIndex = dtx.Index
			failure.TxHash = dtx.Hash
			failure.ExpectedMetadata = append([]byte(nil), dtx.MetaBytes...)
			return nil, failure
		}
		if !bytes.Equal(engineMeta, dtx.MetaBytes) {
			failure := newReplayFailure(ErrReplayMetadataDiverged, "transaction_metadata",
				"transaction metadata bytes differ from authenticated peer metadata")
			failure.TxIndex = dtx.Index
			failure.TxHash = dtx.Hash
			failure.ExpectedMetadata = append([]byte(nil), dtx.MetaBytes...)
			failure.ActualMetadata = append([]byte(nil), engineMeta...)
			failure.ExpectedResult = transactionResultFromMetadata(dtx.MetaBytes)
			if result.Metadata != nil {
				failure.ActualResult = result.Metadata.TransactionResult.String()
			}
			return nil, failure
		}
		expectedBatchInners = append(expectedBatchInners, result.AppliedInnerTransactions...)
		// Applied path (tes / tec): anchor the verified peer leaf so the
		// rebuilt TxHash matches header.TxHash byte-for-byte. Using our
		// locally-generated metadata would diverge even when the
		// AffectedNodes are semantically equivalent.
		if err := child.AddTransactionWithMeta(dtx.Hash, dtx.LeafBlob); err != nil {
			return nil, fmt.Errorf("%w: tx %x: %w", ErrReplayLeafInstall, dtx.Hash[:8], err)
		}
	}
	if len(expectedBatchInners) != 0 {
		return nil, fmt.Errorf("%w: replay ended before all batch inner transactions", ErrReplayTxDiverged)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Close the ledger. This freezes both maps, computes AccountHash and
	// TxHash from their roots, deducts dropsDestroyed from totalCoins,
	// updates the LedgerHashes skip list, and computes the final hash.
	// Mirrors rippled's buildLedgerImpl :60-66 sequence
	// (accum.apply / updateSkipList / flushDirty / setAccepted).
	if err := child.Close(hdr.CloseTime, hdr.CloseFlags); err != nil {
		return nil, fmt.Errorf("close replayed ledger: %w", err)
	}

	// Verify the rebuilt tx-map root. This should be impossible to fail
	// after GotResponse succeeded (we re-installed the same verified
	// leaves), but checking guards against silent leaf-blob corruption.
	gotTxRoot, err := child.TxMapHash()
	if err != nil {
		return nil, fmt.Errorf("compute replayed tx map hash: %w", err)
	}
	if gotTxRoot != hdr.TxHash {
		failure := newReplayFailure(ErrReplayHeaderDiverged, "transaction_root",
			"transaction map root mismatch after replay: computed %x header %x",
			gotTxRoot[:8], hdr.TxHash[:8])
		failure.ExpectedRoot = hdr.TxHash
		failure.ActualRoot = gotTxRoot
		return nil, failure
	}

	// The critical correctness check: replayed state-map root must equal
	// the target header's AccountHash. Any divergence here means our
	// engine produced different state from rippled's — feeding such a
	// ledger into consensus would split us off the network.
	gotStateRoot, err := child.StateMapHash()
	if err != nil {
		return nil, fmt.Errorf("compute replayed state map hash: %w", err)
	}
	if gotStateRoot != hdr.AccountHash {
		failure := newReplayFailure(ErrReplayStateDiverged, "state_root",
			"state map root mismatch: expected %x got %x — engine diverges from rippled (seq=%d hash=%x)",
			hdr.AccountHash[:8], gotStateRoot[:8], hdr.LedgerIndex, hdr.Hash[:8])
		failure.ExpectedRoot = hdr.AccountHash
		failure.ActualRoot = gotStateRoot
		return nil, failure
	}

	// Sanity check: the canonical hash Close() computed from our maps
	// must match the verified header hash. If the two hashes match on
	// roots + the parent linkage, this is guaranteed by construction —
	// but we double-check rather than silently emitting a different hash
	// to downstream consumers.
	if child.Hash() != hdr.Hash {
		actualHash := child.Hash()
		failure := newReplayFailure(ErrReplayHeaderDiverged, "ledger_hash",
			"ledger hash mismatch after close: got %x expected %x",
			actualHash, hdr.Hash)
		failure.ExpectedHash = hdr.Hash
		failure.ActualHash = actualHash
		return nil, failure
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.logger.Info("replay delta applied",
		"seq", hdr.LedgerIndex,
		"hash", hex.EncodeToString(hdr.Hash[:8]),
		"txs", len(r.txs),
	)

	// Cache the derived ledger so subsequent Result() calls return it
	// instead of the pre-apply (stale state) ledger. Eliminates the
	// footgun where a caller forgets to use Apply's return value.
	r.derived = child
	r.setStateLocked(StateComplete)
	r.err = nil
	return child, nil
}

// parentCloseTimeRippleEpoch returns the parent ledger's close time as
// Ripple-epoch seconds (rippled's NetClock::time_point format). Mirrors
// the tx.EngineConfig.ParentCloseTime contract used elsewhere in the
// engine. The Ripple epoch is 2000-01-01 UTC.
func parentCloseTimeRippleEpoch(parent *ledger.Ledger) uint32 {
	return protocol.ToRippleTime(parent.CloseTime())
}

// parentStateSnapshot returns an immutable snapshot of the parent state
// map, or an empty state map if there is no parent (test scenarios).
func (r *ReplayDelta) parentStateSnapshot() (*shamap.SHAMap, error) {
	if r.parent == nil {
		return shamap.New(shamap.TypeState), nil
	}
	snap, err := r.parent.StateMapSnapshot()
	if err != nil {
		return nil, err
	}
	if err := snap.SetImmutable(); err != nil {
		return nil, err
	}
	return snap, nil
}

// ToHash32 returns h as [32]byte iff len(h) == 32. The bool return
// distinguishes a wrong-length input from an all-zero hash.
func ToHash32(h []byte) ([32]byte, bool) {
	var out [32]byte
	if len(h) != len(out) {
		return out, false
	}
	copy(out[:], h)
	return out, true
}

// splitTxWithMetaBlob extracts (txBytes, metaBytes) from a SHAMapItem
// wire blob using the XRPL VL framing. Mirrors rippled's
// processReplayDeltaResponse :253-257 where two `getSlice(getVLDataLength())`
// reads peel the tx and metadata in turn.
func splitTxWithMetaBlob(blob []byte) (txBytes, metaBytes []byte, err error) {
	if len(blob) == 0 {
		return nil, nil, errors.New("empty blob")
	}
	parser := serdes.NewBinaryParser(blob, nil)

	txLen, err := parser.ReadVariableLength()
	if err != nil {
		return nil, nil, fmt.Errorf("read tx VL: %w", err)
	}
	txBytes, err = parser.ReadBytes(txLen)
	if err != nil {
		return nil, nil, fmt.Errorf("read tx bytes: %w", err)
	}
	if !parser.HasMore() {
		return nil, nil, errors.New("missing metadata VL")
	}
	metaLen, err := parser.ReadVariableLength()
	if err != nil {
		return nil, nil, fmt.Errorf("read meta VL: %w", err)
	}
	metaBytes, err = parser.ReadBytes(metaLen)
	if err != nil {
		return nil, nil, fmt.Errorf("read meta bytes: %w", err)
	}
	return txBytes, metaBytes, nil
}

func extractTransactionIndex(metaBytes []byte) (uint32, error) {
	fields, err := binarycodec.DecodeMetadata(metaBytes)
	if err != nil {
		return 0, err
	}
	index, ok := fields["TransactionIndex"].(uint32)
	if !ok {
		return 0, errors.New("metadata missing or invalid TransactionIndex")
	}
	return index, nil
}
