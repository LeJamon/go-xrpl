package adaptor

import (
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func drainStandardReplayTestWakes(t *testing.T, r *Router) {
	t.Helper()
	for range 32 {
		select {
		case <-r.catchupReplay.replay.drainWake:
			r.catchupReplay.replay.drain()
		default:
			return
		}
	}
	t.Fatal("replay wake loop failed to settle")
}

// Exercise the real target-reached cancellation inside the consensus handoff,
// rather than synthesizing an orphaned flag. A later pipeline must be able to
// apply whether it arrives before or after the old drain's deferred release.
func TestStandardReplayDrainCancellationDuringHandoff(t *testing.T) {
	for _, replaceDuringHandoff := range []bool{false, true} {
		name := "replacement_after_release"
		if replaceDuringHandoff {
			name = "replacement_before_release"
		}
		t.Run(name, func(t *testing.T) {
			f, links := newArmedReplay(t, 2)
			terminal := links[len(links)-1]
			next := buildStandardReplayTestChain(t, f.router, terminal.ledger, 2)
			completeReplacement := func() {
				armStandardReplayPipeline(t, f, next)
				for _, link := range next {
					completeStandardReplayTestLink(t, f.router, link)
				}
			}
			canceled := false
			f.router.engine = &mockEngine{
				switchResult: consensus.LedgerSwitchAccepted,
				switchHook: func(id consensus.LedgerID) {
					if [32]byte(id) != terminal.hash || canceled {
						return
					}
					canceled = true
					owner := f.router.catchupReplay.replay.drainOwner
					require.NotNil(t, owner)
					require.True(t, f.router.catchupReplay.replay.tryArm(f.svc, nil, terminal.seq, terminal.hash, 7))
					require.False(t, f.router.catchupReplay.replay.phase.isActive())
					require.False(t, f.router.catchupReplay.replay.phase.isApplying())
					require.Same(t, owner, f.router.catchupReplay.replay.drainOwner)
					if replaceDuringHandoff {
						completeReplacement()
						// Reentrant completions cannot start a second actual applier.
						require.Equal(t, uint64(len(links)), f.router.FastSyncMetrics().ReplayPipelineApplied)
						require.Equal(t, uint32(len(next)), f.router.FastSyncMetrics().ReplayPipelineReadyDepth)
						require.Same(t, owner, f.router.catchupReplay.replay.drainOwner)
					}
				},
			}
			f.router.catchupReplay.engine = f.router.engine
			for _, link := range links {
				completeStandardReplayTestLink(t, f.router, link)
			}
			drainStandardReplayTestWakes(t, f.router)
			require.True(t, canceled)
			require.Nil(t, f.router.catchupReplay.replay.drainOwner)
			if !replaceDuringHandoff {
				require.False(t, f.router.catchupReplay.replay.phase.isApplying())
				completeReplacement()
				drainStandardReplayTestWakes(t, f.router)
			}
			require.Equal(t, uint64(len(links)+len(next)), f.router.FastSyncMetrics().ReplayPipelineApplied)
			require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineReadyDepth)
			require.False(t, f.router.catchupReplay.replay.phase.isApplying())
			require.Nil(t, f.router.catchupReplay.replay.drainOwner)
		})
	}
}

func TestStandardReplayDrainOwnerSingleFlightAndStaleRelease(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	f.router.catchupReplay.replay.replaySession = replaySession{phase: syncPivotReady, generation: 1}
	owners := make(chan *standardReplayDrainOwner, 16)
	var wg sync.WaitGroup
	for range cap(owners) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owners <- f.router.catchupReplay.replay.beginDrain()
		}()
	}
	wg.Wait()
	close(owners)
	var owner *standardReplayDrainOwner
	for candidate := range owners {
		if candidate != nil {
			require.Nil(t, owner, "only one actual drain may execute")
			owner = candidate
		}
	}
	require.NotNil(t, owner)
	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.replay.cancelLocked("test_replacement")
	f.router.catchupReplay.replay.replaySession = replaySession{
		phase: syncPivotReady, generation: 3, anchorSeq: 10,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.Nil(t, f.router.catchupReplay.replay.beginDrain(), "replacement must wait for old execution to return")
	f.router.catchupReplay.replay.finishDrain(owner)
	require.Len(t, f.router.catchupReplay.replay.drainWake, 1)
	next := f.router.catchupReplay.replay.beginDrain()
	require.NotNil(t, next)
	require.Equal(t, uint64(3), next.generation)
	f.router.catchupReplay.replay.finishDrain(owner)
	require.Same(t, next, f.router.catchupReplay.replay.drainOwner, "stale release cannot unlock a newer owner")
	require.True(t, f.router.catchupReplay.replay.phase.isApplying())
	f.router.catchupReplay.replay.finishDrain(next)
}

func TestStandardReplayWatchdogRepairsOrphanedReadyDrain(t *testing.T) {
	f, links := newArmedReplay(t, 2)
	// Model a lost wake/reservation from an older session, without an owner.
	f.router.catchupReplay.replay.phase = syncDraining
	for _, link := range links {
		completeStandardReplayTestLink(t, f.router, link)
	}
	require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineApplied)
	require.Empty(t, f.router.catchupReplay.replay.drainWake)
	generation := f.router.catchupReplay.replay.generation
	require.True(t, f.router.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(time.Now().Add(3*time.Minute)))
	require.Equal(t, generation, f.router.catchupReplay.replay.generation, "ready work must resume without repivoting")
	require.Len(t, f.router.catchupReplay.replay.drainWake, 1)
	drainStandardReplayTestWakes(t, f.router)
	require.Equal(t, uint64(len(links)), f.router.FastSyncMetrics().ReplayPipelineApplied)
	require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineFallbacks)
	require.False(t, f.router.catchupReplay.replay.phase.isApplying())
}

func newReadyDrain(t *testing.T) (*catchupReplayCoordinator, *standardReplayDrainOwner) {
	t.Helper()
	c := newRouterFixture(t, withReplaySupport()).router.catchupReplay
	c.replay.replaySession = replaySession{
		phase: syncPivotReady, generation: 1, anchorSeq: 10, targetSeq: 20,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	owner := c.replay.beginDrain()
	require.NotNil(t, owner)
	return c, owner
}

func TestStandardReplayWatchdogProtectsExecutingOwner(t *testing.T) {
	c, owner := newReadyDrain(t)
	defer c.replay.finishDrain(owner)
	require.False(t, c.recovery.rebootstrapFrozenPivotIfStalled(time.Now().Add(24*time.Hour)))
	require.Same(t, owner, c.replay.drainOwner)
	require.Empty(t, c.replay.drainWake)
	require.Zero(t, c.replay.stalledSamples)
}

func TestStandardReplayWatchdogMissingHeadDoesNotKeepOrphanedFlag(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	started := time.Unix(100, 0)
	targetHash := [32]byte{0xd1}
	trackCatchupPeer(f.router, 7, 200, targetHash)
	f.router.catchupReplay.recordValidationCatchupTarget(200, targetHash, 7, catchupSourceQuorum)
	f.router.catchupReplay.replay.replaySession = replaySession{
		generation: 3, phase: syncDraining,
		pivotSeq: 100, anchorSeq: 100, targetSeq: 200, targetHash: targetHash,
		entries:          make(map[uint32]*standardReplayEntry),
		progressSampleAt: started, sampleAnchorSeq: 100,
	}
	require.False(t, f.router.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(started.Add(standardReplayProgressWindow)))
	require.False(t, f.router.catchupReplay.replay.phase.isApplying())
	require.Equal(t, uint8(1), f.router.catchupReplay.replay.stalledSamples)
	require.True(t, f.router.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(started.Add(2*standardReplayProgressWindow)))
	require.True(t, f.router.catchupReplay.replay.phase.isPivotReady())
	require.Equal(t, uint32(100), f.router.catchupReplay.replay.pivotSeq)
	require.NotNil(t, f.router.catchupReplay.replay.replacement)
	require.Equal(t, uint32(200), f.router.catchupReplay.replay.replacement.seq)
	require.Equal(t, uint64(1), f.router.FastSyncMetrics().ReplayPipelineFallbacks)
}

func TestStandardReplayYieldedDrainParkedOnMemoryIsNotRescheduled(t *testing.T) {
	c, owner := newReadyDrain(t)
	c.acquisitionMu.Lock()
	owner.yielded = true
	c.replay.releaseDrainLocked()
	c.replay.markMemoryWaitLocked(standardReplayMemoryWaitProcessing, standardReplayProcessingBytes)
	owner.memoryWait = true
	c.acquisitionMu.Unlock()

	c.replay.finishDrain(owner)

	require.Nil(t, c.replay.drainOwner)
	require.False(t, c.replay.phase.isApplying())
	require.NotZero(t, c.replay.memoryWaitKind)
	require.Empty(t, c.replay.drainWake)
}

func TestStandardReplayMemoryWakeBeforeDrainRelease(t *testing.T) {
	c, owner := newReadyDrain(t)
	c.acquisitionMu.Lock()
	c.replay.releaseDrainLocked()
	c.replay.markMemoryWaitLocked(standardReplayMemoryWaitProcessing, standardReplayProcessingBytes)
	owner.memoryWait = true
	c.acquisitionMu.Unlock()

	c.replay.retryMemory()
	require.Zero(t, c.replay.memoryWaitKind)
	require.Empty(t, c.replay.drainWake)

	c.replay.finishDrain(owner)
	require.True(t, c.replay.phase.isApplying())
	require.Len(t, c.replay.drainWake, 1)
}
