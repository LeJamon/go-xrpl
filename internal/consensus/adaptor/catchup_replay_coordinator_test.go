package adaptor

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

type countingAcquisitionMemoryAccount struct {
	mu            sync.Mutex
	changed       chan struct{}
	subscriptions int
}

func (a *countingAcquisitionMemoryAccount) TryReserve(uint64) bool { return true }

func (a *countingAcquisitionMemoryAccount) Release(uint64) {}

func (a *countingAcquisitionMemoryAccount) Changed() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.changed == nil {
		a.changed = make(chan struct{})
	}
	a.subscriptions++
	return a.changed
}

func (a *countingAcquisitionMemoryAccount) subscriptionsCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.subscriptions
}

func TestAcquisitionMemoryChannelsAreCached(t *testing.T) {
	parent := &countingAcquisitionMemoryAccount{}
	budget, err := shamap.NewAcquisitionBudgetWithParent(512<<20, parent)
	require.NoError(t, err)
	t.Cleanup(func() { require.True(t, budget.Close()) })
	c := &catchupReplayCoordinator{admission: acquisitionAdmission{budget: budget}}

	changed := c.acquisitionMemoryChangedChannel()
	require.NotNil(t, changed)
	require.Equal(t, changed, c.acquisitionMemoryChangedChannel())
	local := c.acquisitionMemoryLocalChangedChannel()
	require.NotNil(t, local)
	require.Equal(t, local, c.acquisitionMemoryLocalChangedChannel())
	require.Equal(t, 1, parent.subscriptionsCount(), "parent Changed must be called once while the channel is cached")

	c.notifyAcquisitionMemoryAvailable()
	require.Equal(t, 2, parent.subscriptionsCount(), "a wake must refresh the parent channel before retry work")
	require.Equal(t, changed, c.acquisitionMemoryChangedChannel(), "the refreshed channel remains cached for the next select")
}

func TestCatchupCoordinatorRejectsSameHashRetiredCompletion(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	base := f.svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, f.router, base, 2)
	armStandardReplayPipeline(t, f, links)
	c := f.router.catchupReplay
	old := c.registry.Find(links[0].hash)
	require.NotNil(t, old)
	generation := f.router.FastSyncMetrics().ReplayPipelineGeneration
	f.router.ClearFetchInfo()
	armStandardReplayPipeline(t, f, links)
	replacement := c.registry.Find(links[0].hash)
	require.NotNil(t, replacement)
	require.NotSame(t, old, replacement)
	require.Greater(t, f.router.FastSyncMetrics().ReplayPipelineGeneration, generation)
	before := f.router.FastSyncMetrics()
	ack := make(chan struct{})
	c.handleAcquisitionWorkResult(acquisitionWorkResult{ledger: old, complete: true, ack: ack})
	select {
	case <-ack:
	default:
		t.Fatal("retired completion was not acknowledged")
	}
	require.Same(t, replacement, c.registry.Find(links[0].hash))
	require.Equal(t, before.ReplayPipelineReady, f.router.FastSyncMetrics().ReplayPipelineReady)
	require.Equal(t, before.ReplayPipelineApplied, f.router.FastSyncMetrics().ReplayPipelineApplied)
	require.Empty(t, c.replay.drainWake)
	require.Equal(t, base.Hash(), f.svc.GetClosedLedger().Hash())
	for _, link := range links {
		completeStandardReplayTestLink(t, f.router, link)
	}
	drainStandardReplayTestWakes(t, f.router)
	require.Equal(t, uint64(len(links)), f.router.FastSyncMetrics().ReplayPipelineApplied)
}

func TestCatchupCoordinatorYieldRearmsSameGenerationOnce(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	c := f.router.catchupReplay
	c.replay.replaySession = replaySession{
		phase: syncPivotReady, generation: 7, anchorSeq: 10,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	owner := c.replay.beginDrain()
	require.NotNil(t, owner)
	owner.yielded = true
	c.replay.finishDrain(owner)
	c.replay.finishDrain(owner)
	require.Len(t, c.replay.drainWake, 1)
	<-c.replay.drainWake
	next := c.replay.beginDrain()
	require.NotNil(t, next)
	require.Equal(t, owner.generation, next.generation)
	require.Nil(t, c.replay.beginDrain())
	c.replay.finishDrain(owner)
	require.Same(t, next, c.replay.drainOwner)
	require.Empty(t, c.replay.drainWake)
	c.replay.finishDrain(next)
}

func TestCatchupCoordinatorShutdownDuringReplayHandoff(t *testing.T) {
	f, links := newArmedReplay(t, 2)
	c := f.router.catchupReplay
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	stopDrain := make(chan struct{})
	t.Cleanup(func() {
		unblock()
		close(stopDrain)
	})
	c.engine = &mockEngine{switchResult: consensus.LedgerSwitchAccepted, switchHook: func(id consensus.LedgerID) {
		if [32]byte(id) == links[len(links)-1].hash {
			close(entered)
			<-release
		}
	}}
	completeStandardReplayTestLink(t, f.router, links[1])
	first := c.registry.Find(links[0].hash)
	require.NotNil(t, first)
	require.NoError(t, first.GotBase([]message.LedgerNode{{NodeData: links[0].response.LedgerHeader}, {NodeData: []byte{1}}}))
	done := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case <-entered:
				return
			case <-stopDrain:
				return
			case <-c.replay.drainWake:
				c.replay.drain()
			}
		}
	}()
	go func() { defer close(done); c.completeInboundLedger(first) }()
	select {
	case <-entered:
	case <-time.After(progressTimeout):
		t.Fatal("replay did not reach handoff")
	}
	stopped := make(chan struct{})
	go func() { f.router.StopAcquisitions(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(progressTimeout):
		t.Fatal("shutdown waited on the handoff while holding transition locks")
	}
	unblock()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("retired replay drain did not finish")
	}
	select {
	case <-drainDone:
	case <-time.After(progressTimeout):
		t.Fatal("replay wake driver did not finish")
	}
	require.Nil(t, c.replay.drainOwner)
	require.False(t, c.replay.phase.isActive())
	require.False(t, c.replay.phase.isApplying())
	require.Empty(t, c.replay.drainWake)
	require.Empty(t, c.registry.Active())
	require.False(t, c.startLedgerAcquisition(links[1].seq+1, [32]byte{9}, 7))
	before := f.router.FastSyncMetrics().ReplayPipelineApplied
	c.maintenanceTick()
	c.replay.drain()
	require.Equal(t, before, f.router.FastSyncMetrics().ReplayPipelineApplied)
	require.Empty(t, c.replay.drainWake)
}

func TestCatchupCoordinatorShutdownRejectsReplayAndAncestryRearm(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	base := f.svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, f.router, base, 2)
	c := f.router.catchupReplay
	target := links[len(links)-1]
	c.recordValidationCatchupTarget(target.seq, target.hash, 7, catchupSourceQuorum)
	f.router.StopAcquisitions()
	require.False(t, c.replay.tryArm(f.svc, base, target.seq, target.hash, 7))
	require.False(t, c.recovery.beginFrozenPivotRecovery(target.seq, target.hash, 7))
	require.False(t, c.headerDiscovery.Start(base.Sequence(), base.Hash(), quorumTarget(target), 7))
	require.False(t, c.replay.phase.isActive())
	require.Nil(t, c.headerDiscovery.session)
	require.Empty(t, c.registry.Active())
	require.Empty(t, c.replay.drainWake)
}
