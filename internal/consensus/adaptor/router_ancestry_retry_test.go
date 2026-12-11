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
	f.router.catchupReplay.headerDiscovery.session.deadline = time.Now().Add(-time.Second)
	f.router.catchupReplay.headerDiscovery.Tick(time.Now())
	require.True(t, f.router.catchupReplay.headerDiscovery.session.terminal)
	require.False(t, f.router.catchupReplay.headerDiscovery.session.repairAfter.IsZero())
	// The stall watchdog must let bounded linkage repair finish first.
	require.False(t, f.router.catchupReplay.rebootstrapFrozenPivotIfStalled(time.Now()))
	require.EqualValues(t, 9, f.router.catchupReplay.standardReplay.generation)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))

	f.router.catchupReplay.recordValidationCatchupTarget(newer.seq, newer.hash, 8, catchupSourceQuorum)
	require.True(t, f.router.catchupReplay.headerDiscovery.Start(base.Sequence(), base.Hash(), quorumTarget(newer), 8))
	require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "cooldown must prevent a request storm")
	f.router.catchupReplay.headerDiscovery.session.repairAfter = time.Now().Add(-time.Second)
	f.router.catchupReplay.headerDiscovery.Tick(time.Now())
	require.False(t, f.router.catchupReplay.headerDiscovery.session.terminal)
	require.EqualValues(t, 1, f.router.catchupReplay.headerDiscovery.session.repairRound)
	require.Equal(t, second.hash, f.router.catchupReplay.headerDiscovery.session.targetHash, "repair must not chase the moving head")
	peer := f.router.catchupReplay.headerDiscovery.session.peerID
	require.NotZero(t, peer)
	sendTestHeaderReply(t, f.router, peer, second)
	sendTestHeaderReply(t, f.router, peer, first)
	entry, found := f.router.catchupReplay.view.SeqHash(first.seq)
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
