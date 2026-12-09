package adaptor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type standardReplayTestLink struct {
	response *message.ReplayDeltaResponse
	ledger   *ledger.Ledger
	hash     [32]byte
	seq      uint32
}

func buildStandardReplayTestChain(t *testing.T, r *Router, parent *ledger.Ledger, count int) []standardReplayTestLink {
	t.Helper()
	links := make([]standardReplayTestLink, 0, count)
	for range count {
		response, child, hash, seq := buildSuccessorAgainstParent(t, parent)
		r.catchupReplay.recordSeqHash(seq, hash, parent.Hash(), true)
		links = append(links, standardReplayTestLink{response: response, ledger: child, hash: hash, seq: seq})
		parent = child
	}
	return links
}

func buildAlternativeReplaySuccessor(t *testing.T, parent *ledger.Ledger, salt time.Duration) standardReplayTestLink {
	t.Helper()
	closeTime := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC).
		Add(time.Duration(parent.Sequence()) * time.Second).
		Add(salt)
	child, err := ledger.NewOpen(parent, closeTime)
	require.NoError(t, err)
	require.NoError(t, child.Close(closeTime, 0))
	h := child.Header()
	return standardReplayTestLink{
		response: &message.ReplayDeltaResponse{
			LedgerHash:   h.Hash[:],
			LedgerHeader: header.AddRaw(h, false),
		},
		ledger: child,
		hash:   h.Hash,
		seq:    h.LedgerIndex,
	}
}

func completeStandardReplayTestLink(t *testing.T, r *Router, link standardReplayTestLink) {
	t.Helper()
	il := r.catchupReplay.fetchTracker.Find(link.hash)
	require.NotNil(t, il)
	require.True(t, il.TransactionOnly())
	require.NoError(t, il.GotBase([]message.LedgerNode{
		{NodeData: link.response.LedgerHeader},
		{NodeData: []byte{1}},
	}))
	require.True(t, il.IsComplete())
	r.catchupReplay.completeInboundLedger(il)
}

func drainStandardReplayTestPipeline(t *testing.T, r *Router) {
	t.Helper()
	maxDrains := len(r.catchupReplay.standardReplay.entries) + 1
	for drains := 0; r.catchupReplay.standardReplay.isApplying(); drains++ {
		require.Less(t, drains, maxDrains, "replay drain did not finish")
		select {
		case <-r.catchupReplay.standardReplayDrainWake:
			r.catchupReplay.drainStandardReplayPipeline()
		default:
			require.FailNow(t, "replay apply batch did not reschedule through the router loop")
		}
	}
}

func armStandardReplayTestPipeline(
	t *testing.T,
	r *Router,
	a *Adaptor,
	sender *recordingSender,
	links []standardReplayTestLink,
) {
	t.Helper()
	require.NotEmpty(t, links)
	sender.mu.Lock()
	sender.peerSupportsReplay = false
	sender.mu.Unlock()
	trackCatchupPeer(r, 7, links[len(links)-1].seq, links[len(links)-1].hash)
	require.NoError(t, a.RequestLedger(consensus.LedgerID(links[len(links)-1].hash)))
}

func armStandardReplayPipeline(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
	t.Helper()
	require.NotEmpty(t, links)
	f.net.peerSupportsReplay = func(uint64) bool { return false }
	trackCatchupPeer(f.router, 7, links[len(links)-1].seq, links[len(links)-1].hash)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(links[len(links)-1].hash)))
}

func failStandardReplayAvailabilityAt(t *testing.T, c *catchupReplayCoordinator, il *inbound.Ledger, at time.Time) {
	t.Helper()
	retirement, _, removed := c.removeInboundAcquisitionWithSession(il, il.Snapshot(), false)
	require.True(t, removed)
	c.retireStandardReplay(retirement)
	require.True(t, c.failStandardReplayPipelineEntryAt(il, standardReplayFailureAvailability, at))
}

func TestStandardReplayPipelineAppliesReadySuccessorsInOrder(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 3)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(links[len(links)-1].hash)))
	assert.Equal(t, links[0].hash, f.router.catchupReplay.consensusRecovery.stepHash)

	completeStandardReplayTestLink(t, f.router, links[2])
	completeStandardReplayTestLink(t, f.router, links[1])
	for _, link := range links {
		stored, _ := f.svc.GetLedgerByHash(link.hash)
		assert.Nil(t, stored)
	}
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint32(2), metrics.ReplayPipelineReadyDepth)
	assert.Equal(t, links[0].seq, metrics.ReplayPipelineHeadSeq)
	assert.False(t, f.router.catchupReplay.standardReplay.headBlockedAt.IsZero())

	completeStandardReplayTestLink(t, f.router, links[0])
	drainStandardReplayTestPipeline(t, f.router)
	for _, link := range links {
		stored, lookupErr := f.svc.GetLedgerByHash(link.hash)
		require.NoError(t, lookupErr)
		require.NotNil(t, stored)
		assert.Equal(t, link.seq, stored.Sequence())
	}
	metrics = f.router.FastSyncMetrics()
	assert.Equal(t, uint64(3), metrics.ReplayPipelineReady)
	assert.Equal(t, uint64(3), metrics.ReplayPipelineApplied)
	assert.Zero(t, metrics.ReplayPipelineDepth)
	assert.Zero(t, metrics.ReplayPipelineReadyDepth)
}

func TestStandardReplayReplacesFullStateSuccessor(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	old, created := f.router.catchupReplay.fetchTracker.GetOrCreate(links[0].hash, func() *inbound.Ledger {
		return inbound.New(links[0].hash, links[0].seq, 7, f.router.logger, f.router.catchupReplay.acquisitionOpts()...)
	})
	require.True(t, created)
	require.False(t, old.TransactionOnly())
	armStandardReplayPipeline(t, f, links)
	replacement := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, replacement)
	require.NotSame(t, old, replacement)
	require.True(t, replacement.TransactionOnly())
	// A late completion/removal from the retired walker cannot erase replay.
	require.False(t, f.router.catchupReplay.fetchTracker.DiscardExpected(old))
	for _, link := range links {
		completeStandardReplayTestLink(t, f.router, link)
	}
	// A slow apply exhausts the batch budget and yields the remaining
	// successors to the router loop, which this test drives by hand.
	drainStandardReplayTestPipeline(t, f.router)
	require.Equal(t, uint64(3), f.router.catchupReplay.replayPipelineApplied.Load())
}

func TestStandardReplayPipelineYieldsAfterBoundedApplyBatch(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), standardReplayApplyBatch+1)
	armStandardReplayPipeline(t, f, links)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), standardReplayApplyBatch)

	// Make the whole resident window ready before completing its head. The
	// head completion then enters one apply call with a full batch available.
	for i := 1; i < standardReplayApplyBatch; i++ {
		completeStandardReplayTestLink(t, f.router, links[i])
	}
	completeStandardReplayTestLink(t, f.router, links[0])

	metrics := f.router.FastSyncMetrics()
	// The time budget may yield before the count limit on a busy runner.
	require.Positive(t, metrics.ReplayPipelineApplied)
	require.LessOrEqual(t, metrics.ReplayPipelineApplied, uint64(standardReplayApplyBatch))
	require.True(t, f.router.catchupReplay.standardReplay.isActive())
	require.True(t, f.router.catchupReplay.standardReplay.isApplying())
	require.Len(t, f.router.catchupReplay.standardReplayDrainWake, 1,
		"a ready replay batch must reschedule through the router loop before continuing")
	require.NotNil(t, f.router.catchupReplay.fetchTracker.Find(links[standardReplayApplyBatch].hash),
		"collector refill must continue while the applier yields")
}

func TestStandardReplayPipelineBoundsAndRefillsWindow(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), standardReplayPipelineWindow+2)
	armStandardReplayPipeline(t, f, links)

	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), standardReplayPipelineWindow)
	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[standardReplayPipelineWindow].hash))
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint32(standardReplayPipelineWindow), metrics.ReplayPipelineDepth)
	assert.Equal(t, uint32(standardReplayPipelineWindow), metrics.ReplayPipelineWindow)

	completeStandardReplayTestLink(t, f.router, links[0])
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), standardReplayPipelineWindow+1)
	require.NotNil(t, f.router.catchupReplay.fetchTracker.Find(links[standardReplayPipelineWindow].hash))
	metrics = f.router.FastSyncMetrics()
	assert.Equal(t, uint64(standardReplayPipelineWindow+1), metrics.ReplayPipelineRequested)
	assert.Equal(t, uint32(standardReplayPipelineWindow), metrics.ReplayPipelineDepth)
}

func TestStandardReplayHeadProgressSurvivesFutureMemoryQuota(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)

	parentBudget := shamap.NewAcquisitionBudget(4 << 30)
	f.router.SetAcquisitionMemoryBudget(4<<30, parentBudget)
	budget := f.router.catchupReplay.acquisitionMemory
	require.NotNil(t, budget)

	const chunk = uint64(1 << 20)
	var held uint64
	for budget.TryReserveReplay(chunk) {
		held += chunk
	}
	require.NotZero(t, held)

	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 2)
	armStandardReplayPipeline(t, f, links)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1, "future replay data at quota must not consume head admission")

	completeStandardReplayTestLink(t, f.router, links[0])
	drainStandardReplayTestPipeline(t, f.router)
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint64(1), metrics.ReplayPipelineApplied)
	assert.Zero(t, metrics.ReplayPipelineFallbacks)
	f.router.catchupReplay.acquisitionMu.Lock()
	assert.Equal(t, links[0].seq, f.router.catchupReplay.standardReplay.anchorSeq)
	f.router.catchupReplay.acquisitionMu.Unlock()

	budget.ReleaseReplay(held)
	f.router.catchupReplay.notifyAcquisitionMemoryAvailable()
	require.NotNil(t, f.router.catchupReplay.fetchTracker.Find(links[1].hash),
		"collector admission must retry after future replay capacity returns")

	f.router.catchupReplay.acquisitionMu.Lock()
	identity := f.router.catchupReplay.standardReplayIdentityLocked()
	f.router.catchupReplay.acquisitionMu.Unlock()
	_, canceled := f.router.catchupReplay.cancelStandardReplayPipelineIdentity(identity, "test_cleanup")
	require.True(t, canceled)
	require.True(t, budget.Close())
	require.True(t, parentBudget.Close())
}

func TestStandardReplayMemoryWakeObservesParentRelease(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parentBudget := shamap.NewAcquisitionBudget(4 << 30)
	require.NoError(t, f.router.SetAcquisitionMemoryBudget(4<<30, parentBudget))
	budget := f.router.catchupReplay.acquisitionMemory
	const protected = uint64(512 << 20)
	const held = uint64(4<<30) - protected
	require.True(t, parentBudget.TryReserve(held))

	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		phase:           standardReplayPivotReady,
		anchorSeq:       1,
		memoryWait:      true,
		memoryWaitKind:  standardReplayMemoryWaitProcessing,
		memoryWaitBytes: standardReplayProcessingBytes,
		entries: map[uint32]*standardReplayEntry{
			2: {seq: 2, readyAt: time.Now()},
		},
	}
	f.router.catchupReplay.installStandardReplayMemoryWake()
	parentBudget.Release(held)
	f.router.catchupReplay.notifyAcquisitionMemoryAvailable()
	require.Len(t, f.router.catchupReplay.standardReplayDrainWake, 1)

	f.router.catchupReplay.acquisitionMu.Lock()
	identity := f.router.catchupReplay.standardReplayIdentityLocked()
	f.router.catchupReplay.acquisitionMu.Unlock()
	_, canceled := f.router.catchupReplay.cancelStandardReplayPipelineIdentity(identity, "test_cleanup")
	require.True(t, canceled)
	require.True(t, budget.Close())
	require.True(t, parentBudget.Close())
}

func TestStandardReplayFutureMemoryWaitDoesNotStarveReadyHead(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parentBudget := shamap.NewAcquisitionBudget(64 << 20)
	require.NoError(t, f.router.SetAcquisitionMemoryBudget(20<<20, parentBudget))
	c := f.router.catchupReplay
	future, admitted := c.reserveStandardReplayEntryMemory(false)
	require.True(t, admitted)
	head, admitted := c.reserveStandardReplayEntryMemory(true)
	require.True(t, admitted)

	txMap := shamap.New(shamap.TypeTransaction)
	require.NoError(t, txMap.Put([32]byte{1}, make([]byte, 10<<20)))
	required := standardReplayTransactionMapBytes(txMap)
	require.Greater(t, required, future.payloadBytes)

	const generation = uint64(1)
	c.standardReplay = standardReplayPipeline{
		generation:       generation,
		phase:            standardReplayPivotReady,
		anchorSeq:        0,
		targetSeq:        2,
		memoryFutureWait: true,
		entries: map[uint32]*standardReplayEntry{
			1: {generation: generation, seq: 1, readyAt: time.Now(), replayMemory: head},
			2: {
				generation:          generation,
				seq:                 2,
				txMap:               txMap,
				replayMemory:        future,
				replayPayloadBytes:  required,
				replayMemoryPending: true,
			},
		},
	}
	c.installStandardReplayMemoryWake()
	c.notifyAcquisitionMemoryAvailable()
	require.Len(t, c.standardReplayDrainWake, 1,
		"a future top-up wait must still wake a ready head")

	c.acquisitionMu.Lock()
	assert.True(t, c.standardReplay.entries[2].replayMemoryPending)
	assert.False(t, c.standardReplay.memoryWait,
		"future retry state must not globally block the ready head")
	assert.True(t, c.standardReplay.memoryFutureWait,
		"future retry state must survive while the ready head drains")
	identity := c.standardReplayIdentityLocked()
	c.acquisitionMu.Unlock()
	_, canceled := c.cancelStandardReplayPipelineIdentity(identity, "test_cleanup")
	require.True(t, canceled)
	require.True(t, c.acquisitionMemory.Close())
	require.True(t, parentBudget.Close())
}

func TestStandardReplayPipelineAdvancesPastHeldSuccessor(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	storeRecoveryLedger(t, f.svc, links[0].ledger)
	armStandardReplayPipeline(t, f, links)

	require.Equal(t, []netCall{
		{method: "RequestLedgerBaseFromPeer", peer: 7, hash: links[1].hash, seq: links[1].seq},
		{method: "RequestLedgerBaseFromPeer", peer: 7, hash: links[2].hash, seq: links[2].seq},
	}, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Equal(t, links[0].seq, f.router.catchupReplay.standardReplay.anchorSeq)
	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[0].hash))
}

func TestStandardReplayPipelineCompletesAllLocalTargetWithoutNetwork(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	for _, link := range links {
		storeRecoveryLedger(t, f.svc, link.ledger)
	}
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f.router.engine = engine
	f.router.catchupReplay.engine = f.router.engine
	armStandardReplayPipeline(t, f, links)

	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.False(t, f.router.catchupReplay.standardReplay.isActive())
	assert.Equal(t, [32]byte{}, f.router.catchupReplay.consensusRecovery.targetHash)
	assert.Equal(t, []consensus.LedgerID{consensus.LedgerID(links[2].hash)}, engine.getLedgers())
}

func TestStandardReplayPipelineAcquiresRecoveryHashAtBuildingSequence(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	f.router.engine = &mockEngine{buildingSeq: links[0].seq}
	f.router.catchupReplay.engine = f.router.engine
	armStandardReplayPipeline(t, f, links)

	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), len(links))
	assert.True(t, f.router.catchupReplay.standardReplay.isActive())
	assert.Equal(t, links[0].hash, f.router.catchupReplay.consensusRecovery.stepHash)
}

func TestStandardReplayPipelineCancelsSupersededFork(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	closed := f.svc.GetClosedLedger()
	oldLinks := buildStandardReplayTestChain(t, f.router, closed, 3)
	armStandardReplayPipeline(t, f, oldLinks)
	stale := f.router.catchupReplay.fetchTracker.Find(oldLinks[0].hash)
	require.NotNil(t, stale)

	newLinks := make([]standardReplayTestLink, 0, 3)
	parent := closed
	for i := 1; i <= 3; i++ {
		link := buildAlternativeReplaySuccessor(t, parent, time.Duration(i)*time.Minute)
		f.router.catchupReplay.recordSeqHash(link.seq, link.hash, parent.Hash(), true)
		newLinks = append(newLinks, link)
		parent = link.ledger
	}
	trackCatchupPeer(f.router, 7, newLinks[len(newLinks)-1].seq)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(newLinks[len(newLinks)-1].hash)))

	for _, link := range oldLinks {
		assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
	}
	for _, link := range newLinks {
		require.NotNil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
	}
	require.ErrorIs(t, stale.GotBase([]message.LedgerNode{
		{NodeData: oldLinks[0].response.LedgerHeader},
		{NodeData: []byte{1}},
	}), context.Canceled)
	f.router.catchupReplay.completeInboundLedger(stale)
	stored, _ := f.svc.GetLedgerByHash(oldLinks[0].hash)
	assert.Nil(t, stored)
	assert.GreaterOrEqual(t, f.router.FastSyncMetrics().ReplayPipelineDiscarded, uint64(len(oldLinks)))
}

func TestStandardReplayPipelineDefersUnrelatedFullStateAcquisition(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), standardReplayPipelineWindow)
	armStandardReplayPipeline(t, f, links)

	fullStateHash := [32]byte{0xfa, 0x57}
	f.router.catchupReplay.acquisitionMu.Lock()
	require.True(t, f.router.catchupReplay.canAdmitCatchupLocked(fullStateHash, maxConcurrentCatchup))
	f.router.catchupReplay.startLedgerAcquisitionLegacyLocked(links[len(links)-1].seq+1, fullStateHash, 7)
	f.router.catchupReplay.acquisitionMu.Unlock()
	fullState := f.router.catchupReplay.fetchTracker.Find(fullStateHash)
	assert.Nil(t, fullState)
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), len(links))
}

func TestStandardReplayPipelineReplacesRedundantFullStateAcquisition(t *testing.T) {
	f := newRouterFixture(t, withHeaderRequests())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	trackCatchupPeer(f.router, 7, links[len(links)-1].seq)

	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.startLedgerAcquisitionLegacyLocked(links[0].seq, links[0].hash, 7)
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(links[len(links)-1].hash)))

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	assert.True(t, head.TransactionOnly())
	assert.True(t, f.router.catchupReplay.standardReplay.isActive())
	for _, link := range links[1:] {
		require.NotNil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
		assert.True(t, f.router.catchupReplay.fetchTracker.Find(link.hash).TransactionOnly())
	}
}

func TestStandardReplayPipelineParksUnavailableHeadForBoundedRetries(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.acquisitionMu.Lock()
	generation := f.router.catchupReplay.standardReplay.generation
	anchorSeq := f.router.catchupReplay.standardReplay.anchorSeq
	anchorHash := f.router.catchupReplay.standardReplay.anchorHash
	f.router.catchupReplay.acquisitionMu.Unlock()
	now := time.Now()
	for range 6 {
		now = now.Add(4 * time.Second)
		require.Equal(t, inbound.TimerEscalate, head.OnTimer(now))
		f.router.catchupReplay.escalateAcquisition(head)
	}
	now = now.Add(4 * time.Second)
	require.Equal(t, inbound.TimerFailed, head.OnTimer(now))
	f.router.catchupReplay.failInboundAcquisition(head)

	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[0].hash))
	f.router.catchupReplay.acquisitionMu.Lock()
	entry := f.router.catchupReplay.standardReplay.entries[links[0].seq]
	require.NotNil(t, entry)
	assert.True(t, entry.availabilityPending)
	assert.False(t, entry.availabilityExhausted)
	assert.False(t, entry.failed)
	assert.Equal(t, generation, f.router.catchupReplay.standardReplay.generation)
	assert.Equal(t, anchorSeq, f.router.catchupReplay.standardReplay.anchorSeq)
	assert.Equal(t, anchorHash, f.router.catchupReplay.standardReplay.anchorHash)
	f.router.catchupReplay.acquisitionMu.Unlock()
	for _, link := range links[1:] {
		assert.NotNil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
	}
	metrics := f.router.FastSyncMetrics()
	assert.Zero(t, metrics.ReplayPipelineFallbacks)
	assert.Equal(t, uint64(7), metrics.ReplayPipelineRetried)
	assert.Zero(t, metrics.ReplayPipelineDiscarded)
	f.router.catchupReplay.acquisitionMu.Lock()
	entry.availabilityNextRetryAt = time.Time{}
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.Equal(t, standardReplayAvailabilityRetryWaiting,
		f.router.catchupReplay.retryStandardReplayAvailability(time.Now()),
		"peer scarcity must park the head without consuming an attempt")
	f.router.catchupReplay.acquisitionMu.Lock()
	assert.Zero(t, entry.availabilityRetries)
	f.router.catchupReplay.acquisitionMu.Unlock()

	for i, peerID := range []uint64{8, 9, 10} {
		f.net.selectLedgerPeers = selectLedgerPeersFrom(peerID)
		f.router.catchupReplay.acquisitionMu.Lock()
		entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
		entry.availabilityNextRetryAt = time.Time{}
		f.router.catchupReplay.acquisitionMu.Unlock()
		require.Equal(t, standardReplayAvailabilityRetryStarted,
			f.router.catchupReplay.retryStandardReplayAvailability(time.Now()))
		retry := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
		require.NotNil(t, retry)
		require.True(t, retry.TransactionOnly())
		f.router.catchupReplay.failInboundAcquisition(retry)
		f.router.catchupReplay.acquisitionMu.Lock()
		entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
		if i < 2 {
			assert.True(t, entry.availabilityPending)
			assert.False(t, entry.availabilityExhausted)
		} else {
			assert.False(t, entry.availabilityPending)
			assert.True(t, entry.availabilityExhausted)
		}
		f.router.catchupReplay.acquisitionMu.Unlock()
	}

	_, seq, hash, _, exhausted := f.router.catchupReplay.standardReplayAvailabilityExhaustedState()
	assert.True(t, exhausted)
	assert.Equal(t, links[0].seq, seq)
	assert.Equal(t, links[0].hash, hash)
	assert.Zero(t, f.router.FastSyncMetrics().ReplayPipelineFallbacks)
	assert.Equal(t, generation, f.router.catchupReplay.standardReplay.generation)
	assert.Equal(t, anchorSeq, f.router.catchupReplay.standardReplay.anchorSeq)
	assert.Equal(t, anchorHash, f.router.catchupReplay.standardReplay.anchorHash)
	for _, link := range links[1:] {
		assert.NotNil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
	}
}

func TestStandardReplayAvailabilityRetryPrioritizesActionableHead(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	// A future timeout is parked while the first successor is still the
	// actionable head. Completing a prepared future does not make it eligible
	// for a retry ahead of that head.
	completeStandardReplayTestLink(t, f.router, links[1])
	future := f.router.catchupReplay.fetchTracker.Find(links[2].hash)
	require.NotNil(t, future)
	f.router.catchupReplay.failInboundAcquisition(future)
	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)
	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.standardReplay.entries[links[2].seq].availabilityNextRetryAt = time.Time{}
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[2].hash))
	assert.Equal(t, standardReplayAvailabilityRetryNone,
		f.router.catchupReplay.retryStandardReplayAvailability(time.Now()))
	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[2].hash))

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.failInboundAcquisition(head)
	f.router.catchupReplay.acquisitionMu.Lock()
	entry := f.router.catchupReplay.standardReplay.entries[links[0].seq]
	entry.availabilityDeadlineAt = time.Now().Add(standardReplayAvailabilityWaitWindow)
	entry.availabilityNextRetryAt = time.Time{}
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(time.Now()))
	retriedHead := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, retriedHead)
	assert.True(t, retriedHead.TransactionOnly())
	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[2].hash))
	f.router.catchupReplay.acquisitionMu.Lock()
	assert.True(t, f.router.catchupReplay.standardReplay.entries[links[2].seq].availabilityPending)
	f.router.catchupReplay.acquisitionMu.Unlock()
}

func TestStandardReplayFutureAvailabilityWaitStartsWhenHeadIsActionable(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	future := f.router.catchupReplay.fetchTracker.Find(links[2].hash)
	require.NotNil(t, future)
	f.router.catchupReplay.failInboundAcquisition(future)
	f.router.catchupReplay.acquisitionMu.Lock()
	futureEntry := f.router.catchupReplay.standardReplay.entries[links[2].seq]
	assert.True(t, futureEntry.availabilityPending)
	assert.Zero(t, futureEntry.availabilityDeadlineAt)
	f.router.catchupReplay.acquisitionMu.Unlock()

	late := time.Now().Add(2 * standardReplayAvailabilityWaitWindow)
	assert.Equal(t, standardReplayAvailabilityRetryNone,
		f.router.catchupReplay.retryStandardReplayAvailability(late))
	f.router.catchupReplay.acquisitionMu.Lock()
	assert.True(t, futureEntry.availabilityPending)
	assert.False(t, futureEntry.availabilityExhausted)
	assert.Zero(t, futureEntry.availabilityDeadlineAt)
	f.router.catchupReplay.acquisitionMu.Unlock()

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.failInboundAcquisition(head)
	assert.Equal(t, standardReplayAvailabilityRetryWaiting,
		f.router.catchupReplay.retryStandardReplayAvailability(late))
	f.router.catchupReplay.acquisitionMu.Lock()
	headEntry := f.router.catchupReplay.standardReplay.entries[links[0].seq]
	assert.True(t, headEntry.availabilityPending)
	assert.False(t, headEntry.availabilityExhausted)
	assert.True(t, late.Before(headEntry.availabilityDeadlineAt))
	f.router.catchupReplay.acquisitionMu.Unlock()
}

func TestStandardReplayAvailabilityRetryReusesTriedPeerAfterFreshChoice(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.failInboundAcquisition(head)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(7, 8)
	f.router.catchupReplay.acquisitionMu.Lock()
	entry := f.router.catchupReplay.standardReplay.entries[links[0].seq]
	now := time.Now()
	entry.availabilityDeadlineAt = now.Add(standardReplayAvailabilityWaitWindow)
	entry.availabilityNextRetryAt = now.Add(-time.Second)
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(now))
	retry := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, retry)
	assert.Equal(t, uint64(8), retry.PeerID(), "a fresh peer should be preferred")
	f.router.catchupReplay.failInboundAcquisition(retry)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)
	f.router.catchupReplay.acquisitionMu.Lock()
	entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
	now = time.Now()
	entry.availabilityNextRetryAt = now.Add(-time.Second)
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(now))
	retry = f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, retry)
	assert.Equal(t, uint64(8), retry.PeerID(), "a previously tried peer remains a bounded fallback")
}

func TestStandardReplayAvailabilityRetryBackoffBoundaries(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.failInboundAcquisition(head)
	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)

	t0 := time.Now()
	assert.Equal(t, standardReplayAvailabilityRetryWaiting,
		f.router.catchupReplay.retryStandardReplayAvailability(t0))
	f.router.catchupReplay.acquisitionMu.Lock()
	entry := f.router.catchupReplay.standardReplay.entries[links[0].seq]
	firstDue := entry.availabilityNextRetryAt
	assert.Equal(t, t0.Add(time.Second), firstDue)
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.Equal(t, standardReplayAvailabilityRetryWaiting,
		f.router.catchupReplay.retryStandardReplayAvailability(firstDue.Add(-time.Nanosecond)))
	assert.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(firstDue))
	first := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, first)
	failStandardReplayAvailabilityAt(t, f.router.catchupReplay, first, firstDue)

	f.router.catchupReplay.acquisitionMu.Lock()
	entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
	secondDue := entry.availabilityNextRetryAt
	assert.Equal(t, firstDue.Add(2*time.Second), secondDue)
	f.router.catchupReplay.acquisitionMu.Unlock()
	f.net.selectLedgerPeers = selectLedgerPeersFrom(9)
	assert.Equal(t, standardReplayAvailabilityRetryWaiting,
		f.router.catchupReplay.retryStandardReplayAvailability(secondDue.Add(-time.Nanosecond)))
	assert.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(secondDue))
	second := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, second)
	failStandardReplayAvailabilityAt(t, f.router.catchupReplay, second, secondDue)

	f.router.catchupReplay.acquisitionMu.Lock()
	entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
	thirdDue := entry.availabilityNextRetryAt
	assert.Equal(t, secondDue.Add(4*time.Second), thirdDue)
	f.router.catchupReplay.acquisitionMu.Unlock()
	f.net.selectLedgerPeers = selectLedgerPeersFrom(10)
	assert.Equal(t, standardReplayAvailabilityRetryWaiting,
		f.router.catchupReplay.retryStandardReplayAvailability(thirdDue.Add(-time.Nanosecond)))
	assert.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(thirdDue))
	third := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, third)
	failStandardReplayAvailabilityAt(t, f.router.catchupReplay, third, thirdDue)

	f.router.catchupReplay.acquisitionMu.Lock()
	entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
	assert.True(t, entry.availabilityExhausted)
	assert.Zero(t, entry.availabilityNextRetryAt)
	f.router.catchupReplay.acquisitionMu.Unlock()
}

func TestStandardReplayAvailabilityRetryRejectsStaleFailure(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	old := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, old)
	f.router.catchupReplay.failInboundAcquisition(old)
	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)
	f.router.catchupReplay.acquisitionMu.Lock()
	entry := f.router.catchupReplay.standardReplay.entries[links[0].seq]
	entry.availabilityDeadlineAt = time.Now().Add(standardReplayAvailabilityWaitWindow)
	entry.availabilityNextRetryAt = time.Time{}
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.Equal(t, standardReplayAvailabilityRetryStarted,
		f.router.catchupReplay.retryStandardReplayAvailability(time.Now()))

	f.router.catchupReplay.acquisitionMu.Lock()
	entry = f.router.catchupReplay.standardReplay.entries[links[0].seq]
	retry := entry.acquisition
	require.NotNil(t, retry)
	assert.NotSame(t, old, retry)
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.False(t, f.router.catchupReplay.failStandardReplayPipelineEntry(old, standardReplayFailureAvailability))
	f.router.catchupReplay.acquisitionMu.Lock()
	assert.Same(t, retry, f.router.catchupReplay.standardReplay.entries[links[0].seq].acquisition)
	assert.True(t, f.router.catchupReplay.standardReplay.entries[links[0].seq].availabilityRetrying)
	f.router.catchupReplay.acquisitionMu.Unlock()
}

func TestReplayFaultBlocksMismatchFallback(t *testing.T) {
	for _, mode := range []string{"pipeline", "standard", "delta"} {
		t.Run(mode, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			_, err := f.svc.AcceptLedger(context.Background())
			require.NoError(t, err)
			parent := f.svc.GetClosedLedger()
			_, child, _, _ := buildSuccessorAgainstParent(t, parent)
			state, err := child.StateMapSnapshot()
			require.NoError(t, err)
			state, err = state.SnapshotMutable()
			require.NoError(t, err)
			// Model a peer state change that the local transaction replay cannot derive.
			require.NoError(t, state.Put([32]byte{0x42}, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}))
			h := child.Header()
			h.AccountHash, err = state.Hash()
			require.NoError(t, err)
			h.Hash = header.CalculateHash(h)
			child, err = ledger.NewFromHeader(h, state, shamap.New(shamap.TypeTransaction), parent.Fees())
			require.NoError(t, err)
			first := standardReplayTestLink{
				response: &message.ReplayDeltaResponse{LedgerHash: h.Hash[:], LedgerHeader: header.AddRaw(h, false)},
				ledger:   child, hash: h.Hash, seq: h.LedgerIndex,
			}
			f.router.catchupReplay.recordSeqHash(first.seq, first.hash, parent.Hash(), true)
			links := append([]standardReplayTestLink{first}, buildStandardReplayTestChain(t, f.router, child, 2)...)
			var pipelineFallbacks uint64
			switch mode {
			case "pipeline":
				armStandardReplayPipeline(t, f, links)
				completeStandardReplayTestLink(t, f.router, first)
				pipelineFallbacks = 1
			case "standard":
				armStandardReplayPipeline(t, f, links[:1])
				completeStandardReplayTestLink(t, f.router, first)
			case "delta":
				trackCatchupPeer(f.router, 7, first.seq, first.hash)
				require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(first.hash)))
				payload, err := message.Encode(first.response)
				require.NoError(t, err)
				f.router.handleReplayDeltaResponse(&peermanagement.InboundMessage{
					PeerID: 7, Type: message.TypeReplayDeltaResponse, Payload: payload,
				})
			}
			f.net.peerSupportsReplay = func(uint64) bool { return false }
			trackCatchupPeer(f.router, 7, links[2].seq, links[2].hash)
			require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(links[2].hash)))
			require.True(t, f.svc.ReplayBlocked())
			require.Nil(t, f.router.catchupReplay.fetchTracker.Find(first.hash))
			require.Equal(t, pipelineFallbacks, f.router.FastSyncMetrics().ReplayPipelineFallbacks)
			for range 3 {
				f.router.catchupReplay.ensureCatchupAcquisition(links[2].seq, links[2].hash, 7)
				f.router.catchupReplay.armConsensusCatchup()
				require.Nil(t, f.router.catchupReplay.fetchTracker.Find(first.hash))
				require.True(t, f.svc.ReplayBlocked())
			}
			require.Same(t, parent, f.svc.GetClosedLedger())
			_, err = f.svc.GetLedgerByHash(first.hash)
			require.Error(t, err)
			require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineApplied)
		})
	}
}

func TestStandardReplayPipelineDefersFailedEntryUntilFrozenPivotReady(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.standardReplay.phase = standardReplayAcquiringPivot
	generation := f.router.catchupReplay.standardReplay.generation
	pivotSeq := f.router.catchupReplay.standardReplay.anchorSeq
	f.router.catchupReplay.acquisitionMu.Unlock()

	// The first successor may be ready while the full-state pivot is still
	// being verified. A failure farther ahead must not wake the drain yet.
	completeStandardReplayTestLink(t, f.router, links[0])
	failed := f.router.catchupReplay.fetchTracker.Find(links[2].hash)
	require.NotNil(t, failed)
	f.router.catchupReplay.failInboundAcquisition(failed)

	f.router.catchupReplay.acquisitionMu.Lock()
	require.True(t, f.router.catchupReplay.standardReplay.isActive())
	assert.Equal(t, generation, f.router.catchupReplay.standardReplay.generation)
	assert.Equal(t, pivotSeq, f.router.catchupReplay.standardReplay.anchorSeq)
	assert.False(t, f.router.catchupReplay.standardReplay.isApplying())
	assert.False(t, f.router.catchupReplay.standardReplay.entries[links[0].seq].readyAt.IsZero())
	assert.True(t, f.router.catchupReplay.standardReplay.entries[links[2].seq].availabilityPending)
	assert.False(t, f.router.catchupReplay.standardReplay.entries[links[2].seq].failed)
	identity := f.router.catchupReplay.standardReplayIdentityLocked()
	f.router.catchupReplay.acquisitionMu.Unlock()

	assert.Zero(t, f.router.FastSyncMetrics().ReplayPipelineApplied)
	assert.Zero(t, f.router.FastSyncMetrics().ReplayPipelineFallbacks)
	_, canceled := f.router.catchupReplay.cancelStandardReplayPipelineIdentity(identity, "test_retarget")
	require.True(t, canceled)
	f.router.catchupReplay.ensureCatchupAcquisition(links[2].seq, links[2].hash, 7)
	fallback := f.router.catchupReplay.fetchTracker.Find(links[2].hash)
	require.NotNil(t, fallback)
	require.True(t, fallback.TransactionOnly())
	for _, link := range links[:2] {
		completeStandardReplayTestLink(t, f.router, link)
	}
	require.Same(t, fallback, f.router.catchupReplay.fetchTracker.Find(links[2].hash))
}

func TestStandardReplayPipelineFallsBackWhenPersistenceFails(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
		ledger: head, complete: true, persistenceErr: errors.New("persistence failed"),
	})

	fallback := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, fallback)
	assert.False(t, fallback.TransactionOnly())
	for _, link := range links[1:] {
		assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
	}
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint64(1), metrics.ReplayPipelineFallbacks)
	assert.GreaterOrEqual(t, metrics.ReplayPipelineDiscarded, uint64(len(links)))
}

func TestStandardReplayPipelineFallsBackWhenAcquisitionDataIsRejected(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{
		ledger: head, remove: true, haveSnapshot: true, snapshot: head.Snapshot(),
		err: errors.New("invalid SHAMap node"),
	})

	fallback := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, fallback)
	assert.False(t, fallback.TransactionOnly())
	for _, link := range links[1:] {
		assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(link.hash))
	}
	assert.Equal(t, uint64(1), f.router.FastSyncMetrics().ReplayPipelineFallbacks)
}

func TestStandardReplayPipelineFallbackRespectsProtectedLimit(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	armStandardReplayPipeline(t, f, links)

	f.router.catchupReplay.acquisitionMu.Lock()
	for i := range maxConcurrentCatchup {
		hash := [32]byte{0xf0, byte(i + 1)}
		admission := f.router.catchupReplay.startFrozenPivotReplacementLocked(links[len(links)-1].seq+uint32(i)+1, hash, 7)
		require.Equal(t, fullStateAdmissionStarted, admission.outcome)
	}
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.Equal(t, maxConcurrentCatchup, f.router.catchupReplay.protectedCatchupInFlight())

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	now := time.Now()
	for range 6 {
		now = now.Add(4 * time.Second)
		require.Equal(t, inbound.TimerEscalate, head.OnTimer(now))
	}
	now = now.Add(4 * time.Second)
	require.Equal(t, inbound.TimerFailed, head.OnTimer(now))
	f.router.catchupReplay.failInboundAcquisition(head)

	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[0].hash))
	assert.Equal(t, maxConcurrentCatchup, f.router.catchupReplay.protectedCatchupInFlight())
}

func TestStandardReplayPipelineDoesNotFallbackAfterGossipTargetAdvances(t *testing.T) {
	f := newRouterFixture(t, withHeaderRequests())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)
	trackCatchupPeer(f.router, 7, links[len(links)-1].seq, links[len(links)-1].hash)
	f.router.catchupReplay.recordCatchupTarget(links[len(links)-1].seq, links[len(links)-1].hash, 7)
	f.router.catchupReplay.armCatchupTowardTarget()
	require.True(t, f.router.catchupReplay.standardReplay.isActive())
	require.Equal(t, [32]byte{}, f.router.catchupReplay.consensusRecovery.targetHash)

	head := f.router.catchupReplay.fetchTracker.Find(links[0].hash)
	require.NotNil(t, head)
	f.router.catchupReplay.recordCatchupTarget(links[len(links)-1].seq+1, [32]byte{0xee}, 8)
	now := time.Now()
	for range 6 {
		now = now.Add(4 * time.Second)
		require.Equal(t, inbound.TimerEscalate, head.OnTimer(now))
	}
	now = now.Add(4 * time.Second)
	require.Equal(t, inbound.TimerFailed, head.OnTimer(now))
	f.router.catchupReplay.failInboundAcquisition(head)

	assert.Nil(t, f.router.catchupReplay.fetchTracker.Find(links[0].hash))
	assert.Zero(t, f.router.catchupReplay.protectedCatchupInFlight())
}

func TestStandardReplayPipelineStaleFailureKeepsReplacementDrain(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	replacement := &standardReplayEntry{generation: 2, seq: 11, hash: [32]byte{0x11}}
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		generation: 2,
		phase:      standardReplayDraining,
		anchorSeq:  10,
		entries:    map[uint32]*standardReplayEntry{replacement.seq: replacement},
	}
	stale := &standardReplayEntry{generation: 1, seq: 10, hash: [32]byte{0x10}}

	f.router.catchupReplay.acquisitionMu.Lock()
	retired, _, current := f.router.catchupReplay.discardStandardReplayHeadLocked(stale, stale.generation)
	f.router.catchupReplay.acquisitionMu.Unlock()

	assert.Empty(t, retired)
	assert.False(t, current)
	assert.True(t, f.router.catchupReplay.standardReplay.isActive())
	assert.True(t, f.router.catchupReplay.standardReplay.isApplying())
	assert.Same(t, replacement, f.router.catchupReplay.standardReplay.entries[replacement.seq])
}

func TestStandardReplayPipelineStaleCancellationKeepsReplacement(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	replacement := &standardReplayEntry{generation: 2, seq: 11, hash: [32]byte{0x11}}
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		generation: 2,
		phase:      standardReplayAcquiringPivot,
		anchorSeq:  10,
		targetSeq:  replacement.seq,
		targetHash: replacement.hash,
		entries:    map[uint32]*standardReplayEntry{replacement.seq: replacement},
	}
	stale := standardReplayIdentity{
		generation: 2,
		active:     true,
		anchorSeq:  9,
		targetSeq:  11,
		targetHash: replacement.hash,
	}

	_, current := f.router.catchupReplay.cancelStandardReplayPipelineIdentity(stale, "test_stale_identity")

	assert.False(t, current)
	assert.True(t, f.router.catchupReplay.standardReplay.isActive())
	assert.Same(t, replacement, f.router.catchupReplay.standardReplay.entries[replacement.seq])
}

func TestStandardReplayCancellationWaitsBeforeInvalidatingGeneration(t *testing.T) {
	r := newTestRouter(nil, nil, make(chan *peermanagement.InboundMessage))
	r.catchupReplay.standardReplay = standardReplayPipeline{
		generation: 7,
		phase:      standardReplayAcquiringPivot,
		entries:    make(map[uint32]*standardReplayEntry),
	}

	r.catchupReplay.replayCommitMu.Lock()
	done := make(chan struct{})
	go func() {
		r.StopAcquisitions()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("cancellation passed an active replay commit")
	case <-time.After(25 * time.Millisecond):
	}
	require.True(t, r.catchupReplay.standardReplay.isActive())
	require.Equal(t, uint64(7), r.catchupReplay.standardReplay.generation)

	r.catchupReplay.replayCommitMu.Unlock()
	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, progressTimeout, time.Millisecond)
	require.False(t, r.catchupReplay.standardReplay.isActive())
	require.Equal(t, uint64(8), r.catchupReplay.standardReplay.generation)
}

func TestStandardReplayHandoffKeepsSessionWhenTargetAdvances(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 3)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.router.engine = &mockEngine{
		switchResult: consensus.LedgerSwitchAccepted,
		switchHook: func(consensus.LedgerID) {
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	}
	f.router.catchupReplay.engine = f.router.engine
	armStandardReplayPipeline(t, f, links[:2])
	generation := f.router.catchupReplay.standardReplay.generation
	pivotHash := f.router.catchupReplay.standardReplay.pivotHash
	completeStandardReplayTestLink(t, f.router, links[0])
	drainStandardReplayTestPipeline(t, f.router)

	final := f.router.catchupReplay.fetchTracker.Find(links[1].hash)
	require.NotNil(t, final)
	require.NoError(t, final.GotBase([]message.LedgerNode{
		{NodeData: links[1].response.LedgerHeader},
		{NodeData: []byte{1}},
	}))
	require.True(t, final.IsComplete())
	done := make(chan struct{})
	go func() {
		f.router.catchupReplay.completeInboundLedger(final)
		close(done)
	}()

	select {
	case <-entered:
	case <-time.After(progressTimeout):
		t.Fatal("final replay did not reach the handoff barrier")
	}
	trackCatchupPeer(f.router, 7, links[2].seq, links[2].hash)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(links[2].hash)))
	assert.True(t, f.router.catchupReplay.standardReplay.isActive())
	assert.Equal(t, generation, f.router.catchupReplay.standardReplay.generation)
	assert.Equal(t, pivotHash, f.router.catchupReplay.standardReplay.pivotHash)
	assert.Equal(t, links[2].seq, f.router.catchupReplay.standardReplay.targetSeq)
	next := f.router.catchupReplay.fetchTracker.Find(links[2].hash)
	require.NotNil(t, next)
	assert.True(t, next.TransactionOnly())
	for _, acquisition := range f.router.catchupReplay.fetchTracker.Active() {
		assert.True(t, acquisition.TransactionOnly())
	}

	close(release)
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("final replay did not leave the handoff barrier")
	}
}

func TestReplayProcessingWaitHasPriorityOverFutureTopUp(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parent := shamap.NewAcquisitionBudget(1 << 30)
	require.NoError(t, f.router.SetAcquisitionMemoryBudget(1<<30, parent))
	c := f.router.catchupReplay
	budget := c.acquisitionMemory
	head, ok := c.reserveStandardReplayEntryMemory(true)
	require.True(t, ok)
	future, ok := c.reserveStandardReplayEntryMemory(false)
	require.True(t, ok)
	const processing = 192 << 20
	const released = 8 << 20
	held := uint64(512<<20) - future.bytes
	require.True(t, budget.TryReserveReplay(held))
	require.True(t, budget.TryReserveReplayProcessing(processing))
	c.standardReplay = standardReplayPipeline{
		phase: standardReplayPivotReady, anchorSeq: 1, targetSeq: 3,
		memoryWait: true, memoryWaitKind: standardReplayMemoryWaitProcessing,
		memoryWaitBytes: standardReplayProcessingBytes, memoryFutureWait: true,
		entries: map[uint32]*standardReplayEntry{
			2: {seq: 2, readyAt: time.Now(), replayMemory: head},
			3: {seq: 3, replayMemory: future, replayMemoryPending: true,
				txMap: shamap.New(shamap.TypeTransaction), replayPayloadBytes: future.payloadBytes + released},
		},
	}
	budget.ReleaseReplay(released)
	held -= released
	c.installStandardReplayMemoryWake()
	c.notifyAcquisitionMemoryAvailable()
	require.Len(t, c.standardReplayDrainWake, 1)
	require.False(t, c.standardReplay.memoryWait)
	require.True(t, c.standardReplay.entries[3].replayMemoryPending,
		"future work must leave the newly available capacity for the ready head")
	f.router.StopAcquisitions()
	budget.ReleaseReplay(held)
	budget.ReleaseReplayProcessing(processing)
	require.True(t, f.router.CloseAcquisitionMemoryBudget())
	require.Zero(t, parent.Snapshot().Used)
}
