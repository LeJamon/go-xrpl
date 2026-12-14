package adaptor

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func timeoutInboundAcquisition(t *testing.T, il *inbound.Ledger) {
	t.Helper()
	now := time.Now()
	for range 2 {
		now = now.Add(4 * time.Second)
		require.Equal(t, inbound.TimerEscalate, il.OnTimer(now))
	}
}

func TestIssue1863AutomaticPivotSurvivesNoProgressAndDistanceEviction(t *testing.T) {
	tests := []struct {
		name       string
		targetStep uint32
		pivotStep  bool
	}{
		{name: "no progress", targetStep: 2, pivotStep: true},
		{name: "forward distance", targetStep: maxForwardDeltaGap + 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, _, _, svc := makeRouter(t)
			pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
			pivotHash := [32]byte{0x18}
			trackCatchupPeer(r, 7, pivotSeq, pivotHash)
			require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
			pivot := r.catchupReplay.registry.Find(pivotHash)
			require.NotNil(t, pivot)

			otherSeq := pivotSeq + 1
			otherHash := [32]byte{0x19}
			other := inbound.New(otherHash, otherSeq, 7, serveTestLogger())
			r.catchupReplay.registry.Track(other)
			if tt.pivotStep {
				timeoutInboundAcquisition(t, r.catchupReplay.registry.Find(pivotHash))
				timeoutInboundAcquisition(t, other)
			}

			targetSeq := pivotSeq + tt.targetStep
			r.catchupReplay.acquisitionMu.Lock()
			victim := r.catchupReplay.recovery.obsoleteCatchupVictimLocked(targetSeq)
			r.catchupReplay.acquisitionMu.Unlock()

			require.Same(t, other, victim)
			assert.Same(t, pivot, r.catchupReplay.registry.Find(pivotHash))
			assert.True(t, r.catchupReplay.replay.phase.isActive())
			assert.False(t, r.catchupReplay.replay.phase.isPivotReady())
			assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
		})
	}
}

func TestIssue1863OrphanedAutomaticPivotRearmsSameGeneration(t *testing.T) {
	r, _, sender, svc := makeRouter(t)
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0x1a}
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	pivot := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivot)
	generation := r.catchupReplay.replay.generation

	require.True(t, r.catchupReplay.registry.DiscardExpected(pivot))
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	require.True(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(time.Now().Add(24*time.Hour)))

	rearmed := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, rearmed)
	assert.NotSame(t, pivot, rearmed)
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.False(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
	assert.Len(t, sender.legacyCalls(), 2)
}

func TestIssue1863PivotHandoffCountsCapacityAndRejectsDuplicate(t *testing.T) {
	r, _, _, svc := makeRouter(t)
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0x1b}
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	pivot := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivot)

	r.catchupReplay.lockCommit()
	handoff, claimed := r.catchupReplay.replay.claimHandoffLocked(pivot)
	require.True(t, claimed)
	require.True(t, r.catchupReplay.registry.RemoveExpectedWithSnapshot(pivot, pivot.Snapshot(), true))
	r.catchupReplay.unlockCommit()

	assert.True(t, r.catchupReplay.registry.isAcquiring(pivotHash))
	assert.Equal(t, 1, r.catchupReplay.registry.protectedCatchupInFlight())
	duplicateStarted := r.catchupReplay.startLedgerAcquisition(pivotSeq, pivotHash, 7)
	assert.True(t, duplicateStarted)
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))

	otherHash := [32]byte{0x1c}
	other := inbound.New(otherHash, pivotSeq+1, 7, serveTestLogger())
	r.catchupReplay.registry.Track(other)
	assert.Equal(t, maxConcurrentSpeculativeCatchup, r.catchupReplay.registry.protectedCatchupInFlight())
	thirdHash := [32]byte{0x1d}
	assert.False(t, r.catchupReplay.startLedgerAcquisition(pivotSeq+2, thirdHash, 7))
	assert.Nil(t, r.catchupReplay.registry.Find(thirdHash))

	r.catchupReplay.acquisitionMu.Lock()
	assert.True(t, r.catchupReplay.replay.matchesHandoffLocked(handoff))
	r.catchupReplay.acquisitionMu.Unlock()
}

func TestIssue1863StalePivotCompletionCannotInstallReplacementGeneration(t *testing.T) {
	r, _, _, svc := makeRouter(t)
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0x1e}
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	pivot := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivot)

	r.catchupReplay.lockCommit()
	handoff, claimed := r.catchupReplay.replay.claimHandoffLocked(pivot)
	require.True(t, claimed)
	require.True(t, r.catchupReplay.registry.RemoveExpectedWithSnapshot(pivot, pivot.Snapshot(), true))
	r.catchupReplay.unlockCommit()

	r.catchupReplay.lockCommit()
	retirement := r.catchupReplay.replay.cancelLocked("test_cancellation")
	r.catchupReplay.unlockCommit()
	r.catchupReplay.replay.retire(retirement)

	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	replacementGeneration := r.catchupReplay.replay.generation
	pivotHeader := header.LedgerHeader{LedgerIndex: pivotSeq, Hash: pivotHash}
	require.False(t, r.catchupReplay.recovery.completeFrozenPivotAcquisitionOwned(&pivotHeader, false, handoff))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.False(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, replacementGeneration, r.catchupReplay.replay.generation)
	assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
}

func TestIssue1863PivotReplyPreservesSessionOwnership(t *testing.T) {
	r, _, _, svc := makeRouter(t)
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	invalidHeader := header.LedgerHeader{LedgerIndex: pivotSeq, CloseTimeResolution: 10}
	pivotHash := header.CalculateHash(invalidHeader)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	pivot := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivot)

	require.True(t, r.handleInboundLedgerData(pivot, &message.LedgerData{
		InfoType: message.LedgerInfoBase,
		Nodes:    []message.LedgerNode{{NodeData: []byte{0x01}}},
	}, 7))
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Same(t, pivot, r.catchupReplay.registry.Find(pivotHash))

	// The requested header itself proves the ledger has an empty state tree.
	require.True(t, r.handleInboundLedgerData(pivot, &message.LedgerData{
		InfoType: message.LedgerInfoBase,
		Nodes:    []message.LedgerNode{{NodeData: header.AddRaw(invalidHeader, false)}},
	}, 7))
	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
}

type pivotHandoffLogBarrier struct {
	slog.Handler
	entered chan struct{}
	release <-chan struct{}
}

func (h *pivotHandoffLogBarrier) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "acquired ledger with full state from peer" {
		close(h.entered)
		<-h.release
	}
	return h.Handler.Handle(ctx, record)
}

func TestIssue1863MaintenancePreservesCompletionHandoff(t *testing.T) {
	r, _, _, svc := makeRouter(t)
	pivot := completedCatchUpAcquisition(t, svc.GetClosedLedgerIndex()+10)
	r.catchupReplay.registry.Track(pivot)
	trackCatchupPeer(r, 7, pivot.Seq(), pivot.Hash())
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivot.Seq(), pivot.Hash(), 7))
	generation := r.catchupReplay.replay.generation
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	r.logger = slog.New(&pivotHandoffLogBarrier{Handler: r.logger.Handler(), entered: entered, release: release})
	r.catchupReplay.logger = r.logger
	done := make(chan struct{})
	go func() {
		r.catchupReplay.completeInboundLedger(pivot)
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(progressTimeout):
		t.Fatal("completion did not reach the handoff")
	}
	require.Nil(t, r.catchupReplay.registry.Find(pivot.Hash()))
	stored, err := svc.GetLedgerByHash(pivot.Hash())
	require.NoError(t, err)
	require.Equal(t, pivot.Hash(), stored.Hash())
	r.maintenanceTick()
	require.False(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(time.Now().Add(24*time.Hour)))
	r.catchupReplay.acquisitionMu.Lock()
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.False(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.NotNil(t, r.catchupReplay.replay.pivotHandoff)
	r.catchupReplay.acquisitionMu.Unlock()
	unblock()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("completion did not finish")
	}
	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.True(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Nil(t, r.catchupReplay.replay.pivotHandoff)
}

func TestIssue1863OrphanRearmHonorsCapacityAndGeneration(t *testing.T) {
	r, _, _, svc := makeRouter(t)
	seq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	hash := [32]byte{0x71}
	trackCatchupPeer(r, 7, seq, hash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(seq, hash, 7))
	generation := r.catchupReplay.replay.generation
	require.True(t, r.catchupReplay.registry.DiscardExpected(r.catchupReplay.registry.Find(hash)))
	for i := range maxConcurrentSpeculativeCatchup {
		r.catchupReplay.registry.Track(inbound.New([32]byte{byte(0x72 + i)}, seq+1, 7, serveTestLogger()))
	}
	require.False(t, r.catchupReplay.recovery.rearmFrozenPivotAcquisition(generation, seq, hash, time.Now()))
	require.Nil(t, r.catchupReplay.registry.Find(hash))
	r.catchupReplay.discardFailedInboundAcquisition(r.catchupReplay.registry.Find([32]byte{0x72}), nil)
	require.True(t, r.catchupReplay.recovery.rearmFrozenPivotAcquisition(generation, seq, hash, time.Now()))
	assert.Equal(t, maxConcurrentSpeculativeCatchup, r.catchupReplay.registry.protectedCatchupInFlight())

	r.ClearFetchInfo()
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(seq, hash, 7))
	replacementGeneration := r.catchupReplay.replay.generation
	require.Greater(t, replacementGeneration, generation)
	require.True(t, r.catchupReplay.registry.DiscardExpected(r.catchupReplay.registry.Find(hash)))
	require.False(t, r.catchupReplay.recovery.rearmFrozenPivotAcquisition(generation, seq, hash, time.Now()))
	require.Nil(t, r.catchupReplay.registry.Find(hash))
	require.True(t, r.catchupReplay.recovery.rearmFrozenPivotAcquisition(replacementGeneration, seq, hash, time.Now()))
	assert.Equal(t, replacementGeneration, r.catchupReplay.replay.generation)
}
