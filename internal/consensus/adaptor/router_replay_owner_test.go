package adaptor

import (
	"context"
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
		case <-r.catchupReplay.standardReplayDrainWake:
			r.catchupReplay.drainStandardReplayPipeline()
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
			f := newRouterFixture(t, withReplaySupport())
			_, err := f.svc.AcceptLedger(context.Background())
			require.NoError(t, err)
			links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 2)
			armStandardReplayPipeline(t, f, links)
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
					owner := f.router.catchupReplay.standardReplayDrainOwner
					require.NotNil(t, owner)
					require.True(t, f.router.catchupReplay.tryArmStandardReplayPipeline(f.svc, nil, terminal.seq, terminal.hash, 7))
					require.False(t, f.router.catchupReplay.standardReplay.isActive())
					require.False(t, f.router.catchupReplay.standardReplay.isApplying())
					require.Same(t, owner, f.router.catchupReplay.standardReplayDrainOwner)
					if replaceDuringHandoff {
						completeReplacement()
						// Reentrant completions cannot start a second actual applier.
						require.Equal(t, uint64(len(links)), f.router.FastSyncMetrics().ReplayPipelineApplied)
						require.Equal(t, uint32(len(next)), f.router.FastSyncMetrics().ReplayPipelineReadyDepth)
						require.Same(t, owner, f.router.catchupReplay.standardReplayDrainOwner)
					}
				},
			}
			f.router.catchupReplay.engine = f.router.engine
			for _, link := range links {
				completeStandardReplayTestLink(t, f.router, link)
			}
			drainStandardReplayTestWakes(t, f.router)
			require.True(t, canceled)
			require.Nil(t, f.router.catchupReplay.standardReplayDrainOwner)
			if !replaceDuringHandoff {
				require.False(t, f.router.catchupReplay.standardReplay.isApplying())
				completeReplacement()
				drainStandardReplayTestWakes(t, f.router)
			}
			require.Equal(t, uint64(len(links)+len(next)), f.router.FastSyncMetrics().ReplayPipelineApplied)
			require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineReadyDepth)
			require.False(t, f.router.catchupReplay.standardReplay.isApplying())
			require.Nil(t, f.router.catchupReplay.standardReplayDrainOwner)
		})
	}
}

func TestStandardReplayDrainOwnerSingleFlightAndStaleRelease(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	f.router.catchupReplay.standardReplay = standardReplayPipeline{phase: standardReplayPivotReady, generation: 1}
	owners := make(chan *standardReplayDrainOwner, 16)
	var wg sync.WaitGroup
	for range cap(owners) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owners <- f.router.catchupReplay.beginStandardReplayDrain()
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
	f.router.catchupReplay.cancelStandardReplayPipelineLocked("test_replacement")
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		phase: standardReplayPivotReady, generation: 3, anchorSeq: 10,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.Nil(t, f.router.catchupReplay.beginStandardReplayDrain(), "replacement must wait for old execution to return")
	f.router.catchupReplay.finishStandardReplayDrain(owner)
	require.Len(t, f.router.catchupReplay.standardReplayDrainWake, 1)
	next := f.router.catchupReplay.beginStandardReplayDrain()
	require.NotNil(t, next)
	require.Equal(t, uint64(3), next.generation)
	f.router.catchupReplay.finishStandardReplayDrain(owner)
	require.Same(t, next, f.router.catchupReplay.standardReplayDrainOwner, "stale release cannot unlock a newer owner")
	require.True(t, f.router.catchupReplay.standardReplay.isApplying())
	f.router.catchupReplay.finishStandardReplayDrain(next)
}

func TestStandardReplayWatchdogRepairsOrphanedReadyDrain(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 2)
	armStandardReplayPipeline(t, f, links)
	// Model a lost wake/reservation from an older session, without an owner.
	f.router.catchupReplay.standardReplay.phase = standardReplayDraining
	for _, link := range links {
		completeStandardReplayTestLink(t, f.router, link)
	}
	require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineApplied)
	require.Empty(t, f.router.catchupReplay.standardReplayDrainWake)
	generation := f.router.catchupReplay.standardReplay.generation
	require.True(t, f.router.catchupReplay.rebootstrapFrozenPivotIfStalled(time.Now().Add(3*time.Minute)))
	require.Equal(t, generation, f.router.catchupReplay.standardReplay.generation, "ready work must resume without repivoting")
	require.Len(t, f.router.catchupReplay.standardReplayDrainWake, 1)
	drainStandardReplayTestWakes(t, f.router)
	require.Equal(t, uint64(len(links)), f.router.FastSyncMetrics().ReplayPipelineApplied)
	require.Zero(t, f.router.FastSyncMetrics().ReplayPipelineFallbacks)
	require.False(t, f.router.catchupReplay.standardReplay.isApplying())
}

func TestStandardReplayWatchdogProtectsExecutingOwner(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		phase: standardReplayPivotReady, generation: 1, anchorSeq: 10, targetSeq: 20,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	owner := f.router.catchupReplay.beginStandardReplayDrain()
	require.NotNil(t, owner)
	defer f.router.catchupReplay.finishStandardReplayDrain(owner)
	require.False(t, f.router.catchupReplay.rebootstrapFrozenPivotIfStalled(time.Now().Add(24*time.Hour)))
	require.Same(t, owner, f.router.catchupReplay.standardReplayDrainOwner)
	require.Empty(t, f.router.catchupReplay.standardReplayDrainWake)
	require.Zero(t, f.router.catchupReplay.standardReplay.stalledSamples)
}

func TestStandardReplayWatchdogMissingHeadDoesNotKeepOrphanedFlag(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	started := time.Unix(100, 0)
	targetHash := [32]byte{0xd1}
	trackCatchupPeer(f.router, 7, 200, targetHash)
	f.router.catchupReplay.recordValidationCatchupTarget(200, targetHash, 7, catchupSourceQuorum)
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		generation: 3, phase: standardReplayDraining,
		pivotSeq: 100, anchorSeq: 100, targetSeq: 200, targetHash: targetHash,
		entries:          make(map[uint32]*standardReplayEntry),
		progressSampleAt: started, sampleAnchorSeq: 100,
	}
	require.False(t, f.router.catchupReplay.rebootstrapFrozenPivotIfStalled(started.Add(standardReplayProgressWindow)))
	require.False(t, f.router.catchupReplay.standardReplay.isApplying())
	require.Equal(t, uint8(1), f.router.catchupReplay.standardReplay.stalledSamples)
	require.True(t, f.router.catchupReplay.rebootstrapFrozenPivotIfStalled(started.Add(2*standardReplayProgressWindow)))
	require.True(t, f.router.catchupReplay.standardReplay.isPivotReady())
	require.Equal(t, uint32(100), f.router.catchupReplay.standardReplay.pivotSeq)
	require.NotNil(t, f.router.catchupReplay.standardReplay.replacement)
	require.Equal(t, uint32(200), f.router.catchupReplay.standardReplay.replacement.seq)
	require.Equal(t, uint64(1), f.router.FastSyncMetrics().ReplayPipelineFallbacks)
}

func TestStandardReplayYieldedDrainParkedOnMemoryIsNotRescheduled(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		phase: standardReplayPivotReady, generation: 1, anchorSeq: 10, targetSeq: 20,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	owner := f.router.catchupReplay.beginStandardReplayDrain()
	require.NotNil(t, owner)
	f.router.catchupReplay.acquisitionMu.Lock()
	owner.yielded = true
	f.router.catchupReplay.releaseStandardReplayDrainLocked()
	f.router.catchupReplay.markStandardReplayMemoryWaitLocked(standardReplayMemoryWaitProcessing, standardReplayProcessingBytes)
	owner.memoryWait = true
	f.router.catchupReplay.acquisitionMu.Unlock()

	f.router.catchupReplay.finishStandardReplayDrain(owner)

	require.Nil(t, f.router.catchupReplay.standardReplayDrainOwner)
	require.False(t, f.router.catchupReplay.standardReplay.isApplying())
	require.True(t, f.router.catchupReplay.standardReplay.memoryWait)
	require.Empty(t, f.router.catchupReplay.standardReplayDrainWake)
}

func TestStandardReplayMemoryWakeBeforeDrainRelease(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	f.router.catchupReplay.standardReplay = standardReplayPipeline{
		phase: standardReplayPivotReady, generation: 1, anchorSeq: 10, targetSeq: 20,
		entries: map[uint32]*standardReplayEntry{11: {readyAt: time.Now()}},
	}
	owner := f.router.catchupReplay.beginStandardReplayDrain()
	require.NotNil(t, owner)
	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.releaseStandardReplayDrainLocked()
	f.router.catchupReplay.markStandardReplayMemoryWaitLocked(standardReplayMemoryWaitProcessing, standardReplayProcessingBytes)
	owner.memoryWait = true
	f.router.catchupReplay.acquisitionMu.Unlock()

	f.router.catchupReplay.retryStandardReplayMemory()
	require.False(t, f.router.catchupReplay.standardReplay.memoryWait)
	require.Empty(t, f.router.catchupReplay.standardReplayDrainWake)

	f.router.catchupReplay.finishStandardReplayDrain(owner)
	require.True(t, f.router.catchupReplay.standardReplay.isApplying())
	require.Len(t, f.router.catchupReplay.standardReplayDrainWake, 1)
}
