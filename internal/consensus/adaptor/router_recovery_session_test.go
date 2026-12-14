package adaptor

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFrozenPivot(t *testing.T, hash [32]byte, opts ...fixtureOption) (*routerFixture, uint32) {
	t.Helper()
	f := newRouterFixture(t, append([]fixtureOption{withReplaySupport()}, opts...)...)
	seq := f.svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	require.True(t, f.router.catchupReplay.recovery.beginFrozenPivotRecovery(seq, hash, 7))
	return f, seq
}

func TestFrozenPivotRecoveryWaitsForUnknownSuccessorLink(t *testing.T) {
	pivotHash := [32]byte{0xa1}
	f, pivotSeq := newFrozenPivot(t, pivotHash)
	generation := f.router.catchupReplay.replay.generation
	require.True(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	require.True(t, f.router.catchupReplay.replay.phase.isActive())
	require.Equal(t, generation, f.router.catchupReplay.replay.generation)

	targetSeq := pivotSeq + 2
	targetHash := [32]byte{0xa3}
	require.True(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(targetSeq, targetHash, 7))
	require.True(t, f.router.catchupReplay.replay.phase.isActive())
	require.Equal(t, generation, f.router.catchupReplay.replay.generation)
	require.Equal(t, pivotSeq, f.router.catchupReplay.replay.pivotSeq)
	require.Equal(t, targetSeq, f.router.catchupReplay.replay.targetSeq)
	require.Empty(t, f.router.catchupReplay.replay.entries)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
}

func TestFrozenPivotRecoveryRejectsUnknownSequenceTarget(t *testing.T) {
	pivotHash := [32]byte{0xa4}
	f, pivotSeq := newFrozenPivot(t, pivotHash)
	generation := f.router.catchupReplay.replay.generation

	assert.False(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(0, [32]byte{0xa5}, 7))
	assert.True(t, f.router.catchupReplay.replay.phase.isActive())
	assert.Equal(t, generation, f.router.catchupReplay.replay.generation)
	assert.Equal(t, pivotSeq, f.router.catchupReplay.replay.targetSeq)
	assert.Equal(t, pivotHash, f.router.catchupReplay.replay.targetHash)
}

func TestFrozenPivotRecoverySurvivesUnknownSequenceConsensusRequest(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0xa5}
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	pivotAcquisition := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivotAcquisition)
	generation := r.catchupReplay.replay.generation

	// Reproduce startup ordering from issue #1668: peer status starts the
	// frozen pivot, then consensus asks for the same hash before lookupSeqForHash
	// can resolve its sequence. The exact request must join the frozen session,
	// not cancel it and replace it with an ordinary seq=0 acquisition.
	require.NoError(t, a.RequestLedger(consensus.LedgerID(pivotHash)))

	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.Equal(t, pivotSeq, r.catchupReplay.replay.pivotSeq)
	assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
	assert.Same(t, pivotAcquisition, r.catchupReplay.registry.Find(pivotHash))
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
}

func TestHashOnlyConsensusAcquisitionPromotesAfterHeaderResolution(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t,
		withPeerSessions(&testPeerSessions{connected: map[peermanagement.PeerID]bool{7: true}}))
	closed := svc.GetClosedLedgerIndex()
	rootHash, rootData, _ := buildSelfHealSourceState(t)
	pivotHeader := header.LedgerHeader{
		CloseTimeResolution: 10,
		LedgerIndex:         closed + maxForwardDeltaGap + 1,
		ParentHash:          [32]byte{0x91},
		AccountHash:         rootHash,
		CloseTime:           time.Unix(1_700_000_200, 0),
	}
	pivotHeader.Hash = header.CalculateHash(pivotHeader)

	// Consensus arrives before any hash -> sequence bookkeeping, reproducing
	// the live startup order. This creates one ordinary hash-only acquisition.
	sender.acquisitionPeers = []uint64{7}
	require.NoError(t, r.catchupReplay.requestConsensusLedger(consensus.LedgerID(pivotHeader.Hash)))
	pivotAcquisition := r.catchupReplay.registry.Find(pivotHeader.Hash)
	require.NotNil(t, pivotAcquisition)
	require.True(t, pivotAcquisition.SequenceInitiallyUnknown())
	require.Zero(t, pivotAcquisition.Seq())
	require.False(t, r.catchupReplay.replay.phase.isActive())
	require.Len(t, r.catchupReplay.registry.Active(), 1)

	// The verified base header resolves the sequence. The router must promote
	// the same in-flight object to the frozen session without issuing a second
	// full-state request.
	require.True(t, r.handleInboundLedgerData(pivotAcquisition, &message.LedgerData{
		LedgerHash: pivotHeader.Hash[:],
		InfoType:   message.LedgerInfoBase,
		Nodes: []message.LedgerNode{
			{NodeData: header.AddRaw(pivotHeader, false)},
			{NodeData: rootData},
		},
	}, 7))
	require.Equal(t, pivotHeader.LedgerIndex, pivotAcquisition.Seq())
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, pivotHeader.LedgerIndex, r.catchupReplay.replay.pivotSeq)
	require.Equal(t, pivotHeader.Hash, r.catchupReplay.replay.pivotHash)
	require.Same(t, pivotAcquisition, r.catchupReplay.registry.Find(pivotHeader.Hash))
	require.Len(t, r.catchupReplay.registry.Active(), 1)

	// A newly observed successor is now collected as transaction-only replay
	// data while the pivot's state walk remains in flight.
	nextSeq := pivotHeader.LedgerIndex + 1
	nextHash := [32]byte{0xa2}
	r.catchupReplay.recordSeqHash(nextSeq, nextHash, pivotHeader.Hash, true)
	trackCatchupPeer(r, 7, nextSeq, nextHash)
	require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(nextSeq, nextHash, 7))
	nextAcquisition := r.catchupReplay.registry.Find(nextHash)
	require.NotNil(t, nextAcquisition)
	assert.True(t, nextAcquisition.TransactionOnly())
}

func TestFrozenPivotRecoveryKeepsExactConsensusTarget(t *testing.T) {
	pivotHash := [32]byte{0xa6}
	exactHash := [32]byte{0xa7}
	movingHash := [32]byte{0xa8}
	f, pivotSeq := newFrozenPivot(t, pivotHash)
	require.True(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(pivotSeq+1, exactHash, 7))
	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.recovery.consensus.targetHash = exactHash
	f.router.catchupReplay.acquisitionMu.Unlock()

	require.True(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(pivotSeq+2, movingHash, 7))
	assert.Equal(t, pivotSeq+2, f.router.catchupReplay.replay.targetSeq)
	assert.Equal(t, movingHash, f.router.catchupReplay.replay.targetHash)
	assert.Equal(t, exactHash, f.router.catchupReplay.recovery.consensus.targetHash)
}

func TestFrozenPivotRecoveryAdvancesConsensusTargetOnTrustedEvidence(t *testing.T) {
	pivotHash := [32]byte{0xa9}
	exactHash := [32]byte{0xaa}
	validatedHash := [32]byte{0xab}
	f, pivotSeq := newFrozenPivot(t, pivotHash)
	require.True(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(pivotSeq+1, exactHash, 7))
	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.recovery.consensus.targetHash = exactHash
	f.router.catchupReplay.acquisitionMu.Unlock()
	f.router.catchupReplay.recordValidationCatchupTarget(
		pivotSeq+2, validatedHash, 7, catchupSourceQuorum,
	)

	require.True(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(pivotSeq+2, validatedHash, 7))
	assert.Equal(t, validatedHash, f.router.catchupReplay.replay.targetHash)
	assert.Equal(t, validatedHash, f.router.catchupReplay.recovery.consensus.targetHash)
}

func TestFrozenPivotRecoveryCancelsConflictingPivotEvidence(t *testing.T) {
	pivotHash := [32]byte{0xb1}
	f, pivotSeq := newFrozenPivot(t, pivotHash)
	generation := f.router.catchupReplay.replay.generation

	require.False(t, f.router.catchupReplay.recovery.continueFrozenPivotRecovery(pivotSeq, [32]byte{0xb2}, 7))
	assert.False(t, f.router.catchupReplay.replay.phase.isActive())
	assert.Greater(t, f.router.catchupReplay.replay.generation, generation)
	assert.Nil(t, f.router.catchupReplay.registry.Find(pivotHash))
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
}

func TestFrozenPivotRecoveryFailureReleasesPivotGeneration(t *testing.T) {
	pivotHash := [32]byte{0xc1}
	f, _ := newFrozenPivot(t, pivotHash)
	generation := f.router.catchupReplay.replay.generation
	released := 0
	f.router.catchupReplay.replay.baseRelease = func() { released++ }

	f.router.catchupReplay.discardFailedInboundAcquisition(f.router.catchupReplay.registry.Find(pivotHash), nil)
	assert.False(t, f.router.catchupReplay.replay.phase.isActive())
	assert.Greater(t, f.router.catchupReplay.replay.generation, generation)
	assert.Nil(t, f.router.catchupReplay.registry.Find(pivotHash))
	assert.Equal(t, 1, released)
}

func TestFrozenPivotRecoveryDoesNotStartForHeldLedger(t *testing.T) {
	f, parent := newReplayParent(t)
	r, svc := f.router, f.svc
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, parent)
	storeRecoveryLedger(t, svc, pivot)

	generation := r.catchupReplay.replay.generation
	assert.False(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestLegacyFullStateAcquisitionDoesNotStartForHeldLedger(t *testing.T) {
	f, parent := newReplayParent(t)
	r, svc := f.router, f.svc
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, parent)
	storeRecoveryLedger(t, svc, pivot)

	r.catchupReplay.startLedgerAcquisitionLegacy(pivotSeq, pivotHash, 7)

	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestLedgerBuiltRetiresFrozenPivotAndContinuesCatchup(t *testing.T) {
	f, parent := newReplayParent(t)
	r, svc := f.router, f.svc
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, parent)
	_, successor, successorHash, successorSeq := buildSuccessorAgainstParent(t, pivot)
	_, _, targetHash, targetSeq := buildSuccessorAgainstParent(t, successor)
	trackCatchupPeer(r, 7, targetSeq, targetHash)
	r.catchupReplay.recordSeqHash(pivotSeq, pivotHash, parent.Hash(), true)
	r.catchupReplay.recordSeqHash(successorSeq, successorHash, pivotHash, true)
	r.catchupReplay.recordSeqHash(targetSeq, targetHash, successorHash, true)
	r.catchupReplay.recordValidationCatchupTarget(targetSeq, targetHash, 7, catchupSourceQuorum)

	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.recovery.consensus.targetHash = targetHash
	r.catchupReplay.acquisitionMu.Unlock()
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	released := 0
	r.catchupReplay.replay.baseRelease = func() { released++ }
	require.NotNil(t, r.catchupReplay.registry.Find(pivotHash))
	require.NoError(t, pivot.SetValidated())
	require.NoError(t, svc.SwitchToPreferredLedger(pivot))

	r.catchupReplay.onLedgerBuilt(pivotSeq, pivotHash)

	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	assert.Equal(t, 1, released)
	assert.Equal(t, targetHash, r.catchupReplay.recovery.consensus.targetHash)
	assert.Zero(t, r.catchupReplay.recovery.consensus.stepHash)
	assert.True(t, r.catchupReplay.registry.isAcquiring(successorHash))
}

func TestLedgerFullyValidatedRetiresHeldFrozenPivot(t *testing.T) {
	f, parent := newReplayParent(t)
	r, svc := f.router, f.svc
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, parent)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	require.NoError(t, pivot.SetValidated())
	require.NoError(t, svc.SwitchToPreferredLedger(pivot))

	r.catchupReplay.onLedgerFullyValidated(pivotSeq, pivotHash)

	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
}

func TestConsensusCatchupRetiresLocallySatisfiedFrozenPivot(t *testing.T) {
	f, parent := newReplayParent(t)
	r, svc := f.router, f.svc
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, parent)
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	r.catchupReplay.recordValidationCatchupTarget(pivotSeq, pivotHash, 7, catchupSourceQuorum)
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.recovery.consensus.targetHash = pivotHash
	r.catchupReplay.acquisitionMu.Unlock()
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	require.NoError(t, pivot.SetValidated())
	require.NoError(t, svc.SwitchToPreferredLedger(pivot))

	r.catchupReplay.armConsensusCatchup()

	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	assert.Equal(t, consensusRecovery{}, r.catchupReplay.recovery.consensus)
	assert.Equal(t, uint64(1), r.FastSyncMetrics().RecoveryLocallySatisfied)
}

func TestConsensusCatchupHandsHeldPivotToConsensus(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, svc := f.router, f.svc
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, parent)
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	r.catchupReplay.recordValidationCatchupTarget(pivotSeq, pivotHash, 7, catchupSourceQuorum)
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.recovery.consensus.targetHash = pivotHash
	r.catchupReplay.acquisitionMu.Unlock()
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	storeRecoveryLedger(t, svc, pivot)

	r.catchupReplay.armConsensusCatchup()

	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	assert.Equal(t, []consensus.LedgerID{consensus.LedgerID(pivotHash)}, engine.getLedgers())
	assert.Equal(t, pivotSeq, r.catchupReplay.recovery.consensus.anchorSeq)
	assert.Equal(t, pivotHash, r.catchupReplay.recovery.consensus.anchorHash)
	assert.Zero(t, r.catchupReplay.recovery.consensus.targetHash)
	assert.Zero(t, r.catchupReplay.recovery.consensus.stepHash)
}

func TestFrozenPivotRecoveryWaitsForRetryCooldownWithoutGenerationChurn(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0xc2}
	r.catchupReplay.admission.markFailedCatchupAcquisition(pivotHash)

	generation := r.catchupReplay.replay.generation
	assert.False(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	r.catchupReplay.acquisitionMu.Lock()
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, frozenPivotPendingIntent{seq: pivotSeq, hash: pivotHash, peerID: 7}, r.catchupReplay.recovery.pendingFrozenPivot)
	r.catchupReplay.acquisitionMu.Unlock()
	require.Nil(t, r.catchupReplay.registry.Find(pivotHash))
}

func TestFrozenPivotRecoveryRebootstrapsAfterTwoNoProgressWindows(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	started := time.Unix(100, 0)
	targetHash := [32]byte{0xd1}
	trackCatchupPeer(r, 7, 200, targetHash)
	r.catchupReplay.recordValidationCatchupTarget(200, targetHash, 7, catchupSourceQuorum)
	r.catchupReplay.replay.replaySession = replaySession{
		generation:       3,
		phase:            syncPivotReady,
		pivotSeq:         100,
		anchorSeq:        100,
		targetSeq:        200,
		targetHash:       targetHash,
		entries:          make(map[uint32]*standardReplayEntry),
		progressSampleAt: started,
		sampleAnchorSeq:  100,
	}

	assert.False(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(started.Add(standardReplayProgressWindow)))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, uint8(1), r.catchupReplay.replay.stalledSamples)

	assert.True(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(started.Add(2*standardReplayProgressWindow)))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.True(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, uint64(3), r.catchupReplay.replay.generation)
	assert.Equal(t, uint32(100), r.catchupReplay.replay.pivotSeq)
	require.NotNil(t, r.catchupReplay.replay.replacement)
	assert.Equal(t, targetHash, r.catchupReplay.replay.replacement.hash)
	pivot := r.catchupReplay.registry.Find(targetHash)
	require.NotNil(t, pivot)
	assert.False(t, pivot.TransactionOnly())
	assert.Equal(t, uint64(1), r.FastSyncMetrics().ReplayPipelineFallbacks)
}

func TestFrozenPivotRecoveryRebootstrapWaitsForProvisionalFullState(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	started := time.Unix(100, 0)
	_, anchor, oldPivotHash, frontierSeq := buildSuccessorAgainstParent(t, svc.GetClosedLedger())
	storeRecoveryLedger(t, svc, anchor)
	obsoleteSeq := frontierSeq + 50
	obsoleteHash := [32]byte{0xd2}
	targetSeq := obsoleteSeq + 50
	targetHash := [32]byte{0xd3}

	trackCatchupPeer(r, 7, targetSeq, targetHash)
	r.catchupReplay.recordValidationCatchupTarget(targetSeq, targetHash, 7, catchupSourceQuorum)
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.admission.admitFullStateLocked(obsoleteSeq, obsoleteHash, 7, fullStateAdmissionCatchup)
	r.catchupReplay.replay.replaySession = replaySession{
		generation:       3,
		phase:            syncPivotReady,
		pivotSeq:         frontierSeq,
		pivotHash:        oldPivotHash,
		anchorSeq:        frontierSeq,
		anchorHash:       oldPivotHash,
		targetSeq:        targetSeq,
		targetHash:       targetHash,
		entries:          make(map[uint32]*standardReplayEntry),
		progressSampleAt: started,
		sampleAnchorSeq:  frontierSeq,
		stalledSamples:   standardReplayStallWindows - 1,
	}
	r.catchupReplay.unlockAcquisition()
	require.NotNil(t, r.catchupReplay.registry.Find(obsoleteHash))

	require.True(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(started.Add(standardReplayProgressWindow)))

	blocker := r.catchupReplay.registry.Find(obsoleteHash)
	require.NotNil(t, blocker)
	assert.Nil(t, r.catchupReplay.registry.Find(targetHash))
	assert.Equal(t, uint64(3), r.catchupReplay.replay.generation)
	r.catchupReplay.failInboundAcquisition(blocker)
	r.catchupReplay.recovery.retryReplacement(time.Now())
	replacement := r.catchupReplay.registry.Find(targetHash)
	require.NotNil(t, replacement)
	assert.False(t, replacement.TransactionOnly())
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.True(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, frontierSeq, r.catchupReplay.replay.pivotSeq)
	assert.Equal(t, oldPivotHash, r.catchupReplay.replay.pivotHash)
	replacementGeneration := r.catchupReplay.replay.generation
	assert.False(t, r.completeFrozenPivotAcquisition(&header.LedgerHeader{
		LedgerIndex: frontierSeq,
		Hash:        oldPivotHash,
	}, false))
	assert.Equal(t, replacementGeneration, r.catchupReplay.replay.generation)
	assert.Equal(t, oldPivotHash, r.catchupReplay.replay.pivotHash)
}

func TestPendingConsensusLedgerReportsBlockedStart(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	targetHash := [32]byte{0xA4}
	r.catchupReplay.recovery.consensus.targetHash = targetHash
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.admission.catchupFailures = map[[32]byte]time.Time{targetHash: time.Now().Add(time.Minute)}
	r.catchupReplay.acquisitionMu.Unlock()

	require.False(t, r.catchupReplay.armPendingConsensusLedger())
	assert.Nil(t, r.catchupReplay.registry.Find(targetHash))
	assert.Equal(t, consensusRecovery{targetHash: targetHash}, r.catchupReplay.recovery.consensus)
}

func TestFrozenPivotRecoveryBackpressuresAtPreparedCapacity(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	var logs bytes.Buffer
	r.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	r.catchupReplay.logger = r.logger
	pivotSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	pivotHash := [32]byte{0xd4}
	r.catchupReplay.replay.backpressured = true
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	require.False(t, r.catchupReplay.replay.backpressured)
	pivotAcquisition := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivotAcquisition)
	generation := r.catchupReplay.replay.generation
	parentHash := pivotHash

	for offset := uint32(1); offset <= standardReplayPreparedLimit+1; offset++ {
		seq := pivotSeq + offset
		var hash [32]byte
		hash[0] = 0xd5
		binary.BigEndian.PutUint32(hash[len(hash)-4:], seq)
		r.catchupReplay.recordSeqHash(seq, hash, parentHash, true)
		trackCatchupPeer(r, 7, seq, hash)
		r.catchupReplay.recordValidationCatchupTarget(seq, hash, 7, catchupSourceQuorum)
		require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(seq, hash, 7))

		r.catchupReplay.acquisitionMu.Lock()
		for _, entry := range r.catchupReplay.replay.entries {
			if entry.acquisition == nil {
				continue
			}
			require.True(t, r.catchupReplay.registry.DiscardExpected(entry.acquisition))
			entry.acquisition = nil
			entry.durable = true
		}
		r.catchupReplay.acquisitionMu.Unlock()
		parentHash = hash
	}

	assert.False(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(time.Now()))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.False(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.Equal(t, pivotSeq, r.catchupReplay.replay.pivotSeq)
	assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
	assert.Same(t, pivotAcquisition, r.catchupReplay.registry.Find(pivotHash))
	assert.Len(t, r.catchupReplay.replay.entries, standardReplayPreparedLimit)
	metrics := r.FastSyncMetrics()
	assert.Equal(t, generation, metrics.ReplayPipelineGeneration)
	assert.Equal(t, pivotSeq, metrics.ReplayPipelinePivotSeq)
	assert.Equal(t, pivotSeq+standardReplayPreparedLimit, metrics.ReplayPipelinePreparedTailSeq)
	assert.Equal(t, uint32(standardReplayPreparedLimit), metrics.ReplayPipelinePreparedLimit)
	assert.Equal(t, uint32(standardReplayPreparedLimit), metrics.ReplayPipelineDepth)
	assert.Equal(t, pivotSeq+standardReplayPreparedLimit+1, metrics.ReplayPipelineTrustedHeadSeq)
	assert.Equal(t, uint64(1), metrics.ReplayPipelineBackpressureEvents)
	assert.Zero(t, metrics.ReplayPipelineFallbacks)
	assert.Zero(t, metrics.ReplayPipelineRetargetFailures)
	assert.Contains(t, logs.String(), `"msg":"standard replay collector paused at prepared capacity"`)
	assert.Contains(t, logs.String(), `"prepared_occupancy":2048`)
	assert.NotContains(t, logs.String(), "retargeting frozen recovery")
}

func TestFrozenPivotBackpressureRefillsAsReplayDrains(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	r.engine = engine
	r.catchupReplay.engine = r.engine
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, closed)
	head := buildStandardReplayTestChain(t, r, pivot, 1)[0]

	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	generation := r.catchupReplay.replay.generation
	trackCatchupPeer(r, 7, head.seq, head.hash)
	require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(head.seq, head.hash, 7))
	completeStandardReplayTestLink(t, r, head)

	r.catchupReplay.acquisitionMu.Lock()
	var tailHash [32]byte
	for offset := uint32(2); offset <= standardReplayPreparedLimit; offset++ {
		seq := pivotSeq + offset
		tailHash = [32]byte{0xe1}
		binary.BigEndian.PutUint32(tailHash[len(tailHash)-4:], seq)
		r.catchupReplay.replay.entries[seq] = &standardReplayEntry{
			generation: r.catchupReplay.replay.generation,
			seq:        seq,
			hash:       tailHash,
			durable:    true,
		}
	}
	r.catchupReplay.replay.collectSeq = pivotSeq + standardReplayPreparedLimit
	r.catchupReplay.replay.collectHash = tailHash
	r.catchupReplay.acquisitionMu.Unlock()

	nextSeq := pivotSeq + standardReplayPreparedLimit + 1
	nextHash := [32]byte{0xe2}
	r.catchupReplay.recordSeqHash(nextSeq, nextHash, tailHash, true)
	trackCatchupPeer(r, 7, nextSeq, nextHash)
	r.catchupReplay.recordValidationCatchupTarget(nextSeq, nextHash, 7, catchupSourceQuorum)
	require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(nextSeq, nextHash, 7))
	assert.Nil(t, r.catchupReplay.registry.Find(nextHash))
	assert.Len(t, r.catchupReplay.replay.entries, standardReplayPreparedLimit)

	pivotAcquisition := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivotAcquisition)
	storeRecoveryLedger(t, svc, pivot)
	require.True(t, r.catchupReplay.registry.RemoveExpectedWithSnapshot(
		pivotAcquisition, pivotAcquisition.Snapshot(), true,
	))
	pivotHeader := pivot.Header()
	require.True(t, r.completeFrozenPivotAcquisition(&pivotHeader, false))

	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.True(t, r.catchupReplay.replay.phase.isPivotReady())
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.Equal(t, pivotSeq, r.catchupReplay.replay.pivotSeq)
	assert.Equal(t, head.seq, r.catchupReplay.replay.anchorSeq)
	assert.Len(t, r.catchupReplay.replay.entries, standardReplayPreparedLimit)
	next := r.catchupReplay.replay.entries[nextSeq]
	require.NotNil(t, next)
	assert.NotNil(t, next.acquisition)
	assert.Same(t, next.acquisition, r.catchupReplay.registry.Find(nextHash))
	assert.Equal(t, uint64(1), r.FastSyncMetrics().ReplayPipelineApplied)
}

func TestFrozenPivotRecoveryReplaysToMovingTrustedHead(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	r.engine = engine
	r.catchupReplay.engine = r.engine
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, closed)
	links := buildStandardReplayTestChain(t, r, pivot, 3)

	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	released := 0
	r.catchupReplay.replay.baseRelease = func() { released++ }
	initialHead := links[len(links)-1]
	trackCatchupPeer(r, 7, initialHead.seq, initialHead.hash)
	r.catchupReplay.recordValidationCatchupTarget(initialHead.seq, initialHead.hash, 7, catchupSourceQuorum)
	require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(initialHead.seq, initialHead.hash, 7))
	for _, link := range links {
		completeStandardReplayTestLink(t, r, link)
	}

	movingLinks := buildStandardReplayTestChain(t, r, initialHead.ledger, 2)
	trustedHead := movingLinks[len(movingLinks)-1]
	trackCatchupPeer(r, 7, trustedHead.seq, trustedHead.hash)
	r.catchupReplay.recordValidationCatchupTarget(trustedHead.seq, trustedHead.hash, 7, catchupSourceQuorum)
	require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(trustedHead.seq, trustedHead.hash, 7))
	for _, link := range movingLinks {
		completeStandardReplayTestLink(t, r, link)
	}
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.replay.backpressured = true
	r.catchupReplay.acquisitionMu.Unlock()

	pivotAcquisition := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivotAcquisition)
	storeRecoveryLedger(t, svc, pivot)
	require.True(t, r.catchupReplay.registry.RemoveExpectedWithSnapshot(
		pivotAcquisition, pivotAcquisition.Snapshot(), true,
	))
	pivotHeader := pivot.Header()
	require.True(t, r.completeFrozenPivotAcquisition(&pivotHeader, false))

	wantApplied := uint64(len(links) + len(movingLinks))
	for r.FastSyncMetrics().ReplayPipelineApplied < wantApplied {
		select {
		case <-r.catchupReplay.replay.drainWake:
			r.catchupReplay.replay.drain()
		default:
			require.FailNow(t, "replay apply batch did not reschedule through the router loop")
		}
	}

	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, 1, released)
	assert.False(t, r.catchupReplay.replay.backpressured)
	assert.Equal(t, wantApplied, r.FastSyncMetrics().ReplayPipelineApplied)
	storedHead, err := svc.GetLedgerByHash(trustedHead.hash)
	require.NoError(t, err)
	require.NotNil(t, storedHead)
	assert.Equal(t, trustedHead.seq, storedHead.Sequence())
	switched := engine.getLedgers()
	require.NotEmpty(t, switched)
	assert.Equal(t, consensus.LedgerID(trustedHead.hash), switched[len(switched)-1])
	assert.Equal(t, consensus.OpModeTracking, r.adaptor.GetOperatingMode())
}

func TestFrozenPivotRecoveryKeepsAdvancingReplayAtMovingTipRate(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	started := time.Unix(200, 0)
	r.catchupReplay.replay.replaySession = replaySession{
		generation:       5,
		phase:            syncPivotReady,
		pivotSeq:         100,
		anchorSeq:        100,
		targetSeq:        200,
		targetHash:       [32]byte{0xe1},
		entries:          make(map[uint32]*standardReplayEntry),
		progressSampleAt: started,
		sampleAnchorSeq:  100,
		stalledSamples:   1,
	}
	r.catchupReplay.replay.anchorSeq = 110
	r.catchupReplay.replay.targetSeq = 210

	assert.False(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(started.Add(standardReplayProgressWindow)))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Zero(t, r.catchupReplay.replay.stalledSamples)
	assert.Equal(t, uint64(5), r.catchupReplay.replay.generation)
}

func TestFrozenPivotRecoveryDoesNotTimeoutPivotDownload(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	pivotHash := [32]byte{0xf1}
	trackCatchupPeer(r, 7, 100, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(100, pivotHash, 7))
	generation := r.catchupReplay.replay.generation
	pivot := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivot)

	assert.False(t, r.catchupReplay.recovery.rebootstrapFrozenPivotIfStalled(time.Now().Add(24*time.Hour)))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.Same(t, pivot, r.catchupReplay.registry.Find(pivotHash))
}

func TestFrozenPivotBootstrapFailureRearmsTrustedTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	base := svc.GetValidatedLedger()
	svc.SetValidatedLedgerAgeClock(func() time.Time { return base.CloseTime().Add(90 * time.Second) })
	pivot := completedCatchUpAcquisition(t, svc.GetClosedLedgerIndex()+10)
	pivotSeq, pivotHash := pivot.Seq(), pivot.Hash()
	r.catchupReplay.registry.Track(pivot)
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))

	replacement := completedCatchUpAcquisition(t, pivotSeq+10)
	trackCatchupPeer(r, 7, replacement.Seq(), replacement.Hash())
	r.catchupReplay.recordValidationCatchupTarget(
		replacement.Seq(), replacement.Hash(), 7, catchupSourceQuorum,
	)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	r.lifecycleMu.Lock()
	r.lifecycleCtx = canceled
	r.lifecycleMu.Unlock()
	t.Cleanup(func() {
		r.lifecycleMu.Lock()
		r.lifecycleCtx = context.Background()
		r.lifecycleMu.Unlock()
	})

	r.catchupReplay.completeInboundLedger(pivot)

	assert.Nil(t, r.catchupReplay.registry.Find(pivotHash))
	assert.False(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, replacement.Seq(), r.catchupReplay.view.Target().seq)
	assert.Equal(t, replacement.Hash(), r.catchupReplay.view.Target().hash)
	require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	assert.Equal(t, replacement.Seq(), f.net.calls("RequestLedgerHeaderFromPeer")[0].seq)
	assert.Equal(t, replacement.Hash(), f.net.calls("RequestLedgerHeaderFromPeer")[0].hash)
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestFrozenPivotHandoffKeepsSessionWhenTargetAdvances(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	_, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, closed)
	links := buildStandardReplayTestChain(t, r, pivot, 1)
	r.catchupReplay.recordSeqHash(pivotSeq, pivotHash, closed.Hash(), true)
	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.recovery.consensus.targetHash = pivotHash
	r.catchupReplay.acquisitionMu.Unlock()
	require.True(t, r.catchupReplay.recovery.beginFrozenPivotRecovery(pivotSeq, pivotHash, 7))
	pivotAcquisition := r.catchupReplay.registry.Find(pivotHash)
	require.NotNil(t, pivotAcquisition)
	generation := r.catchupReplay.replay.generation

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r.engine = &mockEngine{
		switchResult: consensus.LedgerSwitchAccepted,
		switchHook: func(consensus.LedgerID) {
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	}
	r.catchupReplay.engine = r.engine
	storeRecoveryLedger(t, svc, pivot)
	require.True(t, r.catchupReplay.registry.RemoveExpectedWithSnapshot(
		pivotAcquisition, pivotAcquisition.Snapshot(), true,
	))
	pivotHeader := pivot.Header()
	done := make(chan bool, 1)
	go func() {
		done <- r.completeFrozenPivotAcquisition(&pivotHeader, true)
	}()

	select {
	case <-entered:
	case <-time.After(progressTimeout):
		t.Fatal("pivot did not reach the handoff barrier")
	}
	trackCatchupPeer(r, 7, links[0].seq, links[0].hash)
	require.NoError(t, a.RequestLedger(consensus.LedgerID(links[0].hash)))
	assert.True(t, r.catchupReplay.replay.phase.isActive())
	assert.Equal(t, generation, r.catchupReplay.replay.generation)
	assert.Equal(t, pivotHash, r.catchupReplay.replay.pivotHash)
	next := r.catchupReplay.registry.Find(links[0].hash)
	require.NotNil(t, next)
	assert.True(t, next.TransactionOnly())

	close(release)
	select {
	case handled := <-done:
		assert.True(t, handled)
	case <-time.After(progressTimeout):
		t.Fatal("pivot did not leave the handoff barrier")
	}
}

func (r *Router) completeFrozenPivotAcquisition(h *header.LedgerHeader, initialCandidate bool) bool {
	if h == nil {
		return false
	}
	r.catchupReplay.acquisitionMu.Lock()
	acquisition := r.catchupReplay.registry.Find(h.Hash)
	if acquisition == nil {
		acquisition = inbound.New(h.Hash, h.LedgerIndex, 0, r.logger)
	}
	handoff, claimed := r.catchupReplay.replay.claimHandoffLocked(acquisition)
	r.catchupReplay.acquisitionMu.Unlock()
	return claimed && r.catchupReplay.recovery.completeFrozenPivotAcquisitionOwned(h, initialCandidate, handoff)
}
