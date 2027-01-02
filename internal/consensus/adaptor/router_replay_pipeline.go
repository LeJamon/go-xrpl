package adaptor

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/shamap"
)

const (
	standardReplayPipelineWindow = 8
	standardReplayPreparedLimit  = 2048
	standardReplayProgressWindow = time.Minute
	standardReplayStallWindows   = 2
	standardReplayApplyBatch     = 8
	standardReplayApplyBudget    = 25 * time.Millisecond
)

type standardReplayLegacyMemoryWait struct {
	ledger   *inbound.Ledger
	required uint64
}

type replayHost interface {
	completeStoredConsensusRecovery(uint32, [32]byte, [32]byte, bool) bool
	completeInboundLedgerReady(*inbound.Ledger)
	retireLegacyAcquisitions([]*inbound.Ledger)
	retireAcquisitionStore(context.Context, *inbound.Ledger)
}

type replayPipeline struct {
	*acquisitionRuntime
	registry  *acquisitionRegistry
	admission *acquisitionAdmission
	host      replayHost
	fallback  func(uint32, [32]byte, uint64, standardReplayTarget)

	replaySession
	memoryWake            atomic.Bool
	drainWake             chan struct{}
	results               chan *standardReplayDrainResult
	drainOwner            *standardReplayDrainOwner
	replayHeadDiagnostics replayHeadDiagnostics
	replayHeadLogAt       time.Time
}

// replaySession is guarded by acquisitionMu, including phase, which
// changes only through setPhaseLocked:
//
//	from               to                 event
//	idle, complete*    acquiring_pivot    beginFrozenPivotRecovery admits a full-state pivot
//	idle, complete*    pivot_ready        tryArm arms on a local anchor
//	acquiring_pivot    pivot_ready        completeFrozenPivotAcquisitionOwned verifies the pivot
//	pivot_ready        draining           the anchor's successor is ready and a drain is reserved
//	draining           pivot_ready        the drain is released (finished, idle head, memory wait)
//	pivot_ready        complete           the target is installed (drain result, replacement, pivot)
//	draining           complete           the target is installed by the drain or a replacement
//	draining           complete_draining  the verified pivot is the target while a drain is reserved
//	complete_draining  complete           the drain is released
//	any                idle               cancelLocked
//
// complete* is complete or complete_draining. backpressured and the memory
// wait flags are conditions orthogonal to phase.
type replaySession struct {
	generation              uint64
	phase                   syncPhase
	initialCandidate        bool
	pivotSeq                uint32
	pivotHash               [32]byte
	anchorSeq               uint32
	anchorHash              [32]byte
	collectSeq              uint32
	collectHash             [32]byte
	targetSeq               uint32
	targetHash              [32]byte
	entries                 map[uint32]*standardReplayEntry
	entriesMemory           *shamap.AcquisitionBudget
	headBlockedAt           time.Time
	pivotStartedAt          time.Time
	progressSampleAt        time.Time
	sampleAnchorSeq         uint32
	stalledSamples          uint8
	retargetAttemptAt       time.Time
	backpressured           bool
	memoryWaitKind          standardReplayMemoryWaitKind
	memoryWaitBytes         uint64
	memoryFutureWait        bool
	memoryCollectorBlocked  bool
	memoryCollectorPeerHint uint64
	legacyMemoryWait        []*standardReplayLegacyMemoryWait
	baseLedger              *inbound.Ledger
	baseRelease             func()
	// acquisitionMu protects the owner retained between tracker removal and installation.
	pivotHandoff *standardReplayPivotHandoff
	replacement  *standardReplayReplacement
}

type standardReplayIdentity struct {
	generation       uint64
	phase            syncPhase
	initialCandidate bool
	pivotSeq         uint32
	pivotHash        [32]byte
	anchorSeq        uint32
	anchorHash       [32]byte
	collectSeq       uint32
	collectHash      [32]byte
	targetSeq        uint32
	targetHash       [32]byte
	pivotHandoff     *standardReplayPivotHandoff
	replacement      *standardReplayReplacement
}

type standardReplayPivotHandoff struct {
	generation  uint64
	seq         uint32
	hash        [32]byte
	acquisition *inbound.Ledger
}

type standardReplayTarget struct {
	seq  uint32
	hash [32]byte
}

type standardReplayEntry struct {
	generation                 uint64
	seq                        uint32
	hash                       [32]byte
	parentHash                 [32]byte
	peerID                     uint64
	requestedAt                time.Time
	readyAt                    time.Time
	header                     header.LedgerHeader
	txMap                      *shamap.SHAMap
	acquisition                *inbound.Ledger
	durable                    bool
	failed                     bool
	failureClass               standardReplayFailureClass
	availability               replayAvailability
	availabilityRetries        uint8
	availabilityNextRetryAt    time.Time
	availabilityDeadlineAt     time.Time
	availabilityTriedPeers     []uint64
	replayMemory               standardReplayMemoryReservation
	replayPayloadBytes         uint64
	replayMemoryPending        bool
	replayMemoryActive         uint32
	replayMemoryReleasePending bool
}

type standardReplayLink struct {
	seq        uint32
	hash       [32]byte
	parentHash [32]byte
}

type standardReplayLinkState uint8

const (
	standardReplayLinkUnknown standardReplayLinkState = iota
	standardReplayLinkReady
	standardReplayLinkConflict
)

func (p *replayPipeline) links(
	anchorSeq uint32,
	anchorHash [32]byte,
	targetSeq uint32,
	targetHash [32]byte,
) ([]standardReplayLink, standardReplayLinkState) {
	if targetSeq <= anchorSeq || anchorHash == ([32]byte{}) || targetHash == ([32]byte{}) {
		return nil, standardReplayLinkUnknown
	}

	links := make([]standardReplayLink, 0, standardReplayPipelineWindow)
	parentHash := anchorHash
	for seq := anchorSeq + 1; seq <= targetSeq && len(links) < standardReplayPipelineWindow; seq++ {
		entry, ok := p.view.SeqHash(seq)
		if !ok || entry.hash == ([32]byte{}) || !entry.haveParent {
			if len(links) == 0 {
				return nil, standardReplayLinkUnknown
			}
			return links, standardReplayLinkReady
		}
		if entry.parentHash != parentHash {
			return nil, standardReplayLinkConflict
		}
		if seq == targetSeq && entry.hash != targetHash {
			return nil, standardReplayLinkConflict
		}
		links = append(links, standardReplayLink{
			seq:        seq,
			hash:       entry.hash,
			parentHash: parentHash,
		})
		parentHash = entry.hash
	}
	if len(links) == 0 {
		return nil, standardReplayLinkUnknown
	}
	return links, standardReplayLinkReady
}

func (p *replayPipeline) base(
	svc catchupLedgers,
	fallback *ledger.Ledger,
	targetSeq uint32,
	targetHash [32]byte,
) (*ledger.Ledger, standardReplayIdentity, bool) {
	if svc == nil {
		return fallback, standardReplayIdentity{}, false
	}

	p.acquisitionMu.Lock()
	identity := p.identityLocked()
	p.acquisitionMu.Unlock()

	base := fallback
	if identity.phase.isActive() {
		if !identity.phase.isPivotReady() {
			return nil, identity, true
		}
		if anchor, err := svc.GetLedgerByHash(identity.anchorHash); err == nil && anchor != nil && anchor.Sequence() == identity.anchorSeq {
			base = anchor
		} else {
			var current bool
			identity, current = p.cancelIfCurrent(identity, "anchor_unavailable")
			if !current {
				return fallback, standardReplayIdentity{}, false
			}
		}
	}

	advanced := false
	var advancedLinks []standardReplayLink
	for base != nil && base.Sequence() < targetSeq {
		nextSeq := base.Sequence() + 1
		link, ok := p.view.SeqHash(nextSeq)
		if !ok || !link.haveParent || link.parentHash != base.Hash() || link.hash == ([32]byte{}) {
			break
		}
		if nextSeq == targetSeq && link.hash != targetHash {
			break
		}
		next, held := svc.GetCachedLedgerByHash(link.hash)
		if !held || next.Sequence() != nextSeq || next.ParentHash() != base.Hash() {
			break
		}
		advancedLinks = append(advancedLinks, standardReplayLink{
			seq:        nextSeq,
			hash:       link.hash,
			parentHash: base.Hash(),
		})
		base = next
		advanced = true
	}
	if identity.phase.isActive() && advanced {
		updated, retirement, current := p.advanceAnchor(identity, advancedLinks, base)
		p.retire(retirement)
		if !current {
			return fallback, standardReplayIdentity{}, false
		}
		identity = updated
	}
	return base, identity, true
}

// advanceAnchor consumes successors that were stored by another
// recovery path while this pipeline was collecting them. The prepared suffix
// remains owned by the same generation, so the next arm can continue from the
// newly established anchor without reacquiring or rebuilding it.
func (p *replayPipeline) advanceAnchor(
	identity standardReplayIdentity,
	links []standardReplayLink,
	base *ledger.Ledger,
) (standardReplayIdentity, standardReplayRetirement, bool) {
	if len(links) == 0 {
		return identity, standardReplayRetirement{}, true
	}

	p.lockCommit()
	if !p.matchesLocked(identity) {
		current := p.identityLocked()
		p.unlockCommit()
		return current, standardReplayRetirement{}, false
	}

	anchorSeq := p.anchorSeq
	anchorHash := p.anchorHash
	// Validate the complete transition before touching the tracker or the
	// prepared map. A concurrent handoff can make the snapshot stale; in that
	// case the caller will re-arm against the newer generation.
	for _, link := range links {
		if link.seq != anchorSeq+1 || link.parentHash != anchorHash || link.hash == ([32]byte{}) {
			current := p.identityLocked()
			p.unlockCommit()
			return current, standardReplayRetirement{}, false
		}
		if entry := p.entries[link.seq]; entry != nil &&
			(entry.hash != link.hash || entry.parentHash != link.parentHash) {
			current := p.identityLocked()
			p.unlockCommit()
			return current, standardReplayRetirement{}, false
		}
		anchorSeq = link.seq
		anchorHash = link.hash
	}
	if base == nil || base.Sequence() != anchorSeq || base.Hash() != anchorHash {
		current := p.identityLocked()
		p.unlockCommit()
		return current, standardReplayRetirement{}, false
	}

	anchorSeq = p.anchorSeq
	anchorHash = p.anchorHash
	var retirement standardReplayRetirement
	for _, link := range links {
		if entry := p.entries[link.seq]; entry != nil {
			if acquisition := p.detachEntryLocked(entry); acquisition != nil {
				retirement.ledgers = append(retirement.ledgers, acquisition)
			}
			p.releaseEntryMemoryLocked(entry)
			p.registry.consensus.clearStepLocked(entry.hash)
			delete(p.entries, link.seq)
		}
		anchorSeq = link.seq
		anchorHash = link.hash
	}

	p.anchorSeq = anchorSeq
	p.anchorHash = anchorHash
	if head := p.entries[anchorSeq+1]; head != nil {
		p.promoteHeadLocked(head)
	}
	if replacement := p.discardObsoleteReplacementLocked(); replacement != nil {
		retirement.ledgers = append(retirement.ledgers, replacement)
	}
	// Recompute the prepared tail after consuming the stored prefix. The old
	// collector cursor may point into that prefix, while entries beyond it can
	// already be complete and ready to drain.
	p.recomputeCollectorLocked()
	startDrain := p.reserveReadyDrainLocked()
	p.updateHeadBlockLocked(time.Now())
	updated := p.identityLocked()
	p.unlockCommit()
	if startDrain {
		p.scheduleDrain()
	}
	return updated, retirement, true
}

// headerDiscoveryCompatibleLocked admits only a verified pivot
// whose accepted anchor is the walk's base. An unfinished full-state pivot has
// no durable chain proof and must be retired before header discovery starts.
// The target may move forward or backward while the walk is in flight; an
// exact target hash mismatch is the one contradiction that is already visible
// before the walk publishes its intermediate headers.
func (p *replayPipeline) headerDiscoveryCompatibleLocked(
	baseSeq uint32,
	baseHash [32]byte,
	targetSeq uint32,
	targetHash [32]byte,
) bool {
	if !p.phase.canReplay() ||
		baseSeq > p.anchorSeq ||
		targetSeq < baseSeq || targetHash == ([32]byte{}) {
		return false
	}
	if baseSeq == p.anchorSeq {
		if baseHash != p.anchorHash {
			return false
		}
	} else if !p.chainReachesAnchorLocked(baseSeq, baseHash) {
		return false
	}
	if targetSeq == p.anchorSeq {
		return targetHash == p.anchorHash
	}
	if targetSeq == p.targetSeq && targetHash != p.targetHash {
		return false
	}
	if entry := p.entries[targetSeq]; entry != nil && entry.hash != targetHash {
		return false
	}
	return true
}

func (p *replayPipeline) chainReachesAnchorLocked(startSeq uint32, startHash [32]byte) bool {
	if startSeq > p.anchorSeq || startHash == ([32]byte{}) {
		return false
	}
	if startSeq == p.anchorSeq {
		return startHash == p.anchorHash
	}
	parentHash := startHash
	for seq := startSeq + 1; seq != 0; seq++ {
		entry, ok := p.view.SeqHash(seq)
		if !ok || !entry.haveParent || entry.hash == ([32]byte{}) || entry.parentHash != parentHash {
			return false
		}
		parentHash = entry.hash
		if seq == p.anchorSeq {
			return parentHash == p.anchorHash
		}
	}
	return false
}

func (p *replayPipeline) recomputeCollectorLocked() {
	collectSeq, collectHash := p.anchorSeq, p.anchorHash
	for seq := collectSeq + 1; seq != 0; seq++ {
		entry := p.entries[seq]
		if entry == nil || entry.hash == ([32]byte{}) || entry.parentHash != collectHash {
			break
		}
		collectSeq, collectHash = entry.seq, entry.hash
	}
	p.collectSeq = collectSeq
	p.collectHash = collectHash
}

// reconcileAfterHeaderDiscovery validates prepared entries
// against the chain just proven by the header walk. Entries on the compatible
// prefix remain in the same generation; a conflicting suffix is retired and
// can be re-collected from the newly published chain.
func (p *replayPipeline) reconcileAfterHeaderDiscovery(
	baseSeq uint32,
	baseHash [32]byte,
	targetSeq uint32,
	targetHash [32]byte,
	chain []header.LedgerHeader,
) {
	if len(chain) == 0 {
		return
	}
	bySeq := make(map[uint32]header.LedgerHeader, len(chain))
	for _, h := range chain {
		bySeq[h.LedgerIndex] = h
	}

	p.lockCommit()
	if !p.phase.isActive() {
		p.unlockCommit()
		return
	}
	if !p.phase.isPivotReady() || p.anchorSeq < baseSeq ||
		(p.anchorSeq == baseSeq && p.anchorHash != baseHash) ||
		targetHash == ([32]byte{}) {
		retired := p.cancelLocked("header_discovery_conflict")
		p.unlockCommit()
		p.retire(retired)
		return
	}
	if targetSeq < p.anchorSeq {
		if !p.chainReachesAnchorLocked(targetSeq, targetHash) {
			retired := p.cancelLocked("header_discovery_conflict")
			p.unlockCommit()
			p.retire(retired)
			return
		}
		// The replay already advanced beyond the frozen discovery target while
		// headers were in flight. The proven target is an ancestor, so it must
		// not lower the active pipeline's frontier or discard its prepared tail.
		p.unlockCommit()
		return
	}
	if p.anchorSeq > baseSeq {
		anchor, ok := bySeq[p.anchorSeq]
		if !ok || anchor.Hash != p.anchorHash {
			retired := p.cancelLocked("header_discovery_conflict")
			p.unlockCommit()
			p.retire(retired)
			return
		}
	}

	var firstDiscard uint32
	for seq, entry := range p.entries {
		if seq > targetSeq {
			continue
		}
		h, ok := bySeq[seq]
		if !ok || h.Hash != entry.hash || h.ParentHash != entry.parentHash {
			if firstDiscard == 0 || seq < firstDiscard {
				firstDiscard = seq
			}
		}
	}
	// A lower trusted target does not invalidate a prepared tail by itself. It
	// remains usable when its first successor attaches to the newly trusted
	// target and each following prepared entry attaches to the preceding one.
	// If that link is missing or contradictory, retire the unproven suffix.
	var nextHash = targetHash
	retainedTailSeq := targetSeq
	retainedTailHash := targetHash
	minAfterTarget := uint32(0)
	for seq := range p.entries {
		if seq > targetSeq && (minAfterTarget == 0 || seq < minAfterTarget) {
			minAfterTarget = seq
		}
	}
	if minAfterTarget != 0 {
		if targetSeq == ^uint32(0) || minAfterTarget != targetSeq+1 {
			if firstDiscard == 0 || minAfterTarget < firstDiscard {
				firstDiscard = minAfterTarget
			}
		} else {
			for seq := minAfterTarget; seq != 0; seq++ {
				entry, ok := p.entries[seq]
				if !ok {
					for later := range p.entries {
						if later > seq && (firstDiscard == 0 || later < firstDiscard) {
							firstDiscard = later
						}
					}
					break
				}
				if entry.parentHash != nextHash {
					if firstDiscard == 0 || seq < firstDiscard {
						firstDiscard = seq
					}
					break
				}
				nextHash = entry.hash
				retainedTailSeq = seq
				retainedTailHash = entry.hash
			}
		}
	}
	originalTargetSeq := p.targetSeq
	originalTargetHash := p.targetHash
	generation := p.generation
	anchorSeq := p.anchorSeq
	anchorHash := p.anchorHash
	preserveOriginalTarget := originalTargetSeq > targetSeq
	if preserveOriginalTarget {
		expected := targetHash
		for seq := targetSeq + 1; seq != 0; seq++ {
			entry, ok := p.entries[seq]
			if !ok || entry.parentHash != expected {
				preserveOriginalTarget = false
				break
			}
			expected = entry.hash
			if seq == originalTargetSeq {
				break
			}
		}
		if preserveOriginalTarget && expected != originalTargetHash {
			preserveOriginalTarget = false
		}
	}

	var retirement standardReplayRetirement
	discardedEntries := 0
	if firstDiscard != 0 {
		for seq, entry := range p.entries {
			if seq < firstDiscard {
				continue
			}
			if acquisition := p.detachEntryLocked(entry); acquisition != nil {
				retirement.ledgers = append(retirement.ledgers, acquisition)
			}
			p.releaseEntryMemoryLocked(entry)
			p.registry.consensus.clearStepLocked(entry.hash)
			delete(p.entries, seq)
			p.replayPipelineDiscarded.Add(1)
			discardedEntries++
		}
	}
	if preserveOriginalTarget {
		p.targetSeq = originalTargetSeq
		p.targetHash = originalTargetHash
	} else if firstDiscard == 0 && retainedTailSeq > targetSeq {
		// The old target may be beyond the resident window, so its complete
		// prepared path is unavailable for proof here. Keep the verified
		// contiguous suffix as the frontier instead of letting the lower walk
		// target clear it when the suffix drains.
		p.targetSeq = retainedTailSeq
		p.targetHash = retainedTailHash
	} else {
		p.targetSeq = targetSeq
		p.targetHash = targetHash
	}
	p.recomputeCollectorLocked()
	if head := p.entries[p.anchorSeq+1]; head != nil {
		p.promoteHeadLocked(head)
	}
	startDrain := p.reserveReadyDrainLocked()
	p.updateHeadBlockLocked(time.Now())
	p.unlockCommit()
	if discardedEntries > 0 {
		p.logStandardReplayCancellation(
			"header_discovery_conflict",
			generation,
			anchorSeq,
			anchorHash,
			originalTargetSeq,
			originalTargetHash,
			discardedEntries,
			len(retirement.ledgers),
		)
	}
	p.retire(retirement)
	if startDrain {
		p.scheduleDrain()
	}
}

func (p *replayPipeline) reconcileTarget(targetSeq uint32, targetHash [32]byte) {
	// The consensus engine may request an exact ledger hash before peer status
	// or validation bookkeeping has associated that hash with a sequence. An
	// unknown sequence is not evidence that the requested ledger precedes (or
	// conflicts with) the frozen replay anchor. Treating seq=0 as an older
	// target cancels the frozen pivot acquisition and drops startup back onto
	// the moving-head full-state treadmill.
	if targetSeq == 0 {
		return
	}
	p.acquisitionMu.Lock()
	identity := p.identityLocked()
	p.acquisitionMu.Unlock()
	if !identity.phase.isActive() {
		return
	}
	if targetSeq < identity.anchorSeq ||
		(targetSeq == identity.anchorSeq && targetHash != identity.anchorHash) ||
		(targetSeq == identity.targetSeq && targetHash != identity.targetHash) {
		p.cancelIfCurrent(identity, "target_conflict")
	}
}

func (p *replayPipeline) beginLocked(phase syncPhase, seq uint32, hash [32]byte) {
	p.generation++
	p.setPhaseLocked(phase)
	p.replaySession = replaySession{
		generation: p.generation, phase: p.phase,
		pivotSeq: seq, pivotHash: hash,
		anchorSeq: seq, anchorHash: hash,
		collectSeq: seq, collectHash: hash,
		sampleAnchorSeq: seq, legacyMemoryWait: p.legacyMemoryWait,
	}
	if phase == syncAcquiringPivot {
		p.pivotStartedAt = time.Now()
	} else {
		p.progressSampleAt = time.Now()
	}
}

func (p *replayPipeline) completeLocked(phase syncPhase) {
	p.setPhaseLocked(phase)
	for _, entry := range p.entries {
		p.releaseEntryMemoryLocked(entry)
	}
	p.dropEntriesLocked()
	p.headBlockedAt = time.Time{}
	p.backpressured = false
	p.releaseBaseLocked()
}

func (p *replayPipeline) tryArm(
	svc catchupLedgers,
	anchor *ledger.Ledger,
	targetSeq uint32,
	targetHash [32]byte,
	peerHint uint64,
) bool {
	if p.stoppedForShutdown() || p.replayFaultBlocked() {
		return false
	}
	p.installMemoryWake()
	// Retire superseded walkers only after releasing acquisitionMu: their
	// cancellation/cleanup may need locks owned by acquisition workers.
	var superseded []*inbound.Ledger
	defer func() { p.host.retireLegacyAcquisitions(superseded) }()
	anchor, identity, current := p.base(svc, anchor, targetSeq, targetHash)
	if !current {
		return false
	}
	if anchor != nil && anchor.Sequence() == targetSeq && anchor.Hash() == targetHash {
		if _, current = p.cancelIfCurrent(identity, "target_reached"); !current {
			return false
		}
		p.host.completeStoredConsensusRecovery(targetSeq, targetHash, anchor.ParentHash(), false)
		return true
	}
	anchorSeq := identity.collectSeq
	anchorHash := identity.collectHash
	if identity.phase.isActive() && anchorHash == ([32]byte{}) {
		anchorSeq = identity.anchorSeq
		anchorHash = identity.anchorHash
	}
	if !identity.phase.isActive() {
		if anchor == nil {
			return false
		}
		anchorSeq = anchor.Sequence()
		anchorHash = anchor.Hash()
	}
	links, linkState := p.links(anchorSeq, anchorHash, targetSeq, targetHash)
	if identity.phase == syncAcquiringPivot && identity.collectSeq == identity.pivotSeq && !p.pivotPlaced(identity) {
		linkState = standardReplayLinkUnknown
	}
	if linkState == standardReplayLinkConflict {
		p.cancelIfCurrent(identity, "link_conflict")
		return false
	}
	if linkState != standardReplayLinkReady {
		if identity.phase.isActive() {
			p.acquisitionMu.Lock()
			if p.matchesLocked(identity) && targetSeq > p.targetSeq {
				p.targetSeq = targetSeq
				p.targetHash = targetHash
			}
			p.acquisitionMu.Unlock()
			return true
		}
		return false
	}

	p.acquisitionMu.Lock()
	if p.stoppedForShutdown() || !p.matchesLocked(identity) {
		p.acquisitionMu.Unlock()
		return false
	}
	initial := !p.phase.isActive()
	if initial && len(links) < 2 {
		p.acquisitionMu.Unlock()
		return false
	}
	if !initial && len(links) == 0 {
		p.acquisitionMu.Unlock()
		return true
	}
	if !initial && anchor != nil &&
		(p.anchorSeq != anchor.Sequence() || p.anchorHash != anchor.Hash()) {
		p.acquisitionMu.Unlock()
		p.cancelIfCurrent(identity, "anchor_conflict")
		return false
	}
	if initial {
		p.beginLocked(syncPivotReady, anchorSeq, anchorHash)
	}
	if targetSeq > p.targetSeq ||
		(targetSeq == p.targetSeq && targetHash == p.targetHash) {
		p.targetSeq = targetSeq
		p.targetHash = targetHash
	}
	if p.memoryWaitKind != 0 {
		p.acquisitionMu.Unlock()
		return true
	}
	p.memoryCollectorBlocked = false
	p.memoryCollectorPeerHint = 0
	if !p.prepareEntriesLocked() {
		p.memoryCollectorBlocked = true
		p.memoryCollectorPeerHint = peerHint
		p.acquisitionMu.Unlock()
		return true
	}
	if !initial && p.hasAvailabilityBlockLocked() {
		p.acquisitionMu.Unlock()
		return true
	}

	now := time.Now()
	for _, link := range links {
		if len(p.entries) >= standardReplayPreparedLimit ||
			p.residentCountLocked() >= standardReplayPipelineWindow {
			break
		}
		if existing := p.entries[link.seq]; existing != nil {
			if existing.hash != link.hash || existing.parentHash != link.parentHash {
				cancelIdentity := p.identityLocked()
				p.unlockAcquisition()
				p.cancelIfCurrent(cancelIdentity, "entry_conflict")
				return false
			}
			p.collectSeq = link.seq
			p.collectHash = link.hash
			continue
		}
		peerID, ok := p.admission.resolveAcquisitionPeer(link.seq, link.hash, peerHint)
		if !ok {
			break
		}
		if replacement := p.replacement; replacement != nil && replacement.hash == link.hash {
			p.collectSeq = link.seq
			p.collectHash = link.hash
			continue
		}
		if p.registry.replayNeedsFullStateLocked(link.hash) {
			p.admission.admitFullStateLocked(link.seq, link.hash, peerID, fullStateAdmissionCatchup)
			break
		}
		replayMemory, admitted := p.admission.reserveReplayEntry(link.seq == p.anchorSeq+1)
		if !admitted {
			// Local replay memory pressure is a transient admission wait. Keep
			// the verified chain and let the current head drain before retrying;
			// it must not be reported as a peer failure.
			p.memoryCollectorBlocked = true
			p.memoryCollectorPeerHint = peerID
			break
		}
		// Consensus may have started a full-state fetch before replay proved
		// this successor chain. The hash-keyed tracker would return that fetch
		// to the tx-only collector forever. Once the pivot is verified, replay
		// owns these proven successors; replace the redundant state walk.
		if p.phase.isPivotReady() && link.seq > p.anchorSeq {
			known, _ := p.view.SeqFor(link.hash)
			if existing := p.registry.Find(link.hash); existing != nil && !existing.TransactionOnly() &&
				(existing.Seq() == link.seq || known == link.seq) &&
				p.registry.discardInboundAcquisitionLocked(existing) {
				superseded = append(superseded, existing)
				p.logger.Info("replacing full-state acquisition with verified-chain transaction replay",
					"seq", link.seq, "hash", fmt.Sprintf("%x", link.hash[:8]))
			}
		}
		il, created := p.admission.startTransactionOnlyLocked(link.seq, link.hash, peerID)
		if il == nil || !il.TransactionOnly() {
			replayMemory.release()
			break
		}
		p.entries[link.seq] = &standardReplayEntry{
			generation:             p.generation,
			seq:                    link.seq,
			hash:                   link.hash,
			parentHash:             link.parentHash,
			peerID:                 peerID,
			requestedAt:            now,
			acquisition:            il,
			availabilityTriedPeers: append([]uint64(nil), il.Peers()...),
			replayMemory:           replayMemory,
		}
		p.collectSeq = link.seq
		p.collectHash = link.hash
		if created {
			p.replayPipelineRequested.Add(1)
		}
	}
	backpressureStarted := len(p.entries) >= standardReplayPreparedLimit &&
		p.collectSeq < p.targetSeq && !p.backpressured
	if backpressureStarted {
		p.backpressured = true
		p.replayPipelineBackpressureEvents.Add(1)
	} else if len(p.entries) < standardReplayPreparedLimit {
		p.backpressured = false
	}
	backpressurePivotSeq := p.pivotSeq
	backpressurePivotReady := p.phase.isPivotReady()
	backpressureTailSeq := p.collectSeq
	backpressureTargetSeq := p.targetSeq
	backpressureOccupancy := len(p.entries)

	if p.registry.consensus.targetHash == targetHash {
		if head := p.entries[p.anchorSeq+1]; head != nil {
			p.registry.consensus.stepHash = head.hash
		}
	}
	armed := !initial || len(p.entries) > 0 || p.memoryCollectorBlocked
	if !armed {
		cancelIdentity := p.identityLocked()
		p.unlockAcquisition()
		p.cancelIfCurrent(cancelIdentity, "empty_pipeline")
		return false
	}
	p.unlockAcquisition()
	if backpressureStarted {
		p.logger.Info("standard replay collector paused at prepared capacity",
			"pivot_seq", backpressurePivotSeq,
			"pivot_ready", backpressurePivotReady,
			"prepared_tail_seq", backpressureTailSeq,
			"trusted_head_seq", backpressureTargetSeq,
			"prepared_occupancy", backpressureOccupancy,
			"prepared_limit", standardReplayPreparedLimit,
		)
	}
	return armed
}

func (p *replayPipeline) residentCountLocked() int {
	count := 0
	for _, entry := range p.entries {
		// Parked failures reserve the slot needed for their next attempt.
		if entry.acquisition != nil || entry.availability != availabilityNone || (!entry.readyAt.IsZero() && !entry.durable) {
			count++
		}
	}
	return count
}

func (p *replayPipeline) identityLocked() standardReplayIdentity {
	return standardReplayIdentity{
		generation:       p.generation,
		phase:            p.phase,
		initialCandidate: p.initialCandidate,
		pivotSeq:         p.pivotSeq,
		pivotHash:        p.pivotHash,
		anchorSeq:        p.anchorSeq,
		anchorHash:       p.anchorHash,
		collectSeq:       p.collectSeq,
		collectHash:      p.collectHash,
		targetSeq:        p.targetSeq,
		targetHash:       p.targetHash,
		pivotHandoff:     p.pivotHandoff,
		replacement:      p.replacement,
	}
}

func (p *replayPipeline) matchesLocked(identity standardReplayIdentity) bool {
	// Reserving or releasing a drain does not change ownership.
	current := p.identityLocked()
	current.phase = current.phase.withoutDrain()
	identity.phase = identity.phase.withoutDrain()
	return current == identity
}

func (p *replayPipeline) ownsFrozenPivotAcquisitionLocked(il *inbound.Ledger) bool {
	return il != nil && !il.TransactionOnly() && p.phase == syncAcquiringPivot && p.pivotHandoff == nil &&
		p.pivotHash == il.Hash()
}

func (p *replayPipeline) pivotPlaced(identity standardReplayIdentity) bool {
	if pivot := p.registry.Find(identity.pivotHash); pivot != nil && pivot.Seq() == identity.pivotSeq {
		return true
	}
	seq, _ := p.view.SeqFor(identity.pivotHash)
	return seq == identity.pivotSeq
}

func (p *replayPipeline) placePivotLocked(il *inbound.Ledger) bool {
	if !p.ownsFrozenPivotAcquisitionLocked(il) {
		return false
	}
	if seq := il.Seq(); seq != 0 && seq != p.pivotSeq {
		p.pivotSeq, p.anchorSeq, p.collectSeq, p.sampleAnchorSeq = seq, seq, seq, seq
		if p.targetHash == p.pivotHash || p.targetSeq <= seq {
			p.targetSeq, p.targetHash = seq, p.pivotHash
		}
	}
	return true
}

// releaseMisplaced cancels the replay that gave il another sequence and keeps il registered.
func (p *replayPipeline) releaseMisplaced(il *inbound.Ledger) bool {
	p.acquisitionMu.Lock()
	entry, replacement := p.misplacedLocked(il)
	p.acquisitionMu.Unlock()
	if entry == nil && replacement == nil {
		return false
	}

	var retired standardReplayRetirement
	p.lockCommit()
	entry, replacement = p.misplacedLocked(il)
	if entry != nil {
		entry.acquisition = nil
	}
	if replacement != nil {
		replacement.acquisition = nil
	}
	if entry != nil || replacement != nil {
		retired = p.cancelLocked("link_conflict")
	}
	p.unlockCommit()
	p.retire(retired)
	return true
}

func (p *replayPipeline) misplacedLocked(il *inbound.Ledger) (*standardReplayEntry, *standardReplayReplacement) {
	seq := il.Seq()
	if seq == 0 {
		return nil, nil
	}
	entry, replacement := p.entryAcquiringLocked(il), p.replacement
	if entry != nil && entry.seq == seq {
		entry = nil
	}
	if replacement != nil && (replacement.acquisition != il || replacement.seq == seq) {
		replacement = nil
	}
	return entry, replacement
}

func (p *replayPipeline) entryAcquiringLocked(il *inbound.Ledger) *standardReplayEntry {
	for _, entry := range p.entries {
		if entry.acquisition == il {
			return entry
		}
	}
	return nil
}

func (p *replayPipeline) claimHandoffLocked(il *inbound.Ledger) (standardReplayPivotHandoff, bool) {
	if !p.ownsFrozenPivotAcquisitionLocked(il) {
		return standardReplayPivotHandoff{}, false
	}
	handoff := standardReplayPivotHandoff{
		generation:  p.generation,
		seq:         p.pivotSeq,
		hash:        p.pivotHash,
		acquisition: il,
	}
	p.pivotHandoff = &handoff
	return handoff, true
}

func (p *replayPipeline) matchesHandoffLocked(handoff standardReplayPivotHandoff) bool {
	return handoff.acquisition != nil && p.phase.isActive() &&
		p.pivotHandoff != nil &&
		p.pivotHandoff.generation == handoff.generation &&
		p.pivotHandoff.acquisition == handoff.acquisition &&
		p.generation == handoff.generation &&
		p.pivotSeq == handoff.seq &&
		p.pivotHash == handoff.hash
}

func (p *replayPipeline) clearHandoffLocked(handoff standardReplayPivotHandoff) bool {
	if !p.matchesHandoffLocked(handoff) {
		return false
	}
	p.pivotHandoff = nil
	return true
}

func (p *replayPipeline) cancelIfCurrent(
	identity standardReplayIdentity,
	reason string,
) (standardReplayIdentity, bool) {
	p.lockCommit()
	if !p.matchesLocked(identity) {
		current := p.identityLocked()
		p.unlockCommit()
		return current, false
	}
	retired := p.cancelLocked(reason)
	current := p.identityLocked()
	p.unlockCommit()
	p.retire(retired)
	return current, true
}

type standardReplayRetirement struct {
	ledgers       []*inbound.Ledger
	baseLedger    *inbound.Ledger
	release       func()
	resultRelease []func()
}

func (p *replayPipeline) logStandardReplayCancellation(
	reason string,
	generation uint64,
	anchorSeq uint32,
	anchorHash [32]byte,
	targetSeq uint32,
	targetHash [32]byte,
	discardedEntries int,
	discardedAcquisitions int,
) {
	if p.logger == nil {
		return
	}
	p.logger.Info("canceled standard transaction replay pipeline",
		"reason", reason,
		"generation", generation,
		"anchor_seq", anchorSeq,
		"anchor_hash", fmt.Sprintf("%x", anchorHash[:8]),
		"target_seq", targetSeq,
		"target_hash", fmt.Sprintf("%x", targetHash[:8]),
		"discarded_entries", discardedEntries,
		"discarded_acquisitions", discardedAcquisitions,
	)
}

func (p *replayPipeline) cancelLocked(reason string) standardReplayRetirement {
	if !p.phase.isActive() && len(p.entries) == 0 && p.baseRelease == nil && len(p.legacyMemoryWait) == 0 && p.drainOwner == nil {
		return standardReplayRetirement{}
	}
	var retired []*inbound.Ledger
	var resultRelease []func()
	if owner := p.drainOwner; owner != nil {
		owner.cancelWork()
		if result := owner.result; result != nil {
			result.dropEntryPayload = true
			owner.result = nil
			resultRelease = append(resultRelease, result.releaseResources)
		}
	}
	if replacement := p.replacement; replacement != nil {
		if replacement.acquisition != nil && p.registry.discardInboundAcquisitionLocked(replacement.acquisition) {
			retired = append(retired, replacement.acquisition)
		}
		p.registry.consensus.clearStepLocked(replacement.hash)
		p.replacement = nil
	}
	if !p.phase.isPivotReady() {
		if pivot := p.registry.Find(p.pivotHash); pivot != nil &&
			!pivot.TransactionOnly() && p.registry.discardInboundAcquisitionLocked(pivot) {
			retired = append(retired, pivot)
		}
	}
	for _, entry := range p.entries {
		if entry.failed && entry.failureClass != standardReplayFailureAvailability {
			p.registry.requireReplayFullStateLocked(entry.seq, entry.hash)
		}
		if acquisition := p.detachEntryLocked(entry); acquisition != nil {
			retired = append(retired, acquisition)
		}
		p.releaseEntryMemoryLocked(entry)
		p.registry.consensus.clearStepLocked(entry.hash)
		p.replayPipelineDiscarded.Add(1)
	}
	p.registry.consensus.clearStepLocked(p.pivotHash)
	for _, wait := range p.legacyMemoryWait {
		if wait != nil && wait.ledger != nil {
			retired = append(retired, wait.ledger)
		}
	}
	p.logStandardReplayCancellation(reason, p.generation, p.anchorSeq, p.anchorHash, p.targetSeq, p.targetHash, len(p.entries), len(retired))
	retirement := standardReplayRetirement{ledgers: retired, baseLedger: p.baseLedger, release: p.baseRelease, resultRelease: resultRelease}
	p.dropEntriesLocked()
	p.generation++
	p.setPhaseLocked(syncIdle)
	p.replaySession = replaySession{generation: p.generation, phase: p.phase}
	return retirement
}

func (p *replayPipeline) retire(retirement standardReplayRetirement) <-chan struct{} {
	p.host.retireLegacyAcquisitions(retirement.ledgers)
	for _, release := range retirement.resultRelease {
		if release != nil {
			release()
		}
	}
	if retirement.release == nil {
		return nil
	}
	if retirement.baseLedger == nil {
		retirement.release()
		return nil
	}
	done := make(chan struct{})
	go func() {
		retirement.baseLedger.WaitForWork()
		retirement.release()
		close(done)
	}()
	return done
}

func (p *replayPipeline) releaseBaseLocked() {
	p.baseLedger = nil
	if release := p.baseRelease; release != nil {
		p.baseRelease = nil
		release()
	}
}

func (s *replaySession) ownsLocked(hash [32]byte) bool {
	if replacement := s.replacement; s.phase.isActive() && replacement != nil && replacement.hash == hash {
		return true
	}
	if s.phase.isActive() &&
		(hash == s.pivotHash || hash == s.targetHash) {
		return true
	}
	for _, entry := range s.entries {
		if entry.hash == hash {
			return true
		}
	}
	return false
}

// A collected entry remains owned after its fetch leaves the tracker and until
// the replay result advances the anchor. In particular, worker preparation and
// publication are not gaps in ownership. Availability/memory retries also belong
// to the pipeline, not to speculative recovery. Caller holds acquisitionMu.
func (s *replaySession) ownsEntryLocked(hash [32]byte) bool {
	if !s.phase.isActive() {
		return false
	}
	for _, entry := range s.entries {
		if entry != nil && entry.generation == s.generation && entry.hash == hash {
			return true
		}
	}
	return false
}

func (p *replayPipeline) detachEntryLocked(entry *standardReplayEntry) *inbound.Ledger {
	if entry == nil || entry.acquisition == nil {
		return nil
	}
	acquisition := entry.acquisition
	if p.registry.discardInboundAcquisitionLocked(acquisition) || entry.replayMemoryPending {
		return acquisition
	}
	return nil
}

func (p *replayPipeline) completeEntryLocked(
	il *inbound.Ledger,
	h *header.LedgerHeader,
	txMap *shamap.SHAMap,
	peerID uint64,
) (bool, bool, bool) {
	if il == nil || h == nil {
		return false, false, false
	}
	now := time.Now()
	entry := p.entries[h.LedgerIndex]
	if !p.phase.isActive() || entry == nil || entry.seq != h.LedgerIndex || entry.hash != h.Hash ||
		entry.generation != p.generation {
		return false, false, false
	}
	if entry.acquisition != il {
		// A late duplicate must not fall through to legacy replay while the
		// real owner is preparing or publishing this exact child.
		return true, false, false
	}
	durable := p.acquisitionStore != nil
	if !durable && txMap != nil {
		payloadBytes := standardReplayTransactionMapBytes(txMap)
		if payloadBytes == standardReplayUnknownMapBytes {
			return p.blockEntryForMemoryLocked(entry, h, il, txMap, peerID, now)
		}
		if payloadBytes > entry.replayMemory.payloadBytes {
			extra := payloadBytes - entry.replayMemory.payloadBytes
			if !entry.replayMemory.add(entry.replayMemory.account, extra) {
				entry.header = *h
				entry.txMap = txMap
				entry.durable = false
				entry.peerID = peerID
				entry.replayPayloadBytes = payloadBytes
				entry.replayMemoryPending = true
				entry.readyAt = time.Time{}
				if p.logger != nil {
					configured := entry.replayMemory.bytes
					limit := uint64(0)
					if entry.replayMemory.account != nil {
						limit = entry.replayMemory.account.Snapshot().Limit
					}
					p.logger.Warn("standard transaction replay entry is waiting for local memory capacity",
						"seq", entry.seq,
						"hash", fmt.Sprintf("%x", entry.hash[:8]),
						"peer", peerID,
						"required_bytes", payloadBytes,
						"reserved_bytes", configured,
						"configured_limit", limit,
					)
				}
				p.markMemoryWaitLocked(standardReplayMemoryWaitFuture, extra)
				p.updateHeadBlockLocked(now)
				return true, false, true
			}
			entry.replayMemory.payloadBytes = payloadBytes
		} else {
			entry.replayMemory.trimPayload(payloadBytes)
		}
	}
	entry.header = *h
	entry.txMap = txMap
	if durable {
		entry.durable = true
		entry.replayMemory.releasePayload()
		entry.txMap = nil
	}
	entry.peerID = peerID
	p.markReadyLocked(entry, now)
	startDrain := p.phase == syncPivotReady
	if startDrain {
		p.setPhaseLocked(syncDraining)
	}
	p.updateHeadBlockLocked(now)
	return true, startDrain, false
}

func (p *replayPipeline) markReadyLocked(entry *standardReplayEntry, now time.Time) *inbound.Ledger {
	acquisition := entry.acquisition
	entry.acquisition = nil
	entry.readyAt = now
	entry.replayMemoryPending = false
	entry.replayPayloadBytes = 0
	entry.failed = false
	entry.failureClass = standardReplayFailureNone
	entry.resetAvailability()
	p.replayPipelineReady.Add(1)
	if acquisition != nil {
		p.replayPipelineRetried.Add(uint64(acquisition.Timeouts()))
	}
	p.replayPipelineAcquireUs.Add(durationMicros(now.Sub(entry.requestedAt)))
	return acquisition
}

func (p *replayPipeline) retryMemoryEntriesLocked() []*inbound.Ledger {
	if !p.phase.isActive() {
		return nil
	}
	now := time.Now()
	var retired []*inbound.Ledger
	head := p.entries[p.anchorSeq+1]
	headOnly := p.phase.isPivotReady() && head != nil && head.replayMemoryPending
	if headOnly {
		p.promoteHeadLocked(head)
	}
	for _, entry := range p.entries {
		if headOnly && entry != head {
			continue
		}
		if entry == nil || !entry.replayMemoryPending || entry.txMap == nil {
			continue
		}
		required := entry.replayPayloadBytes
		if required == standardReplayUnknownMapBytes {
			required = standardReplayTransactionMapBytes(entry.txMap)
			if required == standardReplayUnknownMapBytes {
				p.markMemoryWaitLocked(standardReplayMemoryWaitFuture, standardReplayPreparedPayloadReserveBytes)
				continue
			}
		}
		if required > entry.replayMemory.payloadBytes {
			extra := required - entry.replayMemory.payloadBytes
			if !entry.replayMemory.add(entry.replayMemory.account, extra) {
				p.markMemoryWaitLocked(standardReplayMemoryWaitFuture, extra)
				continue
			}
			entry.replayMemory.payloadBytes = required
		} else {
			entry.replayMemory.trimPayload(required)
		}
		if acquisition := p.markReadyLocked(entry, now); acquisition != nil {
			retired = append(retired, acquisition)
		}
	}
	p.memoryFutureWait = false
	for _, entry := range p.entries {
		if entry != nil && entry.replayMemoryPending {
			p.memoryFutureWait = true
			break
		}
	}
	p.updateHeadBlockLocked(now)
	return retired
}

func (p *replayPipeline) refill(peerHint uint64) bool {
	p.acquisitionMu.Lock()
	active := p.phase.isActive()
	targetSeq := p.targetSeq
	targetHash := p.targetHash
	p.acquisitionMu.Unlock()
	if !active || targetSeq == 0 || targetHash == ([32]byte{}) {
		return false
	}
	svc := p.ledgers
	if svc == nil {
		return false
	}
	return p.tryArm(svc, nil, targetSeq, targetHash, peerHint)
}

func (p *replayPipeline) failEntry(il *inbound.Ledger, class standardReplayFailureClass) bool {
	return p.failEntryAt(il, class, time.Now())
}

func (p *replayPipeline) failEntryAt(
	il *inbound.Ledger,
	class standardReplayFailureClass,
	now time.Time,
) bool {
	if il == nil {
		return false
	}
	p.acquisitionMu.Lock()
	entry := p.entryAcquiringLocked(il)
	if !p.phase.isActive() || entry == nil {
		p.acquisitionMu.Unlock()
		return false
	}
	entry.failureClass = class
	entry.acquisition = nil
	entry.peerID = il.PeerID()
	entry.availabilityTriedPeers = appendUniquePeers(entry.availabilityTriedPeers, il.Peers()...)
	p.replayPipelineRetried.Add(uint64(il.Timeouts()))
	if class == standardReplayFailureAvailability {
		entry.failed = false
		if entry.availabilityRetries >= standardReplayAvailabilityRetryLimit {
			entry.availability = availabilityExhausted
			entry.availabilityNextRetryAt = time.Time{}
		} else {
			entry.availability = availabilityPending
			if entry.availabilityDeadlineAt.IsZero() {
				entry.availabilityNextRetryAt = time.Time{}
			} else {
				entry.availabilityNextRetryAt = now.Add(standardReplayAvailabilityRetryDelays[entry.availabilityRetries])
			}
		}
	} else {
		entry.failed = true
		entry.availability = availabilityNone
		entry.availabilityNextRetryAt = time.Time{}
		entry.availabilityDeadlineAt = time.Time{}
	}
	// A failed entry may be far ahead of a frozen pivot that is still being
	// acquired. Do not let that failure wake the drain before the pivot is
	// installed: the prepared head has no locally available parent until then,
	// so applying it would cancel the replay pipeline and incorrectly fall back
	// to another full-state acquisition.
	startDrain := p.phase == syncPivotReady
	if startDrain {
		p.setPhaseLocked(syncDraining)
	}
	p.updateHeadBlockLocked(now)
	p.acquisitionMu.Unlock()
	if startDrain {
		p.startDrain()
	}
	return true
}

func (p *replayPipeline) updateHeadBlockLocked(now time.Time) {
	if !p.phase.isActive() {
		p.headBlockedAt = time.Time{}
		return
	}
	head := p.entries[p.anchorSeq+1]
	if head != nil && (!head.readyAt.IsZero() || head.failed || head.availability != availabilityNone) {
		p.headBlockedAt = time.Time{}
		return
	}
	for seq, entry := range p.entries {
		if seq > p.anchorSeq+1 && (!entry.readyAt.IsZero() || entry.failed ||
			entry.availability != availabilityNone) {
			if p.headBlockedAt.IsZero() {
				p.headBlockedAt = now
			}
			return
		}
	}
	p.headBlockedAt = time.Time{}
}

func (p *replayPipeline) scheduleDrain() {
	if p.stoppedForShutdown() {
		return
	}
	select {
	case p.drainWake <- struct{}{}:
	default:
	}
}

func (p *replayPipeline) drain() {
	batchStarted := time.Now()
	for applied := 0; applied < standardReplayApplyBatch && time.Since(batchStarted) < standardReplayApplyBudget; applied++ {
		owner := p.beginDrain()
		if owner == nil {
			return
		}
		owner.synchronous = true
		claim := p.claimWorker(owner)
		switch claim.status {
		case standardReplayWorkerIdle, standardReplayWorkerMemoryWait, standardReplayWorkerCanceled:
			p.finishDrain(owner)
			return
		}
		result := p.prepareDrainResult(owner, claim)
		if result == nil {
			p.finishDrain(owner)
			return
		}
		p.acquisitionMu.Lock()
		if p.drainOwner != owner {
			p.acquisitionMu.Unlock()
			result.releaseResources()
			return
		}
		owner.result = result
		owner.yielded = applied+1 >= standardReplayApplyBatch ||
			time.Since(batchStarted) >= standardReplayApplyBudget
		p.acquisitionMu.Unlock()
		before := p.replayPipelineApplied.Load()
		p.handleDrainResult(result)
		if p.replayPipelineApplied.Load() == before {
			return
		}
		p.acquisitionMu.Lock()
		active := p.phase.isActive()
		p.acquisitionMu.Unlock()
		if !active {
			return
		}
	}
}

func (p *replayPipeline) discardHeadLocked(
	entry *standardReplayEntry,
	generation uint64,
) (standardReplayRetirement, standardReplayTarget, bool) {
	target := standardReplayTarget{
		seq:  p.targetSeq,
		hash: p.targetHash,
	}
	if !p.phase.isActive() || p.generation != generation ||
		p.entries[entry.seq] != entry || p.anchorSeq+1 != entry.seq {
		if !p.phase.isActive() {
			p.releaseDrainLocked()
		}
		return standardReplayRetirement{}, standardReplayTarget{}, false
	}
	p.registry.requireReplayFullStateLocked(entry.seq, entry.hash)
	retired := p.cancelLocked("head_failure")
	if p.registry.consensus.targetHash != ([32]byte{}) {
		p.registry.consensus.stepHash = entry.hash
	}
	p.releaseDrainLocked()
	return retired, target, true
}

func (p *replayPipeline) loadStandardReplayTransactionMap(ctx context.Context, entry *standardReplayEntry) (*shamap.SHAMap, error) {
	if entry == nil {
		return nil, errors.New("nil standard replay pipeline entry")
	}
	txMap := entry.txMap
	if txMap == nil {
		if entry.header.TxHash == ([32]byte{}) {
			return shamap.New(shamap.TypeTransaction), nil
		}
		if !entry.durable || p.acquisitionStore == nil {
			return nil, errors.New("missing transaction map for non-empty transaction root")
		}
		var err error
		txMap, err = shamap.NewFromRootHashContext(
			ctx, shamap.TypeTransaction, entry.header.TxHash, p.acquisitionStore,
		)
		if err != nil {
			return nil, fmt.Errorf("reload prepared transaction map: %w", err)
		}
	}
	txHash, err := txMap.Hash()
	if err != nil {
		return nil, fmt.Errorf("hash prepared transaction map: %w", err)
	}
	if txHash != entry.header.TxHash {
		return nil, errors.New("prepared transaction map root changed")
	}
	return txMap, nil
}

func durationMicros(d time.Duration) uint64 {
	if d <= 0 {
		return 0
	}
	return uint64(d.Microseconds())
}

// useCompatiblePreparedReplayLocked leaves an already collected standard
// replay entry in place. The caller holds acquisitionMu.
func (p *replayPipeline) useCompatiblePreparedReplayLocked(
	seq uint32,
	hash [32]byte,
	parentUsable bool,
	parent *ledger.Ledger,
) (prepared, startDrain bool) {
	if !parentUsable || parent == nil || !p.phase.isActive() {
		return false, false
	}
	entry := p.entries[seq]
	if entry == nil || entry.generation != p.generation || entry.hash != hash ||
		entry.parentHash != parent.Hash() || entry.seq != seq || entry.failed {
		return false, false
	}
	if entry.acquisition == nil && entry.readyAt.IsZero() {
		return false, false
	}
	if entry.acquisition != nil && !entry.acquisition.TransactionOnly() {
		return false, false
	}
	startDrain = p.phase == syncPivotReady &&
		entry.seq == p.anchorSeq+1 && !entry.readyAt.IsZero()
	if startDrain {
		p.setPhaseLocked(syncDraining)
	}
	return true, startDrain
}
