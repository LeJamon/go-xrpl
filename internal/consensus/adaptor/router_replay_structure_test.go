package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/membudget"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func TestPreparedReplayMapCapacityFollowsContainerLifetime(t *testing.T) {
	pool := membudget.New(512 << 20)
	parent, err := pool.NewAccount("acquisition", 512<<20, 512<<20)
	require.NoError(t, err)
	budget, err := shamap.NewAcquisitionBudgetWithParent(512<<20, parent)
	require.NoError(t, err)
	p := replayPipeline{admission: &acquisitionAdmission{budget: budget}}

	require.True(t, budget.TryReserveReplayHead(128<<20))
	admitted := p.prepareEntriesLocked()
	require.False(t, admitted)
	require.Nil(t, p.entries, "deny before allocating the prepared map")
	budget.ReleaseReplayHead(128 << 20)

	admitted = p.prepareEntriesLocked()
	require.True(t, admitted)
	require.NotNil(t, p.entries)
	require.Equal(t, uint64(standardReplayMapMemoryBytes), budget.Snapshot().Used)

	for seq := uint32(1); seq <= standardReplayPreparedLimit; seq++ {
		p.entries[seq] = nil
	}
	clear(p.entries)
	require.Empty(t, p.entries)
	require.Equal(t, uint64(standardReplayMapMemoryBytes), budget.Snapshot().Used,
		"deleting entries does not release retained map capacity")

	p.dropEntriesLocked()
	p.dropEntriesLocked()
	require.Zero(t, budget.Snapshot().Used)
	require.True(t, budget.Close())
	require.Zero(t, pool.Snapshot().Used)
	require.Zero(t, pool.Snapshot().InvalidReleases)
}

func TestFrozenPivotCollectorWaitsForMapBudget(t *testing.T) {
	parent := shamap.NewAcquisitionBudget(512 << 20)
	budget, err := shamap.NewAcquisitionBudgetWithParent(512<<20, parent)
	require.NoError(t, err)
	t.Cleanup(func() { require.True(t, budget.Close()) })
	pivot, child := [32]byte{1}, [32]byte{2}
	f, seq := newFrozenPivot(t, pivot, withAcquisitionMemory(budget))
	c := f.router.catchupReplay
	require.Nil(t, c.replay.entries)
	require.True(t, budget.TryReserveReplayHead(128<<20))
	c.recordSeqHash(seq+1, child, pivot, true)
	trackCatchupPeer(f.router, 7, seq+1, child)
	require.True(t, c.recovery.continueFrozenPivotRecovery(seq+1, child, 7))
	require.True(t, c.replay.memoryCollectorBlocked)
	require.Nil(t, c.registry.Find(child))
	budget.ReleaseReplayHead(128 << 20)
	c.notifyAcquisitionMemoryAvailable()
	require.Same(t, budget, c.replay.entriesMemory)
	require.NotNil(t, c.registry.Find(child))
	require.Equal(t, syncAcquiringPivot, c.replay.phase)
	f.router.StopAcquisitions()
	require.Zero(t, budget.Snapshot().Used)
}
