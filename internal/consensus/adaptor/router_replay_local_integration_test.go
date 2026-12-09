package adaptor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalReplayReplacementResumesWithoutPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)
	c := f.router.catchupReplay
	completeStandardReplayTestLink(t, f.router, links[0])
	completeStandardReplayTestLink(t, f.router, links[2])
	storeRecoveryLedger(t, f.svc, links[1].ledger)
	c.peersMu.Lock()
	for id := range c.peerStates {
		delete(c.peerStates, id)
	}
	c.peersMu.Unlock()
	_, available := c.resolveAcquisitionPeer(links[1].seq, links[1].hash, 0)
	require.False(t, available)
	requests := len(f.net.calls("RequestLedgerBaseFromPeer"))
	generation := c.standardReplay.generation
	require.True(t, c.reserveStandardReplayReplacement(generation, links[1].seq, links[1].hash, 0, time.Now()))
	drainStandardReplayTestPipeline(t, f.router)
	assert.Nil(t, c.standardReplay.replacement)
	assert.False(t, c.standardReplay.isActive())
	assert.Equal(t, generation, c.standardReplay.generation)
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), requests)
	assert.Equal(t, uint64(2), c.replayPipelineApplied.Load())
	held, err := f.svc.GetLedgerByHash(links[2].hash)
	require.NoError(t, err)
	require.NotNil(t, held)
}

func TestLocalReplayReplacementRequiresCurrentIdentity(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 2)
	armStandardReplayPipeline(t, f, links)
	c := f.router.catchupReplay
	generation, anchor := c.standardReplay.generation, c.standardReplay.anchorHash
	c.peersMu.Lock()
	for id := range c.peerStates {
		delete(c.peerStates, id)
	}
	c.peersMu.Unlock()
	require.True(t, c.reserveStandardReplayReplacement(generation, links[0].seq, links[0].hash, 0, time.Now()))
	replacement := c.standardReplay.replacement
	require.NotNil(t, replacement)
	require.Nil(t, replacement.acquisition)
	storeRecoveryLedger(t, f.svc, links[0].ledger)
	h, state, txs, err := c.localReplayReplacementCandidate(links[0].seq, links[0].hash)
	require.NoError(t, err)
	stale := *replacement
	assert.False(t, c.completeLocalStandardReplayReplacement(generation, &stale, h, state, txs))
	assert.False(t, c.completeLocalStandardReplayReplacement(generation+1, replacement, h, state, txs))
	assert.Equal(t, anchor, c.standardReplay.anchorHash)
	assert.True(t, c.completeLocalStandardReplayReplacement(generation, replacement, h, state, txs))
	assert.Equal(t, links[0].hash, c.standardReplay.anchorHash)
	assert.False(t, c.completeLocalStandardReplayReplacement(generation, replacement, h, state, txs))
}
