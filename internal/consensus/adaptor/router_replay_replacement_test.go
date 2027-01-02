package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound/inboundtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplayReplacementRetainsVerifiedProgressWhileAcquiring(t *testing.T) {
	f, links := newArmedReplay(t, 3)
	completeStandardReplayTestLink(t, f.router, links[2])
	completeStandardReplayTestLink(t, f.router, links[0])
	drainStandardReplayTestPipeline(t, f.router)
	c := f.router.catchupReplay
	generation := c.replay.generation
	anchorSeq, anchorHash := c.replay.anchorSeq, c.replay.anchorHash
	require.Equal(t, links[0].seq, anchorSeq)
	suffix := c.replay.entries[links[2].seq]
	c.recordValidationCatchupTarget(links[2].seq, links[2].hash, 7, catchupSourceQuorum)
	c.replay.stalledSamples = standardReplayStallWindows
	require.True(t, c.recovery.retargetFrozenPivot(generation, anchorSeq, c.replay.pivotSeq, frozenPivotRetargetStalled, time.Now()))
	assert.True(t, c.replay.phase.isActive())
	assert.True(t, c.replay.phase.isPivotReady())
	assert.Equal(t, generation, c.replay.generation)
	assert.Equal(t, anchorSeq, c.replay.anchorSeq)
	assert.Equal(t, anchorHash, c.replay.anchorHash)
	assert.Same(t, suffix, c.replay.entries[links[2].seq])
	held, err := f.svc.GetLedgerByHash(anchorHash)
	require.NoError(t, err)
	require.NotNil(t, held)
	_, err = held.StateMapSnapshot()
	require.NoError(t, err)
}

func TestReplayReplacementAdvancesOnlyAfterVerificationAndResumesSuffix(t *testing.T) {
	f, links := newArmedReplay(t, 3)
	completeStandardReplayTestLink(t, f.router, links[2])
	completeStandardReplayTestLink(t, f.router, links[0])
	c := f.router.catchupReplay
	generation := c.replay.generation
	require.True(t, c.recovery.reserveReplacement(generation, links[1].seq, links[1].hash, 7, time.Now()))
	acquired := c.registry.Find(links[1].hash)
	require.NotNil(t, acquired)
	require.False(t, acquired.TransactionOnly())
	assert.Equal(t, links[0].hash, c.replay.anchorHash)
	assert.Equal(t, links[0].seq, c.replay.anchorSeq)
	completeIssue1863FullStatePivot(t, f.router, links[1])
	assert.Nil(t, c.replay.replacement)
	assert.Equal(t, generation, c.replay.generation)
	drainStandardReplayTestPipeline(t, f.router)
	for _, link := range links {
		held, err := f.svc.GetLedgerByHash(link.hash)
		require.NoError(t, err)
		require.NotNil(t, held)
		assert.Equal(t, link.ledger.Header().AccountHash, held.Header().AccountHash)
	}
}

func TestReplayReplacementTimeoutRetainsAnchorAndRetriesAfterCooldown(t *testing.T) {
	f, links := newReplayChain(t, 3)
	clock := inboundtest.NewFakeClock(time.Now())
	f.router.catchupReplay.registry.Tracker = inbound.NewTrackerWithClock(clock)
	armStandardReplayPipeline(t, f, links)
	completeStandardReplayTestLink(t, f.router, links[0])
	c := f.router.catchupReplay
	generation, anchor := c.replay.generation, c.replay.anchorHash
	require.True(t, c.recovery.reserveReplacement(generation, links[1].seq, links[1].hash, 7, time.Now()))
	old := c.registry.Find(links[1].hash)
	require.NotNil(t, old)
	c.failInboundAcquisition(old)
	assert.True(t, c.replay.phase.isActive())
	assert.Equal(t, anchor, c.replay.anchorHash)
	assert.Equal(t, generation, c.replay.generation)
	require.NotNil(t, c.replay.replacement)
	assert.Nil(t, c.replay.replacement.acquisition)
	assert.WithinDuration(t, time.Now().Add(time.Minute), c.replay.replacement.retryAt, 10*time.Second)
	c.recovery.retryReplacement(time.Now())
	assert.Nil(t, c.registry.Find(links[1].hash))
	clock.Advance(time.Minute + time.Nanosecond)
	c.registry.Sweep()
	c.recovery.retryReplacement(c.replay.replacement.retryAt)
	fresh := c.registry.Find(links[1].hash)
	require.NotNil(t, fresh)
	require.NotSame(t, old, fresh)
	c.failInboundAcquisition(old)
	assert.Same(t, fresh, c.registry.Find(links[1].hash))
	assert.Same(t, fresh, c.replay.replacement.acquisition)
}

func TestReplayReplacementRejectsStaleCancellation(t *testing.T) {
	f, links := newArmedReplay(t, 2)
	c := f.router.catchupReplay
	before := c.replay.identityLocked()
	require.True(t, c.recovery.reserveReplacement(before.generation, links[0].seq, links[0].hash, 7, time.Now()))
	acquisition := c.registry.Find(links[0].hash)
	require.NotNil(t, acquisition)
	_, canceled := c.replay.cancelIfCurrent(before, "stale_retarget")
	assert.False(t, canceled)
	assert.True(t, c.replay.phase.isActive())
	assert.Same(t, acquisition, c.replay.replacement.acquisition)
	current := c.replay.identityLocked()
	_, canceled = c.replay.cancelIfCurrent(current, "current_retarget")
	require.True(t, canceled)
	assert.Nil(t, c.replay.replacement)
	assert.Nil(t, c.registry.Find(links[0].hash))
	assert.NotEqual(t, links[0].hash, c.recovery.consensus.stepHash)
	c.failInboundAcquisition(acquisition)
	assert.False(t, c.replay.phase.isActive())
}

func TestReplayCompletionRetiresUnneededReplacement(t *testing.T) {
	f, links := newArmedReplay(t, 3)
	completeStandardReplayTestLink(t, f.router, links[2])
	completeStandardReplayTestLink(t, f.router, links[1])
	c := f.router.catchupReplay
	require.True(t, c.recovery.reserveReplacement(c.replay.generation, links[2].seq, links[2].hash, 7, time.Now()))
	acquisition := c.registry.Find(links[2].hash)
	require.NotNil(t, acquisition)
	completeStandardReplayTestLink(t, f.router, links[0])
	drainStandardReplayTestPipeline(t, f.router)
	assert.Nil(t, c.replay.replacement)
	assert.Nil(t, c.registry.Find(links[2].hash))
	assert.Equal(t, uint64(3), c.replayPipelineApplied.Load())
}

func TestReplayRecoveryRetains177AppliedLedgersAndPreparedSuffix(t *testing.T) {
	f, links := newReplayChain(t, 181)
	armStandardReplayPipeline(t, f, links[:3])
	c := f.router.catchupReplay
	target := links[len(links)-1]
	c.recordValidationCatchupTarget(target.seq, target.hash, 7, catchupSourceQuorum)
	require.True(t, c.recovery.continueFrozenPivotRecovery(target.seq, target.hash, 7))
	generation := c.replay.generation
	for _, link := range links[:177] {
		completeStandardReplayTestLink(t, f.router, link)
		drainStandardReplayTestPipeline(t, f.router)
	}
	require.Equal(t, uint64(177), c.replayPipelineApplied.Load())
	completeStandardReplayTestLink(t, f.router, links[178])
	completeStandardReplayTestLink(t, f.router, links[180])
	future := c.registry.Find(links[179].hash)
	require.NotNil(t, future)
	c.failInboundAcquisition(future)
	head := c.registry.Find(links[177].hash)
	require.NotNil(t, head)
	c.failInboundAcquisition(head)
	for attempt := uint8(0); attempt < standardReplayAvailabilityRetryLimit; attempt++ {
		f.net.selectLedgerPeers = ledgerPeers(uint64(8 + attempt))
		c.recovery.retryAvailability(time.Now())
		entry := c.replay.entries[links[177].seq]
		require.Equal(t, standardReplayAvailabilityRetryStarted, c.recovery.retryAvailability(entry.availabilityNextRetryAt))
		retry := c.registry.Find(links[177].hash)
		require.NotNil(t, retry)
		c.failInboundAcquisition(retry)
	}
	c.maintenanceTick()
	require.NotNil(t, c.replay.replacement)
	assert.Equal(t, generation, c.replay.generation)
	assert.Equal(t, links[176].hash, c.replay.anchorHash)
	assert.Equal(t, uint64(177), c.replayPipelineApplied.Load())
	assert.False(t, c.replay.entries[links[178].seq].readyAt.IsZero())
	assert.False(t, c.replay.entries[links[180].seq].readyAt.IsZero())
	assert.Equal(t, availabilityPending, c.replay.entries[links[179].seq].availability)
	assert.LessOrEqual(t, len(c.replay.entries), standardReplayPreparedLimit)
	completeIssue1863FullStatePivot(t, f.router, links[177])
	drainStandardReplayTestPipeline(t, f.router)
	require.Equal(t, links[178].hash, c.replay.anchorHash)
	f.net.selectLedgerPeers = ledgerPeers(11)
	c.recovery.retryAvailability(time.Now())
	entry := c.replay.entries[links[179].seq]
	require.Equal(t, standardReplayAvailabilityRetryStarted, c.recovery.retryAvailability(entry.availabilityNextRetryAt))
	completeStandardReplayTestLink(t, f.router, links[179])
	drainStandardReplayTestPipeline(t, f.router)
	assert.False(t, c.replay.phase.isActive())
	assert.Equal(t, uint64(180), c.replayPipelineApplied.Load())
	assert.Equal(t, generation, c.replay.generation)
	for _, link := range []standardReplayTestLink{links[176], links[177], links[180]} {
		held, err := f.svc.GetLedgerByHash(link.hash)
		require.NoError(t, err)
		require.NotNil(t, held)
		assert.Equal(t, link.ledger.Header().AccountHash, held.Header().AccountHash)
	}
}

func TestReplayReplacementAdoptsInFlightAncestorAndKeepsTarget(t *testing.T) {
	f, links := newArmedReplay(t, 5)
	c := f.router.catchupReplay
	completeStandardReplayTestLink(t, f.router, links[0])
	for _, link := range links[3:] {
		completeStandardReplayTestLink(t, f.router, link)
		c.recordAcquiredSeqHash(link.seq, link.hash, link.ledger.ParentHash())
	}
	target, pivot := links[4], links[2]
	c.recordValidationCatchupTarget(target.seq, target.hash, 7, catchupSourceQuorum)
	old := c.registry.Find(pivot.hash)
	require.NotNil(t, old)
	c.acquisitionMu.Lock()
	require.True(t, c.registry.discardInboundAcquisitionLocked(old))
	admission := c.admission.admitFullStateLocked(pivot.seq, pivot.hash, 7, fullStateAdmissionReplacement)
	c.unlockAcquisition()
	c.retireLegacyAcquisitions([]*inbound.Ledger{old})
	require.Equal(t, fullStateAdmissionStarted, admission.outcome)
	generation := c.replay.generation
	require.True(t, c.recovery.reserveReplacement(generation, links[1].seq, links[1].hash, 7, time.Now()))
	require.NotNil(t, c.replay.replacement)
	assert.Same(t, admission.acquisition, c.replay.replacement.acquisition)
	assert.Equal(t, pivot.hash, c.replay.replacement.hash)
	assert.Equal(t, target.hash, c.replay.targetHash)
	assert.Equal(t, links[0].hash, c.replay.anchorHash)
	completeIssue1863FullStatePivot(t, f.router, pivot)
	drainStandardReplayTestPipeline(t, f.router)
	assert.Equal(t, generation, c.replay.generation)
	assert.False(t, c.replay.phase.isActive())
	held, err := f.svc.GetLedgerByHash(target.hash)
	require.NoError(t, err)
	require.NotNil(t, held)
}

func TestReplayRetryReservesResidentCapacityDuringDelayedPivot(t *testing.T) {
	f, links := newReplayChain(t, 14)
	armStandardReplayPipeline(t, f, links[:3])
	c := f.router.catchupReplay
	target := links[len(links)-1]
	c.recordValidationCatchupTarget(target.seq, target.hash, 7, catchupSourceQuorum)
	require.True(t, c.recovery.continueFrozenPivotRecovery(target.seq, target.hash, 7))
	c.replay.phase = syncAcquiringPivot
	completeStandardReplayTestLink(t, f.router, links[0])
	c.replay.entries[links[0].seq].durable = true
	failed := c.registry.Find(links[1].hash)
	require.NotNil(t, failed)
	c.failInboundAcquisition(failed)
	require.True(t, c.replay.refill(7))
	c.replay.phase = syncPivotReady
	c.replay.drain()
	require.Equal(t, links[0].hash, c.replay.anchorHash)
	f.net.selectLedgerPeers = ledgerPeers(7)
	now := time.Now()
	require.Equal(t, standardReplayAvailabilityRetryWaiting, c.recovery.retryAvailability(now))
	require.Equal(t, standardReplayAvailabilityRetryStarted, c.recovery.retryAvailability(now.Add(time.Second)))
	assert.LessOrEqual(t, c.replay.residentCountLocked(), standardReplayPipelineWindow)
	active := 0
	for _, il := range c.registry.Active() {
		if il.TransactionOnly() {
			active++
		}
	}
	assert.LessOrEqual(t, active, standardReplayPipelineWindow)
}

func TestReplayReplacementCancellationClearsStandaloneStep(t *testing.T) {
	f, links := newReplayChain(t, 3)
	armStandardReplayPipeline(t, f, links[:2])
	c := f.router.catchupReplay
	require.True(t, c.recovery.reserveReplacement(c.replay.generation, links[2].seq, links[2].hash, 7, time.Now()))
	require.Equal(t, links[2].hash, c.recovery.consensus.stepHash)
	require.Nil(t, c.replay.entries[links[2].seq])
	_, canceled := c.replay.cancelIfCurrent(c.replay.identityLocked(), "test_cancel")
	require.True(t, canceled)
	assert.Zero(t, c.recovery.consensus.stepHash)
	assert.Nil(t, c.registry.Find(links[2].hash))
}

func TestReplayReplacementRemainsOwnedWhenTrustedTargetAdvances(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 6)
	armStandardReplayPipeline(t, f, links[:2])
	c := f.router.catchupReplay
	require.True(t, c.recovery.reserveReplacement(c.replay.generation, links[2].seq, links[2].hash, 7, time.Now()))
	replacement := c.registry.Find(links[2].hash)
	require.NotNil(t, replacement)
	target := links[5]
	c.recordValidationCatchupTarget(target.seq, target.hash, 7, catchupSourceQuorum)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(target.hash)))
	require.Equal(t, target.hash, c.replay.targetHash)
	now := time.Now()
	replacement.RearmTimer(now)
	for range 2 {
		now = now.Add(4 * time.Second)
		require.Equal(t, inbound.TimerEscalate, replacement.OnTimer(now))
		replacement.RearmTimer(now)
	}
	c.onLedgerFullyValidated(target.seq, target.hash)
	assert.Same(t, replacement, c.registry.Find(links[2].hash))
	require.NotNil(t, c.replay.replacement)
	assert.Same(t, replacement, c.replay.replacement.acquisition)
	assert.Equal(t, target.hash, c.replay.targetHash)
}
