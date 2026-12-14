package adaptor

import (
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
)

// A complete sequence of hashes can still belong to a different branch.
// Check every parent link before skipping header discovery.
func (c *catchupReplayCoordinator) missingParentLinks(base *ledger.Ledger, targetSeq uint32, targetHash [32]byte) bool {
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
	c.lockCommit()
	if !c.replay.phase.isActive() {
		c.unlockCommit()
		return
	}
	if c.replay.phase.isPivotReady() &&
		c.replay.headerDiscoveryCompatibleLocked(baseSeq, baseHash, targetSeq, targetHash) {
		c.unlockCommit()
		return
	}
	reason := "header_discovery_speculative"
	if c.replay.phase.isPivotReady() {
		reason = "header_discovery_conflict"
	}
	retired := c.replay.cancelLocked(reason)
	c.unlockCommit()
	c.replay.retire(retired)
}

func (c *catchupReplayCoordinator) maybeStartHeaderParentDiscovery(target catchupTarget, peerHint uint64) bool {
	if c == nil || c.ledgers == nil || !trustedHeaderDiscoverySource(target.source) {
		return false
	}
	base := c.catchupReplayBase(c.ledgers)
	return c.needsHeaderDiscovery(base, target) && c.startHeaderDiscovery(base, target, peerHint)
}

func (c *catchupReplayCoordinator) needsHeaderDiscovery(base *ledger.Ledger, target catchupTarget) bool {
	if !trustedHeaderDiscoverySource(target.source) || base == nil ||
		target.seq <= base.Sequence() || target.seq-base.Sequence() > maxForwardDeltaGap ||
		c.needsStartupLedgerConfirmation() || c.isBuildingLedger(target.seq) {
		return false
	}
	c.acquisitionMu.Lock()
	covered := c.replay.phase.isActive() && c.replay.pivotSeq < target.seq &&
		c.view.Reaches(c.replay.pivotSeq, c.replay.pivotHash, target.hash)
	c.acquisitionMu.Unlock()
	return !covered && c.missingParentLinks(base, target.seq, target.hash)
}

func (c *catchupReplayCoordinator) startHeaderDiscovery(base *ledger.Ledger, target catchupTarget, peerHint uint64) bool {
	if c.admission.invalidFutureLedgerSequence(target.seq) {
		return true
	}
	if peerHint == 0 {
		peerHint = target.peerID
	}
	return c.headerDiscovery.Start(base.Sequence(), base.Hash(), target, peerHint)
}

func (c *catchupReplayCoordinator) heldReplayBase(seq uint32, hash [32]byte) error {
	if c.ledgers == nil {
		return errors.New("ledger service is unavailable")
	}
	base, err := c.ledgers.GetLedgerByHash(hash)
	if err != nil || base == nil || base.Sequence() != seq || base.Hash() != hash {
		return errors.New("validated replay base is no longer available")
	}
	return nil
}

func (c *catchupReplayCoordinator) headerChainCommitted(baseSeq uint32, baseHash [32]byte, targetSeq uint32, targetHash [32]byte, chain []header.LedgerHeader, peerID uint64) {
	c.replay.reconcileAfterHeaderDiscovery(baseSeq, baseHash, targetSeq, targetHash, chain)
	// Consume the proven prefix before another moving-head header walk can
	// take over the catch-up arm and starve an otherwise ready replay queue.
	c.replay.refill(peerID)
	c.armCatchupTowardTargetWithPeer(peerID)
}
