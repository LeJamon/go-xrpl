package inbound

import (
	"strconv"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
)

// reacquireInterval bounds how long a failed acquisition is remembered, so
// fetch_info reports a recently-failed ledger before letting it expire.
// Mirrors rippled's kReacquireInterval expiry on InboundLedgers::mRecentFailures.
const reacquireInterval = 5 * time.Minute

const terminalRetention = time.Minute

const defaultTrackerSweepInterval = time.Minute

// Tracker aggregates the in-flight classic ledger acquisitions and a short
// history of recent failures, producing the JSON snapshot served by the
// fetch_info RPC. It is the go-xrpl analogue of rippled's InboundLedgers:
// the router registers each legacy acquisition via Track, and Tracker reads
// the acquisitions' own mutex-guarded state to build the snapshot — so it is
// safe to query from an RPC goroutine while the router drives acquisition
// from its own goroutine.
//
// Only the classic header + state + transaction acquisitions are tracked here;
// the replay delta / skip-list paths map to rippled's separate LedgerReplayer,
// which fetch_info does not cover.
type Tracker struct {
	mu        sync.Mutex
	active    map[[32]byte]*Ledger
	terminal  map[[32]byte]terminalRecord
	failures  map[[32]byte]failureRecord
	clock     Clock
	interval  time.Duration
	nextSweep time.Time
	stopped   bool
}

type failureRecord struct {
	seq uint32
	at  time.Time
}

type terminalRecord struct {
	snap Snapshot
	at   time.Time
}

// NewTrackerWithClock returns an empty Tracker driven by clock. A nil clock
// uses SystemClock.
func NewTrackerWithClock(clock Clock) *Tracker {
	return NewTrackerWithClockAndSweepInterval(clock, defaultTrackerSweepInterval)
}

func NewTrackerWithClockAndSweepInterval(clock Clock, interval time.Duration) *Tracker {
	if clock == nil {
		clock = SystemClock
	}
	if interval <= 0 {
		interval = defaultTrackerSweepInterval
	}
	now := clock.Now()
	return &Tracker{
		active:    make(map[[32]byte]*Ledger),
		terminal:  make(map[[32]byte]terminalRecord),
		failures:  make(map[[32]byte]failureRecord),
		clock:     clock,
		interval:  interval,
		nextSweep: now.Add(interval),
	}
}

// Track registers an acquisition. The owner must finalize it with Remove.
func (t *Tracker) Track(l *Ledger) {
	if t == nil || l == nil {
		return
	}
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	t.active[l.Hash()] = l
	t.mu.Unlock()
}

// Find returns the in-flight acquisition for hash, or nil. Completed/failed
// acquisitions (already finalized via Remove, or not yet swept) are not
// returned, so callers route inbound data only to live acquisitions. Mirrors
// rippled InboundLedgers::find.
func (t *Tracker) Find(hash [32]byte) *Ledger {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[hash]
}

// GetOrCreate returns the existing in-flight acquisition for hash, or registers
// a new one produced by factory (which must not block — peer I/O belongs to the
// caller, issued only when created is true). Mirrors rippled
// InboundLedgers::acquire's findCreate step. factory returning nil yields
// (nil,false). Call GetOrCreateWithSequence when the caller has a sequence
// learned after a hash-only acquisition may already be active.
func (t *Tracker) GetOrCreate(hash [32]byte, factory func() *Ledger) (l *Ledger, created bool) {
	return t.getOrCreate(hash, 0, factory)
}

// GetOrCreateWithSequence is GetOrCreate with the sequence supplied by the
// caller. An existing hash-only acquisition adopts the sequence before its
// snapshot is returned, matching rippled's InboundLedgers::acquire join path.
func (t *Tracker) GetOrCreateWithSequence(hash [32]byte, seq uint32, factory func() *Ledger) (l *Ledger, created bool) {
	return t.getOrCreate(hash, seq, factory)
}

func (t *Tracker) getOrCreate(hash [32]byte, seq uint32, factory func() *Ledger) (l *Ledger, created bool) {
	if t == nil {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.getOrCreateLocked(hash, seq, factory)
}

func (t *Tracker) getOrCreateLocked(hash [32]byte, seq uint32, factory func() *Ledger) (l *Ledger, created bool) {
	if t.stopped {
		return nil, false
	}
	if existing := t.active[hash]; existing != nil {
		existing.updateSequence(seq)
		return existing, false
	}
	l = factory()
	if l == nil {
		return nil, false
	}
	t.active[hash] = l
	return l, true
}

// Request joins a live acquisition or reports its retained failure. Only the
// creator starts peer I/O, after releasing the registry lock.
func (t *Tracker) Request(hash [32]byte, seq uint32, factory func() *Ledger, start func(*Ledger)) (map[string]any, bool) {
	if t == nil {
		return nil, false
	}
	t.mu.Lock()
	if rec, ok := t.terminal[hash]; ok && rec.snap.Failed && t.active[hash] == nil {
		t.mu.Unlock()
		return LedgerRequestJSON(rec.snap), true
	}
	l, created := t.getOrCreateLocked(hash, seq, factory)
	t.mu.Unlock()
	if l == nil {
		return nil, false
	}
	if created && start != nil {
		start(l)
	}
	return LedgerRequestJSON(l.Snapshot()), true
}

// Remove finalizes an in-flight acquisition, retains its terminal snapshot for
// fetch_info, and drops it from the in-flight set. Failed acquisitions also
// leave a longer-lived recent-failure marker. Idempotent — a no-op if the hash
// is not currently active.
func (t *Tracker) Remove(hash [32]byte, complete bool) {
	if t == nil {
		return
	}
	l := t.Find(hash)
	if l == nil {
		return
	}
	t.RemoveExpectedWithSnapshot(l, l.Snapshot(), complete)
}

// RemoveWithSnapshot finalizes an acquisition with a snapshot prepared by the
// acquisition worker, avoiding a missing-node diagnostic walk on the Router.
func (t *Tracker) RemoveWithSnapshot(hash [32]byte, snap Snapshot, complete bool) {
	if t == nil {
		return
	}
	l := t.Find(hash)
	if l == nil {
		return
	}
	t.RemoveExpectedWithSnapshot(l, snap, complete)
}

// RemoveExpectedWithSnapshot finalizes ledger only if it is still the active
// acquisition for its hash. This makes worker-result retirement atomic with
// the identity check.
func (t *Tracker) RemoveExpectedWithSnapshot(l *Ledger, snap Snapshot, complete bool) bool {
	if t == nil || l == nil {
		return false
	}
	hash := l.Hash()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[hash] != l {
		return false
	}
	now := t.clock.Now()
	t.sweepIfDueLocked(now)
	t.removeLocked(hash, snap, complete, now)
	return true
}

// DiscardExpected removes a locally-aborted acquisition without recording a
// network failure or completion. Successfully persisted partial nodes remain
// reusable by the next acquisition.
func (t *Tracker) DiscardExpected(l *Ledger) bool {
	if t == nil || l == nil {
		return false
	}
	hash := l.Hash()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[hash] != l {
		return false
	}
	delete(t.active, hash)
	return true
}

func (t *Tracker) removeLocked(hash [32]byte, snap Snapshot, complete bool, now time.Time) {
	if complete {
		// The caller's verdict is authoritative — stamp the terminal flag so
		// the retained snapshot renders complete:true regardless of any race
		// on the acquisition's own state read (symmetric with the failure
		// branch below).
		snap.Complete = true
		snap.Failed = false
		delete(t.failures, hash)
	} else {
		snap.Failed = true
		snap.Complete = false
		t.failures[hash] = failureRecord{seq: snap.Seq, at: now}
	}
	t.terminal[hash] = terminalRecord{snap: snap, at: now}
	delete(t.active, hash)
}

// CountReason returns how many in-flight acquisitions carry the given reason.
// The router uses it to bound concurrent consensus-driven catch-up
// acquisitions (ReasonConsensus) so a stream of gossiped tips can't fan out
// into one acquisition per event.
func (t *Tracker) CountReason(reason Reason) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, l := range t.active {
		if l.Reason() == reason {
			n++
		}
	}
	return n
}

// Active returns every in-flight acquisition currently tracked. The router
// iterates these to attempt local completion from the fetch-pack cache
// (Ledger.CheckLocal), mirroring rippled's InboundLedgers::gotFetchPack which
// calls checkLocal on each live acquisition (InboundLedgers.cpp:359-380).
func (t *Tracker) Active() []*Ledger {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*Ledger, 0, len(t.active))
	for _, l := range t.active {
		out = append(out, l)
	}
	return out
}

// Clear resets the in-flight set and retained terminal history, returning the
// removed acquisitions for owner-side resource retirement.
func (t *Tracker) Clear() []*Ledger {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	active := t.clearLocked()
	t.mu.Unlock()
	return active
}

// Stop terminally drains the tracker and rejects later admissions. A stopped
// tracker belongs to a stopped Router and is not reusable.
func (t *Tracker) Stop() []*Ledger {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.stopped = true
	active := t.clearLocked()
	t.mu.Unlock()
	return active
}

func (t *Tracker) clearLocked() []*Ledger {
	active := make([]*Ledger, 0, len(t.active))
	for _, l := range t.active {
		active = append(active, l)
	}
	t.active = make(map[[32]byte]*Ledger)
	t.terminal = make(map[[32]byte]terminalRecord)
	t.failures = make(map[[32]byte]failureRecord)
	return active
}

func (t *Tracker) Sweep() {
	if t == nil {
		return
	}
	t.mu.Lock()
	now := t.clock.Now()
	t.sweepIfDueLocked(now)
	t.mu.Unlock()
}

func (t *Tracker) sweepIfDueLocked(now time.Time) {
	if t.stopped || now.Before(t.nextSweep) {
		return
	}
	t.nextSweep = now.Add(t.interval)
	for hash, rec := range t.terminal {
		if rec.at.Add(terminalRetention).Before(now) {
			delete(t.terminal, hash)
		}
	}
	for hash, rec := range t.failures {
		if !rec.at.Add(reacquireInterval).After(now) {
			delete(t.failures, hash)
		}
	}
}

// Info returns the diagnostic snapshot keyed by ledger sequence (decimal, when
// seq > 1) or hash, mirroring rippled InboundLedgers::getInfo. In-flight entries
// report have_header/have_state/have_transactions/peers and the latest cached
// needed_*_hashes after an outstanding tree has been scanned; completed entries
// report complete:true until their retention window elapses; recent failures
// report failed:true after the richer terminal snapshot expires.
// Terminal lifecycle belongs to the acquisition owner; Info only reads each
// acquisition's cached worker frontier and retained terminal records.
func (t *Tracker) Info() map[string]any {
	return t.info(AcquisitionJSON)
}

// RPCInfo uses the same progress fields as ledger_request for each fetch.
func (t *Tracker) RPCInfo() map[string]any {
	return t.info(LedgerRequestJSON)
}

func (t *Tracker) info(render func(Snapshot) map[string]any) map[string]any {
	if t == nil {
		return map[string]any{}
	}

	t.mu.Lock()
	active := make(map[[32]byte]*Ledger, len(t.active))
	for hash, l := range t.active {
		active[hash] = l
	}
	ret := make(map[string]any)
	for hash, rec := range t.failures {
		ret[acquisitionKey(rec.seq, hash)] = map[string]any{"failed": true}
	}

	for hash, rec := range t.terminal {
		ret[acquisitionKey(rec.snap.Seq, hash)] = render(rec.snap)
	}
	t.mu.Unlock()

	for hash, l := range active {
		snap := l.Snapshot()
		ret[acquisitionKey(snap.Seq, hash)] = render(snap)
	}

	return ret
}

// acquisitionKey mirrors rippled's getInfo keying: by sequence number when it
// is a real (post-genesis) sequence, otherwise by hash.
func acquisitionKey(seq uint32, hash [32]byte) string {
	if seq > 1 {
		return strconv.FormatUint(uint64(seq), 10)
	}
	return protocol.Hash256Hex(hash)
}

// LedgerRequestJSON returns only the public progress fields for ledger_request.
func LedgerRequestJSON(snap Snapshot) map[string]any {
	if snap.NeededState == nil {
		snap.NeededState = snap.initialState
	}
	if snap.NeededTx == nil {
		snap.NeededTx = snap.initialTx
	}
	entry := map[string]any{
		"hash":        protocol.Hash256Hex(snap.Hash),
		"have_header": snap.HaveHeader,
		"timeouts":    snap.Timeouts,
	}
	addAcquisitionStatus(entry, snap, true)
	return entry
}

// AcquisitionJSON includes local worker and memory diagnostics.
func AcquisitionJSON(snap Snapshot) map[string]any {
	entry := map[string]any{
		"hash":                           protocol.Hash256Hex(snap.Hash),
		"have_header":                    snap.HaveHeader,
		"request_peers":                  snap.RequestPeers,
		"state_received_total":           snap.StateReceived,
		"state_useful_total":             snap.StateUseful,
		"state_cache_useful_total":       snap.StateCacheUseful,
		"tx_cache_useful_total":          snap.TxCacheUseful,
		"by_hash_mode":                   snap.ByHashMode,
		"outstanding_nodes":              snap.OutstandingNodes,
		"consecutive_timeouts":           snap.ConsecutiveTimeouts,
		"tx_received_total":              snap.TxReceived,
		"tx_useful_total":                snap.TxUseful,
		"state_equal_subtrees_skipped":   snap.StateEqualSubtreesSkipped,
		"state_nodes_descended":          snap.StateNodesDescended,
		"state_durable_reads":            snap.StateDurableReads,
		"state_missing_discovered":       snap.StateMissingDiscovered,
		"state_verified_base_fallbacks":  snap.StateVerifiedBaseFallbacks,
		"acquisition_memory_limit":       snap.AcquisitionMemory.Limit,
		"acquisition_cursor_limit":       snap.AcquisitionMemory.Limit / 4,
		"acquisition_reply_reserve":      snap.AcquisitionMemory.Limit / 8 * 3,
		"acquisition_memory_used":        snap.AcquisitionMemory.Used,
		"acquisition_memory_peak":        snap.AcquisitionMemory.Peak,
		"acquisition_cursor_bytes":       snap.AcquisitionMemory.CursorUsed,
		"acquisition_cursor_peak_bytes":  snap.AcquisitionMemory.CursorPeak,
		"acquisition_memory_wait":        snap.MemoryWaiting,
		"acquisition_memory_checkpoints": snap.MemoryCheckpoints,
		"state_cursor":                   cursorMemoryJSON(snap.StateWalk),
		"tx_cursor":                      cursorMemoryJSON(snap.TxWalk),
		// Live no-progress retry count, mirroring InboundLedger::getJson's
		// timeouts_ now that the acquisition runs a timer-driven retry loop.
		"timeouts": snap.Timeouts,
	}
	if !snap.LastUsefulProgress.IsZero() {
		entry["last_useful_progress"] = snap.LastUsefulProgress.UTC().Format(time.RFC3339Nano)
	}
	addAcquisitionStatus(entry, snap, false)
	return entry
}

func addAcquisitionStatus(entry map[string]any, snap Snapshot, includeUnscanned bool) {
	switch {
	case snap.Complete:
		entry["complete"] = true
	case snap.Failed:
		entry["failed"] = true
	default:
		// peers appears only while in flight, matching rippled's
		// !complete_ && !failed_ gate: the broadened source-peer set size.
		entry["peers"] = snap.Peers
	}
	if snap.HaveHeader {
		entry["have_state"] = snap.HaveState
		entry["have_transactions"] = snap.HaveTransactions
		if !snap.HaveState && (includeUnscanned || snap.NeededState != nil) {
			entry["needed_state_hashes"] = hashList(snap.NeededState)
		}
		if !snap.HaveTransactions && (includeUnscanned || snap.NeededTx != nil) {
			entry["needed_transaction_hashes"] = hashList(snap.NeededTx)
		}
	}
}

func cursorMemoryJSON(stats shamap.BackedWalkStats) map[string]any {
	return map[string]any{
		"blocked_items":             stats.BlockedItems,
		"blocked_capacity":          stats.BlockedCapacity,
		"active_frames":             stats.ActiveFrames,
		"active_capacity":           stats.ActiveCapacity,
		"proof_entries":             stats.ProofEntries,
		"proof_capacity":            stats.ProofCapacity,
		"bytes":                     stats.CursorBytes,
		"peak_bytes":                stats.CursorPeakBytes,
		"loaded_nodes_charged":      stats.RetainedNodes,
		"loaded_bytes_charged":      stats.RetainedBytes,
		"loaded_peak_bytes_charged": stats.RetainedPeakBytes,
	}
}

func hashList(hs [][32]byte) []any {
	out := make([]any, 0, len(hs))
	for _, h := range hs {
		out = append(out, protocol.Hash256Hex(h))
	}
	return out
}
