package adaptor

import (
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
)

// headerDiscoveryNeeded reports whether the local sequence map proves a
// contiguous parent chain from base through target. A target hash by itself is
// insufficient: the walk is needed whenever a parent or intermediate hash is
// unknown. Existing parent links are also checked so a stale branch cannot
// suppress discovery merely because every sequence has an entry.
func (c *catchupReplayCoordinator) headerDiscoveryNeeded(base *ledger.Ledger, targetSeq uint32, targetHash [32]byte) bool {
	if base == nil || targetHash == ([32]byte{}) || targetSeq <= base.Sequence() {
		return false
	}
	parentHash := base.Hash()
	for seq := base.Sequence() + 1; ; seq++ {
		entry, ok := c.view.SeqHash(seq)
		if !ok || entry.hash == ([32]byte{}) || !entry.haveParent || entry.parentHash != parentHash {
			return true
		}
		if seq == targetSeq {
			return entry.hash != targetHash
		}
		parentHash = entry.hash
	}
}

// A peer-only pivot may already be collecting transactions when quorum
// validation supplies the real target. Retire an unverified pivot before a
// header walk is admitted; a verified pivot may keep its prepared successors
// when the walk starts from the same accepted anchor and target branch.
func (c *catchupReplayCoordinator) cancelFrozenPivotForHeaderDiscovery(
	baseSeq uint32,
	baseHash [32]byte,
	targetSeq uint32,
	targetHash [32]byte,
) {
	c.replayCommitMu.Lock()
	c.acquisitionMu.Lock()
	if !c.standardReplay.isActive() {
		c.acquisitionMu.Unlock()
		c.replayCommitMu.Unlock()
		return
	}
	if c.standardReplay.isPivotReady() &&
		c.standardReplayHeaderDiscoveryCompatibleLocked(baseSeq, baseHash, targetSeq, targetHash) {
		c.acquisitionMu.Unlock()
		c.replayCommitMu.Unlock()
		return
	}
	reason := "header_discovery_speculative"
	if c.standardReplay.isPivotReady() {
		reason = "header_discovery_conflict"
	}
	retired := c.cancelStandardReplayPipelineLocked(reason)
	c.acquisitionMu.Unlock()
	c.replayCommitMu.Unlock()
	c.retireStandardReplay(retired)
}

// maybeStartHeaderParentDiscovery is the common admission path used by
// catch-up arms and direct target acquisition. It keeps startup/provisional
// modes on their existing full-state path and only walks when the validated
// anchor's ancestry is actually unknown.
func (c *catchupReplayCoordinator) maybeStartHeaderParentDiscovery(target catchupTarget, peerHint uint64) bool {
	if c == nil || c.adaptor == nil || target.seq == 0 ||
		!trustedHeaderDiscoverySource(target.source) {
		return false
	}
	svc := c.adaptor.LedgerService()
	if svc == nil || svc.NeedsInitialSync() || svc.IsFastLoadProvisional() {
		return false
	}
	if c.isBuildingLedger(target.seq) {
		return false
	}
	c.acquisitionMu.Lock()
	activePivotReachesTarget := c.standardReplay.isActive() &&
		c.standardReplay.pivotSeq < target.seq &&
		c.view.Reaches(
			c.standardReplay.pivotSeq,
			c.standardReplay.pivotHash,
			target.hash,
		)
	c.acquisitionMu.Unlock()
	if activePivotReachesTarget {
		return false
	}
	base := c.catchupReplayBase(svc)
	if base == nil || target.seq <= base.Sequence() ||
		target.seq-base.Sequence() > maxForwardDeltaGap ||
		!c.headerDiscoveryNeeded(base, target.seq, target.hash) {
		return false
	}
	if c.invalidFutureLedgerSequence(target.seq) {
		return true
	}
	if peerHint == 0 {
		peerHint = target.peerID
	}
	return c.headerDiscovery.Start(base.Sequence(), base.Hash(), target, peerHint)
}

func (c *catchupReplayCoordinator) heldReplayBase(seq uint32, hash [32]byte) error {
	if c.adaptor == nil || c.adaptor.LedgerService() == nil {
		return errors.New("ledger service is unavailable")
	}
	base, err := c.adaptor.LedgerService().GetLedgerByHash(hash)
	if err != nil || base == nil || base.Sequence() != seq || base.Hash() != hash {
		return errors.New("validated replay base is no longer available")
	}
	return nil
}

func (c *catchupReplayCoordinator) headerChainCommitted(baseSeq uint32, baseHash [32]byte, targetSeq uint32, targetHash [32]byte, chain []header.LedgerHeader, peerID uint64) {
	c.reconcileStandardReplayAfterHeaderDiscovery(baseSeq, baseHash, targetSeq, targetHash, chain)
	// Consume the proven prefix before another moving-head header walk can
	// take over the catch-up arm and starve an otherwise ready replay queue.
	c.refillStandardReplayCollector(peerID)
	c.armCatchupTowardTargetWithPeer(peerID)
}
