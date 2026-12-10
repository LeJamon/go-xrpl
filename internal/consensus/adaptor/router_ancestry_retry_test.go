package adaptor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHeaderDiscoveryRepairsEmptyReplayPipelineWithoutAdvancingBase(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	base := f.svc.GetClosedLedger()
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	second := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	newer := buildAlternativeReplaySuccessor(t, second.ledger, time.Second)
	trackCatchupPeer(f.router, 8, newer.seq)
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		phase: standardReplayPivotReady, generation: 9,
		pivotSeq: base.Sequence(), pivotHash: base.Hash(),
		anchorSeq: base.Sequence(), anchorHash: base.Hash(),
		collectSeq: base.Sequence(), collectHash: base.Hash(),
		targetSeq: second.seq, targetHash: second.hash,
		entries:          make(map[uint32]*standardReplayEntry),
		progressSampleAt: time.Now().Add(-3 * time.Minute),
		sampleAnchorSeq:  base.Sequence(), stalledSamples: standardReplayStallWindows,
	}
	startTestHeaderDiscovery(t, f.router, base.Sequence(), second, 7, catchupSourceQuorum)
	f.router.catchupReplay.headerDiscovery.deadline = time.Now().Add(-time.Second)
	f.router.catchupReplay.tickHeaderDiscovery(time.Now())
	require.True(t, f.router.catchupReplay.headerDiscovery.terminal)
	require.False(t, f.router.catchupReplay.headerDiscovery.repairAfter.IsZero())
	// The stall watchdog must let bounded linkage repair finish first.
	require.False(t, f.router.catchupReplay.rebootstrapFrozenPivotIfStalled(time.Now()))
	require.EqualValues(t, 9, f.router.catchupReplay.standardReplay.generation)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))

	f.router.catchupReplay.recordValidationCatchupTarget(newer.seq, newer.hash, 8, catchupSourceQuorum)
	require.True(t, f.router.catchupReplay.startHeaderParentDiscovery(base, newer.seq, newer.hash, 8, catchupSourceQuorum))
	require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "cooldown must prevent a request storm")
	f.router.catchupReplay.headerDiscovery.repairAfter = time.Now().Add(-time.Second)
	f.router.catchupReplay.tickHeaderDiscovery(time.Now())
	require.False(t, f.router.catchupReplay.headerDiscovery.terminal)
	require.EqualValues(t, 1, f.router.catchupReplay.headerDiscovery.repairRound)
	require.Equal(t, second.hash, f.router.catchupReplay.headerDiscovery.targetHash, "repair must not chase the moving head")
	peer := f.router.catchupReplay.headerDiscovery.peerID
	require.NotZero(t, peer)
	sendTestHeaderReply(t, f.router, peer, second)
	sendTestHeaderReply(t, f.router, peer, first)
	entry, found := f.router.catchupReplay.lookupSeqHash(first.seq)
	require.True(t, found)
	require.Equal(t, base.Hash(), entry.parentHash)
	acquisition := f.router.catchupReplay.fetchTracker.Find(first.hash)
	require.NotNil(t, acquisition, "repaired ancestry must refill the empty replay pipeline")
	require.True(t, acquisition.TransactionOnly())
	require.EqualValues(t, 9, f.router.catchupReplay.standardReplay.generation)
	completeStandardReplayTestLink(t, f.router, first)
	completeStandardReplayTestLink(t, f.router, second)
	drainStandardReplayTestPipeline(t, f.router)
	stored, err := f.svc.GetLedgerByHash(second.hash)
	require.NoError(t, err)
	require.NotNil(t, stored, "recovery must actually apply the repaired successors")
	require.Equal(t, second.hash, stored.Hash())
	require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineFallbacks)
}

func TestHeaderDiscoveryRepairBudgetCannotBeResetByMovingTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	newer := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	trackCatchupPeer(f.router, 8, newer.seq)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), first, 7, catchupSourceQuorum)
	f.router.catchupReplay.recordValidationCatchupTarget(newer.seq, newer.hash, 8, catchupSourceQuorum)
	for round := 0; round <= headerDiscoveryMaxRepairs; round++ {
		f.router.catchupReplay.headerDiscovery.deadline = time.Now().Add(-time.Second)
		f.router.catchupReplay.tickHeaderDiscovery(time.Now())
		require.True(t, f.router.catchupReplay.headerDiscovery.terminal)
		if round == headerDiscoveryMaxRepairs {
			require.True(t, f.router.catchupReplay.headerDiscovery.repairAfter.IsZero())
			require.False(t, f.router.catchupReplay.startHeaderParentDiscovery(base, newer.seq, newer.hash, 8, catchupSourceQuorum))
			require.False(t, f.router.catchupReplay.headerDiscoveryRepairPending(time.Now()))
			break
		}
		f.router.catchupReplay.headerDiscovery.repairAfter = time.Now().Add(-time.Second)
		require.True(t, f.router.catchupReplay.startHeaderParentDiscovery(base, newer.seq, newer.hash, 8, catchupSourceQuorum))
		require.Equal(t, first.hash, f.router.catchupReplay.headerDiscovery.targetHash)
	}
	require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1+headerDiscoveryMaxRepairs)
}

func TestHeaderDiscoveryConflictDoesNotReceiveRepairBudget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	target := buildAlternativeReplaySuccessor(t, base, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), target, 7, catchupSourceQuorum)
	f.router.catchupReplay.failHeaderDiscovery(f.router.catchupReplay.headerDiscovery.generation, errHeaderDiscoveryConflict, 7, errHeaderDiscoveryConflict)
	require.True(t, f.router.catchupReplay.headerDiscovery.repairAfter.IsZero())
	require.False(t, f.router.catchupReplay.startHeaderParentDiscovery(base, target.seq, target.hash, 7, catchupSourceQuorum))
	require.False(t, f.router.catchupReplay.headerDiscoveryRepairPending(time.Now()))
}
