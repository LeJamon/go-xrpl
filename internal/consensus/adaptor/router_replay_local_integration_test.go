package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalReplayReplacementAfterMajorityLoss(t *testing.T) {
	all.RegisterAll()
	svc, family := makeBudgetReplayService(t)
	parent := acceptAmendmentVote(t, svc, true)
	svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
	svc.FlushPersists()
	require.Equal(t, parent.Hash(), svc.GetValidatedLedger().Hash())

	loss := acceptAmendmentVote(t, svc, false)
	svc.FlushPersists()
	require.True(t, loss.HasResidentOnlyState())
	require.False(t, loss.IsValidated())
	require.NoError(t, svc.SwitchToPreferredLedger(parent))
	svc.FlushPersists()
	require.Equal(t, parent.Hash(), svc.GetClosedLedger().Hash())
	held, err := svc.GetLedgerByHash(loss.Hash())
	require.NoError(t, err)
	require.True(t, held.HasResidentOnlyState())
	family.FullBelowCache().Bump()

	f := newRouterFixture(t, withService(svc), withReplaySupport())
	c := f.router.catchupReplay
	c.replay.replaySession = replaySession{
		generation: 1,
		phase:      syncPivotReady,
		pivotSeq:   parent.Sequence(),
		pivotHash:  parent.Hash(),
		anchorSeq:  parent.Sequence(),
		anchorHash: parent.Hash(),
		targetSeq:  loss.Sequence(),
		targetHash: loss.Hash(),
		entries:    make(map[uint32]*standardReplayEntry),
	}
	trackCatchupPeer(f.router, 7, loss.Sequence(), loss.Hash())
	require.True(t, c.recovery.reserveReplacement(1, loss.Sequence(), loss.Hash(), 7, time.Now()))
	require.Nil(t, c.replay.replacement)
	require.Equal(t, loss.Hash(), c.replay.anchorHash)
	require.False(t, c.replay.phase.isActive())
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	cache := family.FullBelowCache()
	require.False(t, cache.Has(cache.Generation(), loss.Header().AccountHash))
}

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
