package adaptor

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue1677RecheckingHistorian struct {
	*stubHistorian
	calls int
}

func (h *issue1677RecheckingHistorian) RecheckFullyValidated(
	ledgerID consensus.LedgerID,
	seq uint32,
) ([]*consensus.Validation, int, bool) {
	h.calls++
	return []*consensus.Validation{{
		LedgerID:  ledgerID,
		LedgerSeq: seq,
		SignTime:  time.Now(),
		Full:      true,
	}}, 1, true
}

type issue1677CanAcceptResult struct {
	acceptable bool
	err        error
}

type issue1677EngineProbe struct {
	*rcl.Engine
	entered chan consensus.LedgerID
	result  chan issue1677CanAcceptResult
}

func (p *issue1677EngineProbe) CanAcceptLedger(id consensus.LedgerID) (bool, error) {
	p.entered <- id
	acceptable, err := p.Engine.CanAcceptLedger(id)
	p.result <- issue1677CanAcceptResult{acceptable: acceptable, err: err}
	return acceptable, err
}

func TestRouter_Issue1668FrozenPivotCollectsAndReplaysMovingHead(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)

	_, pivot, pivotHash, pivotSeq := buildSuccessorAgainstParent(t, closed)
	r.catchupReplay.recordSeqHash(pivotSeq, pivotHash, [32]byte{}, false)
	links := buildStandardReplayTestChain(t, r, pivot, maxForwardDeltaGap+16)
	sender.mu.Lock()
	sender.peerSupportsReplay = false
	sender.mu.Unlock()

	trackCatchupPeer(r, 7, pivotSeq, pivotHash)
	require.NoError(t, a.RequestLedger(consensus.LedgerID(pivotHash)))
	pivotAcquisition := r.catchupReplay.fetchTracker.Find(pivotHash)
	require.NotNil(t, pivotAcquisition)
	require.False(t, pivotAcquisition.TransactionOnly())
	generation := r.catchupReplay.standardReplay.generation

	initialHead := links[11]
	trackCatchupPeer(r, 7, initialHead.seq, initialHead.hash)
	r.catchupReplay.onLedgerFullyValidated(initialHead.seq, initialHead.hash)
	require.Equal(t, initialHead.seq, r.catchupReplay.standardReplay.targetSeq)
	require.Equal(t, standardReplayPipelineWindow, r.catchupReplay.standardReplayResidentCountLocked())
	for i := range standardReplayPipelineWindow {
		completeStandardReplayTestLink(t, r, links[i])
	}
	for i := range standardReplayPipelineWindow {
		stored, _ := svc.GetLedgerByHash(links[i].hash)
		assert.Nil(t, stored)
	}

	storeRecoveryLedger(t, svc, pivot)
	require.True(t, r.catchupReplay.fetchTracker.RemoveExpectedWithSnapshot(
		pivotAcquisition, pivotAcquisition.Snapshot(), true,
	))
	pivotHeader := pivot.Header()
	require.True(t, r.completeFrozenPivotAcquisition(&pivotHeader, true))
	require.True(t, r.catchupReplay.standardReplay.initialCandidate)
	require.True(t, r.catchupReplay.standardReplay.isApplying())
	// A busy runner may exhaust the time budget before the full window is stored.
	drainStandardReplayTestPipeline(t, r)
	for i := range standardReplayPipelineWindow {
		stored, lookupErr := svc.GetLedgerByHash(links[i].hash)
		require.NoError(t, lookupErr)
		require.NotNil(t, stored)
	}

	completeStandardReplayTestLink(t, r, links[8])
	completeStandardReplayTestLink(t, r, links[9])
	drainStandardReplayTestPipeline(t, r)
	require.Equal(t, links[9].seq, r.catchupReplay.standardReplay.anchorSeq)

	movedHead := links[maxForwardDeltaGap+8]
	trackCatchupPeer(r, 7, movedHead.seq, movedHead.hash)
	r.catchupReplay.onLedgerFullyValidated(movedHead.seq, movedHead.hash)
	assert.Equal(t, generation, r.catchupReplay.standardReplay.generation)
	assert.Equal(t, pivotSeq, r.catchupReplay.standardReplay.pivotSeq)
	assert.Equal(t, pivotHash, r.catchupReplay.standardReplay.pivotHash)
	assert.Equal(t, movedHead.seq, r.catchupReplay.standardReplay.targetSeq)
	assert.Equal(t, movedHead.hash, r.catchupReplay.standardReplay.targetHash)
	assert.NotNil(t, r.catchupReplay.fetchTracker.Find(links[10].hash))

	pivotRequests := 0
	for _, call := range sender.legacyCalls() {
		if call.hash == pivotHash {
			pivotRequests++
		}
	}
	assert.Equal(t, 1, pivotRequests)
}

func TestRouter_Issue1677ConsensusRecoveryCallbackDoesNotReenterEngineLock(t *testing.T) {
	svc := newTestLedgerService(t)
	a, _ := newRecordingAdaptor(t, svc)
	a.SetOperatingMode(consensus.OpModeFull)

	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	historian := &issue1677RecheckingHistorian{stubHistorian: &stubHistorian{}}
	a.closeOffsetNs.Store(int64(time.Minute))

	now := a.Now()
	config := rcl.DefaultConfig()
	config.ManualTick = true
	config.Clock = func() time.Time { return now }
	config.Timing.LedgerMinClose = time.Millisecond
	config.Timing.LedgerMinConsensus = time.Millisecond
	engine := rcl.NewEngine(a, config)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	a.SetValidationHistorian(historian)
	probe := &issue1677EngineProbe{
		Engine:  engine,
		entered: make(chan consensus.LedgerID, 1),
		result:  make(chan issue1677CanAcceptResult, 1),
	}
	r := NewRouter(probe, a, nil)
	require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())

	type builtTarget struct {
		seq  uint32
		hash [32]byte
	}
	built := make(chan builtTarget, 1)
	onLedgerBuilt := a.events.ledgerBuilt
	a.events.ledgerBuilt = func(seq uint32, hash [32]byte) {
		r.catchupReplay.view.setTarget(catchupTarget{seq: seq, hash: hash, source: catchupSourceQuorum})
		r.catchupReplay.acquisitionMu.Lock()
		r.catchupReplay.standardReplay = standardReplayPipeline{
			phase:      standardReplayPivotReady,
			pivotSeq:   seq,
			pivotHash:  hash,
			anchorSeq:  seq,
			anchorHash: hash,
			targetSeq:  seq,
			targetHash: hash,
			entries:    make(map[uint32]*standardReplayEntry),
		}
		r.catchupReplay.acquisitionMu.Unlock()
		built <- builtTarget{seq: seq, hash: hash}
		onLedgerBuilt(seq, hash)
	}

	round := consensus.RoundID{
		Seq:        parent.Sequence() + 1,
		ParentHash: consensus.LedgerID(parent.Hash()),
	}
	require.NoError(t, engine.StartRound(round, false))
	for range 3 {
		now = now.Add(time.Minute)
		engine.TimerEntry()
		if engine.Phase() == consensus.PhaseEstablish {
			break
		}
	}
	require.Equal(t, consensus.PhaseEstablish, engine.Phase())

	now = now.Add(time.Minute)
	done := make(chan error, 1)
	go func() {
		engine.TimerEntry()
		done <- a.StopLedgerAccept()
	}()

	var target builtTarget
	select {
	case target = <-built:
	case <-time.After(progressTimeout):
		t.Fatal("accepted ledger did not reach the router callback")
	}
	select {
	case entered := <-probe.entered:
		require.Equal(t, consensus.LedgerID(target.hash), entered)
	case <-time.After(progressTimeout):
		t.Fatal("recovery did not check the completed ledger")
	}
	select {
	case result := <-probe.result:
		require.NoError(t, result.err)
		require.True(t, result.acceptable)
	case <-time.After(progressTimeout):
		t.Fatal("completed-ledger acceptance check re-entered Engine.mu")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(progressTimeout):
		t.Fatal("accepted-ledger recovery callback did not complete")
	}

	require.Equal(t, consensus.PhaseOpen, engine.Phase())
	require.Equal(t, consensus.ModeProposing, engine.Mode())
	r.catchupReplay.acquisitionMu.Lock()
	retryTarget := r.catchupReplay.consensusRecovery.targetHash
	replayActive := r.catchupReplay.standardReplay.isActive()
	r.catchupReplay.acquisitionMu.Unlock()
	assert.Equal(t, target.hash, retryTarget)
	assert.False(t, replayActive)
	assert.Equal(t, 3, historian.calls)
	validated := svc.GetValidatedLedger()
	require.NotNil(t, validated)
	assert.Equal(t, target.seq, validated.Sequence())
	assert.Equal(t, target.hash, validated.Hash())
}
