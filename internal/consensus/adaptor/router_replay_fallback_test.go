package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplayFallbackHistoryBoundsActiveGenericAcquisitions(t *testing.T) {
	r := newRouterFixture(t).router
	c := r.catchupReplay
	c.acquisitionMu.Lock()
	c.recovery.consensus.targetHash = [32]byte{0xF1, 0}
	c.recovery.consensus.stepHash = [32]byte{0xF1, 1}
	active := make([]*inbound.Ledger, 0, replayFallbackHistoryLimit+8)
	for i := range replayFallbackHistoryLimit + 8 {
		hash := [32]byte{0xF1, byte(i)}
		seq := uint32(i + 100)
		il := inbound.NewGeneric(hash, seq, 1, serveTestLogger())
		c.registry.Track(il)
		active = append(active, il)
		c.registry.requireReplayFullStateLocked(seq, hash)
		require.LessOrEqual(t, len(c.registry.replayFallbackRequired), replayFallbackHistoryLimit)
	}

	assert.Contains(t, c.registry.replayFallbackRequired, c.recovery.consensus.targetHash)
	assert.Contains(t, c.registry.replayFallbackRequired, c.recovery.consensus.stepHash)
	for _, il := range active {
		require.True(t, c.registry.replayNeedsFullStateLocked(il.Hash()), "active fallback must remain protected")
	}

	evicted := active[2]
	require.NotContains(t, c.registry.replayFallbackRequired, evicted.Hash())
	require.True(t, evicted.FullStateRequired())
	joined, created := c.admission.startTransactionOnlyLocked(evicted.Seq(), evicted.Hash(), 1)
	require.False(t, created)
	require.Same(t, evicted, joined)
	assert.False(t, joined.TransactionOnly())
	require.ErrorContains(t, c.admission.startReplayDeltaAcquisition(evicted.Seq(), evicted.Hash(), 1, nil), "requires full-state acquisition")
	assert.False(t, c.registry.deltas.Has(evicted.Hash()))
	c.unlockAcquisition()

	_, _, removed := c.removeInboundAcquisitionWithSession(evicted, evicted.Snapshot(), false)
	require.True(t, removed)
	c.acquisitionMu.Lock()
	require.True(t, c.registry.replayNeedsFullStateLocked(evicted.Hash()), "failed acquisition must retain fallback across retry")
	assert.LessOrEqual(t, len(c.registry.replayFallbackRequired), replayFallbackHistoryLimit)
	retried, created := c.admission.startTransactionOnlyLocked(evicted.Seq(), evicted.Hash(), 1)
	require.False(t, created)
	require.NotNil(t, retried)
	require.NotSame(t, evicted, retried)
	assert.False(t, retried.TransactionOnly())
	c.unlockAcquisition()

	canceled := active[3]
	require.True(t, canceled.FullStateRequired())
	c.acquisitionMu.Lock()
	require.True(t, c.registry.discardInboundAcquisitionLocked(canceled))
	assert.True(t, c.registry.replayNeedsFullStateLocked(canceled.Hash()), "cancellation must retain fallback across retry")
	assert.True(t, c.registry.replayNeedsFullStateLocked(retried.Hash()), "restoring history must preserve other active retries")
	assert.LessOrEqual(t, len(c.registry.replayFallbackRequired), replayFallbackHistoryLimit)
	c.acquisitionMu.Unlock()
	c.retireLegacyAcquisitions([]*inbound.Ledger{canceled})
}

func TestReplayFallbackRetirementDoesNotRestoreCompletedReplacement(t *testing.T) {
	r := newRouterFixture(t).router
	c := r.catchupReplay
	hash := [32]byte{0xF2}
	old := inbound.NewGeneric(hash, 100, 1, serveTestLogger())
	old.RequireFullState()
	c.registry.Track(old)

	c.acquisitionMu.Lock()
	require.True(t, c.registry.discardInboundAcquisitionLocked(old))
	require.True(t, c.registry.replayNeedsFullStateLocked(hash))
	replacement := inbound.NewGeneric(hash, 100, 1, serveTestLogger())
	c.registry.Track(replacement)
	require.True(t, c.registry.RemoveExpectedWithSnapshot(replacement, replacement.Snapshot(), true))
	// The replacement completes before the old acquisition's storage work retires.
	delete(c.registry.replayFallbackRequired, hash)
	c.acquisitionMu.Unlock()

	c.retireLegacyAcquisitions([]*inbound.Ledger{old})
	c.acquisitionMu.Lock()
	assert.False(t, c.registry.replayNeedsFullStateLocked(hash))
	c.acquisitionMu.Unlock()
}

func TestReplayFallbackClearRetainsActiveRequirement(t *testing.T) {
	r := newRouterFixture(t).router
	c := r.catchupReplay
	hash := [32]byte{0xF3}
	il := inbound.NewGeneric(hash, 100, 1, serveTestLogger())
	il.RequireFullState()
	c.registry.Track(il)

	c.ClearFetchInfo()

	c.acquisitionMu.Lock()
	assert.Nil(t, c.registry.Find(hash))
	assert.True(t, c.registry.replayNeedsFullStateLocked(hash))
	c.acquisitionMu.Unlock()
}
