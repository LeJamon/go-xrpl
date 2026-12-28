package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFrozenPivotRecoveryDefersAtCapacityAndRetriesOnePendingIntent(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedgerIndex()
	survivorSeq := closed + maxForwardDeltaGap + 1
	survivorHash := [32]byte{0xe1}
	targetSeq := survivorSeq + 2
	targetHash := [32]byte{0xe2}

	r.catchupReplay.startLedgerAcquisition(survivorSeq, survivorHash, 7)
	survivor := r.catchupReplay.registry.Find(survivorHash)
	require.NotNil(t, survivor)
	generation := r.catchupReplay.replay.generation

	assert.False(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(targetSeq, targetHash, 8))
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Same(t, survivor, r.catchupReplay.registry.Find(survivorHash))
	r.catchupReplay.acquisitionMu.Lock()
	assert.Equal(t, frozenPivotPendingIntent{seq: targetSeq, hash: targetHash, peerID: 8}, r.catchupReplay.recovery.pendingFrozenPivot)
	r.catchupReplay.acquisitionMu.Unlock()
	assert.Len(t, sender.legacyCalls(), 1)

	// A terminal acquisition wakeup retries the same intent after the sole
	// provisional full-state slot is released; it does not create generations
	// while the survivor still owns that slot.
	r.catchupReplay.failInboundAcquisition(survivor)
	require.Eventually(t, func() bool {
		r.catchupReplay.acquisitionMu.Lock()
		defer r.catchupReplay.acquisitionMu.Unlock()
		return r.catchupReplay.replay.phase.isActive() &&
			r.catchupReplay.replay.pivotHash == targetHash
	}, progressTimeout, time.Millisecond)
	assert.Equal(t, generation+1, r.catchupReplay.replay.generation)
	assert.NotNil(t, r.catchupReplay.registry.Find(targetHash))
	assert.Len(t, sender.legacyCalls(), 2)
}

func TestFrozenPivotRecoveryAdoptsVerifiedKnownSequenceSurvivor(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	sender.mu.Lock()
	sender.peerSupportsReplay = false
	sender.mu.Unlock()
	closed := svc.GetClosedLedgerIndex()
	pivotSeq := closed + 10
	pivotHash := [32]byte{0xf1}
	successorHash := [32]byte{0xf2}
	targetSeq := pivotSeq + 2
	targetHash := [32]byte{0xf3}
	trackCatchupPeer(r, 8, targetSeq, targetHash)

	r.catchupReplay.recordValidationSeqHash(pivotSeq, pivotHash)
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.admission.admitFullStateLocked(pivotSeq, pivotHash, 7, fullStateAdmissionCatchup)
	r.catchupReplay.unlockAcquisition()
	survivor := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, survivor)
	require.False(t, survivor.TransactionOnly())

	r.catchupReplay.recordAcquiredSeqHash(pivotSeq+1, successorHash, pivotHash)
	r.catchupReplay.recordAcquiredSeqHash(targetSeq, targetHash, successorHash)
	r.catchupReplay.recordValidationCatchupTarget(targetSeq, targetHash, 8, catchupSourceQuorum)

	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(targetSeq, targetHash, 8))
	r.catchupReplay.acquisitionMu.Lock()
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, pivotSeq, r.catchupReplay.replay.pivotSeq)
	assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
	assert.Equal(t, targetSeq, r.catchupReplay.replay.targetSeq)
	assert.Equal(t, targetHash, r.catchupReplay.replay.targetHash)
	r.catchupReplay.acquisitionMu.Unlock()
	assert.Same(t, survivor, r.catchupReplay.registry.Find(pivotHash))
	successor := r.catchupReplay.registry.Find(successorHash)
	require.NotNil(t, successor)
	assert.True(t, successor.TransactionOnly())
	calls := sender.legacyCalls()
	require.Len(t, calls, 3)
	assert.Equal(t, pivotSeq, calls[0].seq)
	assert.Equal(t, pivotHash, calls[0].hash)
	assert.Equal(t, pivotSeq+1, calls[1].seq)
	assert.Equal(t, targetSeq, calls[2].seq)
}

func TestFrozenPivotRecoveryStartsHeaderDiscoveryForUnknownSurvivorAncestry(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedgerIndex()
	pivotSeq := closed + 10
	pivotHash := [32]byte{0xf4}
	targetSeq := pivotSeq + 2
	targetHash := [32]byte{0xf5}

	r.catchupReplay.recordValidationSeqHash(pivotSeq, pivotHash)
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.admission.admitFullStateLocked(pivotSeq, pivotHash, 7, fullStateAdmissionCatchup)
	r.catchupReplay.unlockAcquisition()
	require.NotNil(t, r.catchupReplay.registry.Find(pivotHash))
	r.catchupReplay.recordValidationCatchupTarget(targetSeq, targetHash, 8, catchupSourceQuorum)

	assert.False(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(targetSeq, targetHash, 8))
	discovery := r.catchupReplay.headerDiscovery.session
	require.NotNil(t, discovery)
	assert.Equal(t, targetSeq, discovery.targetSeq)
	assert.Equal(t, targetHash, discovery.targetHash)
	requests := sender.headerRequests()
	require.Len(t, requests, 1)
	assert.Equal(t, targetSeq, requests[0].seq)
	assert.Equal(t, targetHash, requests[0].hash)
	assert.Len(t, sender.legacyCalls(), 1)
}

func TestFullStateAdmissionDefersUnrelatedGenericAcquisition(t *testing.T) {
	r, _, sender, svc := makeRouter(t)
	targetSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	targetHash := [32]byte{0xf6}
	trackCatchupPeer(r, 7, targetSeq, targetHash)
	_, started := r.catchupReplay.admission.startGenericAcquisition(targetHash, targetSeq)
	require.True(t, started)
	generic := r.catchupReplay.registry.Find(targetHash)
	require.NotNil(t, generic)
	require.Equal(t, inbound.ReasonGeneric, generic.Reason())

	r.catchupReplay.acquisitionMu.Lock()
	admission := r.catchupReplay.admission.admitFullStateLocked(
		targetSeq, targetHash, 7, fullStateAdmissionCatchup,
	)
	r.catchupReplay.unlockAcquisition()

	assert.Equal(t, fullStateAdmissionDeferred, admission.outcome)
	assert.Same(t, generic, r.catchupReplay.registry.Find(targetHash))
	assert.Len(t, sender.legacyCalls(), 1)
}

func TestPendingFrozenPivotUsesLatestTrustedTarget(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedgerIndex()
	oldSeq := closed + 10
	oldHash := [32]byte{0xf7}
	newHash := [32]byte{0xf8}

	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.recovery.rememberFrozenPivotPendingLocked(oldSeq, oldHash, 7)
	r.catchupReplay.acquisitionMu.Unlock()
	r.catchupReplay.recordValidationCatchupTarget(oldSeq, newHash, 8, catchupSourceQuorum)

	require.True(t, r.catchupReplay.recovery.retryPendingFrozenPivot())
	r.catchupReplay.acquisitionMu.Lock()
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, oldSeq, r.catchupReplay.replay.targetSeq)
	assert.Equal(t, newHash, r.catchupReplay.replay.targetHash)
	r.catchupReplay.acquisitionMu.Unlock()
	assert.Nil(t, r.catchupReplay.registry.Find(oldHash))
	assert.NotNil(t, r.catchupReplay.registry.Find(newHash))
	assert.Len(t, sender.legacyCalls(), 1)
}

func TestFrozenPivotRecoveryBlocksRegularFullStateDuringActiveSession(t *testing.T) {
	r, _, sender, svc := makeRouter(t)
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0xe3}
	otherHash := [32]byte{0xe4}
	targetHash := [32]byte{0xe5}

	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	generation := r.catchupReplay.replay.generation

	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.replay.phase = syncPivotReady
	r.catchupReplay.replay.targetSeq = pivotSeq + 1
	r.catchupReplay.replay.targetHash = targetHash
	require.True(t, r.catchupReplay.replay.prepareEntriesLocked())
	r.catchupReplay.replay.entries[pivotSeq+1] = &standardReplayEntry{
		generation: r.catchupReplay.replay.generation,
		seq:        pivotSeq + 1,
		hash:       targetHash,
	}
	// A prepared target is still owned by the replay pipeline; a regular
	// validation/consensus caller cannot start a second full-state walk for it.
	r.catchupReplay.admission.admitFullStateLocked(pivotSeq+1, targetHash, 8, fullStateAdmissionCatchup)
	r.catchupReplay.admission.admitFullStateLocked(pivotSeq+1, otherHash, 8, fullStateAdmissionCatchup)
	r.catchupReplay.unlockAcquisition()

	assert.Nil(t, r.catchupReplay.registry.Find(targetHash))
	assert.Nil(t, r.catchupReplay.registry.Find(otherHash))
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.Len(t, sender.legacyCalls(), 1)
}

func TestFrozenPivotReplacementAdmissionExplicitlyBypassesReplayOwner(t *testing.T) {
	r, _, sender, svc := makeRouter(t)
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0xe5}
	replacementHash := [32]byte{0xe6}

	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	r.catchupReplay.acquisitionMu.Lock()
	admission := r.catchupReplay.admission.admitFullStateLocked(pivotSeq+1, replacementHash, 8, fullStateAdmissionReplacement)
	r.catchupReplay.unlockAcquisition()

	assert.Equal(t, fullStateAdmissionStarted, admission.outcome)
	assert.NotNil(t, admission.acquisition)
	assert.NotNil(t, r.catchupReplay.registry.Find(replacementHash))
	assert.Len(t, sender.legacyCalls(), 2)
}

func TestKnownFrozenPivotAdoptionRequiresVerifiedTrustedAncestry(t *testing.T) {
	t.Run("acquired chain to trusted target", func(t *testing.T) {
		r, _, _, svc := makeRouter(t)
		pivotSeq := svc.GetClosedLedgerIndex() + 10
		pivotHash := [32]byte{0xe7}
		targetSeq := pivotSeq + 1
		targetHash := [32]byte{0xe9}

		r.catchupReplay.recordAcquiredSeqHash(targetSeq, targetHash, pivotHash)
		r.catchupReplay.recordValidationCatchupTarget(targetSeq, targetHash, 7, catchupSourceQuorum)

		assert.True(t, r.catchupReplay.view.AcquiredChainReaches(pivotSeq, pivotHash, targetSeq, targetHash))
	})

	t.Run("peer target or missing link is rejected", func(t *testing.T) {
		r, _, _, svc := makeRouter(t)
		pivotSeq := svc.GetClosedLedgerIndex() + 10
		pivotHash := [32]byte{0xea}
		targetSeq := pivotSeq + 2
		targetHash := [32]byte{0xeb}

		// The sequence is nearby, but the intermediate parent link is absent.
		r.catchupReplay.recordAcquiredSeqHash(targetSeq, targetHash, [32]byte{0xec})
		r.catchupReplay.recordCatchupTarget(targetSeq, targetHash, 7)
		assert.False(t, r.catchupReplay.view.AcquiredChainReaches(pivotSeq, pivotHash, targetSeq, targetHash))

		// Even a complete link is not adoptable when the current target is only
		// peer gossip. This uses a fresh coordinator so the target can be reset.
		r2, _, _, svc2 := makeRouter(t)
		pivotSeq2 := svc2.GetClosedLedgerIndex() + 10
		pivotHash2 := [32]byte{0xed}
		targetSeq2 := pivotSeq2 + 1
		targetHash2 := [32]byte{0xee}
		r2.catchupReplay.recordAcquiredSeqHash(targetSeq2, targetHash2, pivotHash2)
		r2.catchupReplay.recordCatchupTarget(targetSeq2, targetHash2, 7)
		assert.False(t, r2.catchupReplay.view.AcquiredChainReaches(pivotSeq2, pivotHash2, targetSeq2, targetHash2))
	})
}

func TestFrozenPivotAncestryDiscoveryDoesNotTrustPeerTarget(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	c := r.catchupReplay
	seq := svc.GetClosedLedgerIndex() + 10
	pivot, target := [32]byte{0x91}, [32]byte{0x92}
	c.startLedgerAcquisitionLegacy(seq, pivot, 7)
	c.recordCatchupTarget(seq+2, target, 7)
	candidate, missingAncestry := c.recovery.knownFrozenPivotCandidate(seq+2, target)
	assert.Nil(t, candidate)
	assert.False(t, missingAncestry)
}

func TestFullStateAdmissionRejectsConflictingKnownSequence(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	c := r.catchupReplay
	seq, hash := svc.GetClosedLedgerIndex()+10, [32]byte{0x93}
	c.recordValidationSeqHash(seq, hash)
	c.startLedgerAcquisitionLegacy(seq, hash, 7)
	original := c.registry.Find(hash)
	require.NotNil(t, original)
	c.recordSeqHash(seq, [32]byte{0x94}, [32]byte{}, false)
	c.recordValidationSeqHash(seq+1, hash)
	c.acquisitionMu.Lock()
	admission := c.admission.admitFullStateLocked(seq+1, hash, 7, fullStateAdmissionCatchup)
	c.unlockAcquisition()
	assert.Equal(t, fullStateAdmissionRejected, admission.outcome)
	assert.Equal(t, seq, original.Seq())
	assert.False(t, c.replay.phase.isActive())
}

func TestPendingFrozenPivotPrefersTrustedTargetOverHigherPendingSequence(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	c := r.catchupReplay
	seq := svc.GetClosedLedgerIndex() + 10
	pendingHash, trustedHash := [32]byte{0x94}, [32]byte{0x95}
	c.acquisitionMu.Lock()
	c.recovery.rememberFrozenPivotPendingLocked(seq+1, pendingHash, 7)
	c.acquisitionMu.Unlock()
	c.recordValidationCatchupTarget(seq, trustedHash, 8, catchupSourceQuorum)
	require.True(t, c.recovery.retryPendingFrozenPivot())
	assert.Equal(t, trustedHash, c.replay.targetHash)
	assert.Nil(t, c.registry.Find(pendingHash))
}
