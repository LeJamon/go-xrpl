package adaptor

import "sync"

// Bound local history inspection per maintenance tick. State acquisition itself
// uses the existing resumable 2,048-visit budget and one history acquisition.
const historySkipBudget = 16

// historyPolicy configures backfill of ledgers below the validated tip.
// Disabling history never disables consensus/replay acquisition, persistence,
// or serving retained data.
type historyPolicy struct {
	backfill     bool
	depth        uint32
	onlineDelete bool
}

func (p historyPolicy) enabled() bool {
	return p.backfill && p.depth != 0
}

func historyWindowMinimum(tip, depth uint32) uint32 {
	if depth == 0 || tip <= depth {
		return 1
	}
	return tip - depth
}

// historyBackfill is the cursor of the serial backward walk over ledgers
// skipped by a jump (rippled fetchForHistory). The coordinator reads the
// cursor, does the ledger work unlocked, and commits only while the cursor is
// unchanged. mu is never nested with another coordinator lock.
type historyBackfill struct {
	policy historyPolicy

	mu     sync.Mutex
	cursor historyCursor
}

// historyCursor is the next ledger to backfill and the floor the walk stops
// at. resume is the original gap hidden behind an aligned anchor being
// acquired; it lets the next tick re-resolve that gap after the anchor is
// ingested without walking every parent.
type historyCursor struct {
	target catchupTarget
	floor  uint32
	resume uint32
}

// Allowed reports whether the walk may fetch seq below the validated tip.
func (b *historyBackfill) Allowed(tip, seq, minimumOnline uint32, completeBelow func(uint32) bool) bool {
	return seq < tip && b.policy.retains(tip, seq, minimumOnline, completeBelow)
}

// retains mirrors rippled's shouldAcquire below the validated tip: the
// ledger_history window, or, with online delete, anything from minimumOnline.
// Completeness restarts from the loaded tip, so the online-delete range only
// covers gaps above a completed ledger; otherwise every restart would
// re-acquire the whole retained range.
func (p historyPolicy) retains(tip, seq, minimumOnline uint32, completeBelow func(uint32) bool) bool {
	if !p.enabled() || seq == 0 || minimumOnline != 0 && seq < minimumOnline {
		return false
	}
	if seq >= historyWindowMinimum(tip, p.depth) {
		return true
	}
	return p.onlineDelete && minimumOnline != 0 && completeBelow(seq)
}

// Start records the next skipped ledger to backfill after a jump-adopt,
// bounded below by floor (the pre-jump closed seq — already contiguous). The
// walk is serial and backward, each header naming its parent; the maintenance
// tick arms the fetches.
func (b *historyBackfill) Start(seq uint32, hash [32]byte, peerID uint64, floor uint32) {
	if !b.policy.enabled() || seq == 0 || seq <= floor || hash == ([32]byte{}) {
		return
	}
	b.mu.Lock()
	b.cursor = historyCursor{target: catchupTarget{seq: seq, hash: hash, peerID: peerID}, floor: floor}
	b.mu.Unlock()
}

// Next returns the ledger the walk wants next, without changing it.
func (b *historyBackfill) Next() historyCursor {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cursor
}

// Holds reports whether the walk still names from's target and floor.
func (b *historyBackfill) Holds(from historyCursor) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.holdsLocked(from)
}

func (b *historyBackfill) holdsLocked(from historyCursor) bool {
	return b.cursor.target == from.target && b.cursor.floor == from.floor
}

// Advance moves a walk still at from to the parent ledger held locally and
// returns the gap the walk resumes toward.
func (b *historyBackfill) Advance(from historyCursor, parent catchupTarget) (resume uint32, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.holdsLocked(from) {
		return 0, false
	}
	b.cursor.target = parent
	return b.cursor.resume, true
}

// Finish ends a walk still at from.
func (b *historyBackfill) Finish(from historyCursor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.holdsLocked(from) {
		b.cursor = historyCursor{}
	}
}

// Retarget moves a walk still aimed at from to a newer gap.
func (b *historyBackfill) Retarget(from catchupTarget, to historyCursor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cursor.target == from {
		b.cursor = to
	}
}

// Complete advances the walk past an acquired ledger to its parent.
func (b *historyBackfill) Complete(seq uint32, hash, parentHash [32]byte, peerID uint64) {
	if seq == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cursor.target.seq == seq && b.cursor.target.hash == hash {
		b.cursor.target = catchupTarget{seq: seq - 1, hash: parentHash, peerID: peerID}
	}
}

// Prune ends a walk whose target is no longer retained. retained runs under mu
// and may only read the ledger service.
func (b *historyBackfill) Prune(retained func(seq uint32) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cursor.target.seq != 0 && !retained(b.cursor.target.seq) {
		b.cursor = historyCursor{}
	}
}

func (b *historyBackfill) PeerGone(peerID uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cursor.target.peerID == peerID {
		b.cursor.target.peerID = 0
	}
}
