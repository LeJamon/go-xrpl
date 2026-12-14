package adaptor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalReplayReplacementResumesWithoutPeer(t *testing.T) {
	f, links := newArmedReplay(t, 3)
	c := f.router.catchupReplay
	completeStandardReplayTestLink(t, f.router, links[0])
	completeStandardReplayTestLink(t, f.router, links[2])
	storeRecoveryLedger(t, f.svc, links[1].ledger)
	c.view.clearPeers()
	_, available := c.admission.resolveAcquisitionPeer(links[1].seq, links[1].hash, 0)
	require.False(t, available)
	requests := len(f.net.calls("RequestLedgerBaseFromPeer"))
	generation := c.replay.generation
	require.True(t, c.recovery.reserveReplacement(generation, links[1].seq, links[1].hash, 0, time.Now()))
	drainStandardReplayTestPipeline(t, f.router)
	assert.Nil(t, c.replay.replacement)
	assert.False(t, c.replay.phase.isActive())
	assert.Equal(t, generation, c.replay.generation)
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), requests)
	assert.Equal(t, uint64(2), c.replayPipelineApplied.Load())
	held, err := f.svc.GetLedgerByHash(links[2].hash)
	require.NoError(t, err)
	require.NotNil(t, held)
}

func TestLocalReplayReplacementRequiresCurrentIdentity(t *testing.T) {
	f, links := newArmedReplay(t, 2)
	c := f.router.catchupReplay
	generation, anchor := c.replay.generation, c.replay.anchorHash
	c.view.clearPeers()
	require.True(t, c.recovery.reserveReplacement(generation, links[0].seq, links[0].hash, 0, time.Now()))
	replacement := c.replay.replacement
	require.NotNil(t, replacement)
	require.Nil(t, replacement.acquisition)
	storeRecoveryLedger(t, f.svc, links[0].ledger)
	h, state, txs, err := c.recovery.localReplayReplacementCandidate(links[0].seq, links[0].hash)
	require.NoError(t, err)
	stale := *replacement
	assert.False(t, c.recovery.completeLocalReplacement(generation, &stale, h, state, txs))
	assert.False(t, c.recovery.completeLocalReplacement(generation+1, replacement, h, state, txs))
	assert.Equal(t, anchor, c.replay.anchorHash)
	assert.True(t, c.recovery.completeLocalReplacement(generation, replacement, h, state, txs))
	assert.Equal(t, links[0].hash, c.replay.anchorHash)
	assert.False(t, c.recovery.completeLocalReplacement(generation, replacement, h, state, txs))
}
