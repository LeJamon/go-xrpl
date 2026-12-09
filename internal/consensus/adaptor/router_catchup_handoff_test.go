package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func nonStandaloneServiceConfig(cfg *service.Config) { cfg.Standalone = false }

func recordPreferredPeerCatchupTarget(
	r *Router,
	peerID peermanagement.PeerID,
	seq uint32,
	hash [32]byte,
) {
	r.catchupReplay.peersMu.Lock()
	r.catchupReplay.peerStates[peerID] = &peerLedgerState{LedgerSeq: seq, LedgerHash: hash}
	r.catchupReplay.peersMu.Unlock()
	r.adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID(hash))
	r.catchupReplay.recordCatchupTarget(seq, hash, uint64(peerID))
}

func TestFarCatchupCompletionRemainsStoreOnly(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, a := f.router, f.adaptor
	a.SetOperatingMode(consensus.OpModeConnected)
	recordPreferredPeerCatchupTarget(r, 7, 105, [32]byte{0xA5})

	r.catchupReplay.completeStoredConsensusRecovery(100, [32]byte{0xA0}, [32]byte{0x9F}, false)

	assert.Empty(t, engine.getLedgers())
	assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
	assert.Equal(t, uint32(0), r.catchupReplay.lastHandoffSeq)
}

func TestCatchupCompletionAtFrontierNotifiesOnce(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, a := f.router, f.adaptor
	a.SetOperatingMode(consensus.OpModeConnected)
	hash := [32]byte{0xB0}
	r.catchupReplay.recordCatchupTarget(101, [32]byte{0xB1}, 7)

	r.catchupReplay.completeStoredConsensusRecovery(100, hash, [32]byte{0xAF}, false)
	r.catchupReplay.completeStoredConsensusRecovery(100, hash, [32]byte{0xAF}, false)

	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(hash)}, engine.getLedgers())
	assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	assert.Equal(t, uint32(100), r.catchupReplay.lastHandoffSeq)
}

func TestExactConsensusRecoveryBypassesFrontierAndHandoffGuard(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, a := f.router, f.adaptor
	a.SetOperatingMode(consensus.OpModeConnected)
	target := [32]byte{0xC0}
	r.catchupReplay.recordCatchupTarget(300, [32]byte{0xC3}, 7)
	r.catchupReplay.lastHandoffSeq = 200
	r.catchupReplay.consensusRecovery = consensusRecovery{targetHash: target, stepHash: target}

	r.catchupReplay.completeStoredConsensusRecovery(100, target, [32]byte{0xBF}, false)

	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(target)}, engine.getLedgers())
	assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	assert.Equal(t, uint32(200), r.catchupReplay.lastHandoffSeq)
	assert.Equal(t, consensusRecovery{anchorHash: target, anchorSeq: 100}, r.catchupReplay.consensusRecovery)
}

func TestOlderCatchupCompletionDoesNotRegressConsensus(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r := f.router
	f.adaptor.SetOperatingMode(consensus.OpModeConnected)
	newer := [32]byte{0xD0}
	older := [32]byte{0xCF}
	r.catchupReplay.recordCatchupTarget(100, newer, 7)

	r.catchupReplay.completeStoredConsensusRecovery(100, newer, [32]byte{0xCF}, false)
	r.catchupReplay.completeStoredConsensusRecovery(99, older, [32]byte{0xCE}, false)

	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(newer)}, engine.getLedgers())
	assert.Equal(t, uint32(100), r.catchupReplay.lastHandoffSeq)
}

func TestMovingCatchupFrontierEventuallyNotifies(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r := f.router
	f.adaptor.SetOperatingMode(consensus.OpModeConnected)
	recordPreferredPeerCatchupTarget(r, 7, 105, [32]byte{0xE5})

	r.catchupReplay.completeStoredConsensusRecovery(100, [32]byte{0xE0}, [32]byte{0xDF}, false)
	assert.Empty(t, engine.getLedgers())

	hash := [32]byte{0xE4}
	r.catchupReplay.completeStoredConsensusRecovery(104, hash, [32]byte{0xE3}, false)

	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(hash)}, engine.getLedgers())
	assert.Equal(t, uint32(104), r.catchupReplay.lastHandoffSeq)
}

func TestInitialBootstrapNotifiesBehindFrontier(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, a := f.router, f.adaptor
	a.SetOperatingMode(consensus.OpModeConnected)
	engine.switchResult = consensus.LedgerSwitchAccepted
	hash := [32]byte{0xF0}
	r.catchupReplay.recordCatchupTarget(200, [32]byte{0xF2}, 7)

	r.catchupReplay.completeStoredConsensusRecovery(100, hash, [32]byte{0xEF}, true)

	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(hash)}, engine.getLedgers())
	assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	assert.Equal(t, uint32(100), r.catchupReplay.lastHandoffSeq)
}

func TestRejectedInitialCandidateRemainsStoreOnlyAnchor(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, a := f.router, f.adaptor
	a.SetOperatingMode(consensus.OpModeConnected)
	engine.switchResult = consensus.LedgerSwitchRejected
	hash := [32]byte{0xF1}
	r.catchupReplay.consensusRecovery = consensusRecovery{targetHash: hash, stepHash: hash}

	switched := r.catchupReplay.completeStoredConsensusRecovery(100, hash, [32]byte{0xF0}, true)

	assert.False(t, switched)
	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(hash)}, engine.getLedgers())
	assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
	assert.Equal(t, uint32(0), r.catchupReplay.lastHandoffSeq)
	assert.Equal(t, consensusRecovery{anchorHash: hash, anchorSeq: 100}, r.catchupReplay.consensusRecovery)
}

func TestBusyInitialCandidateRetainsTargetForRetry(t *testing.T) {
	svc := newTestService(t, nonStandaloneServiceConfig)
	t.Cleanup(svc.Stop)
	engine := &mockEngine{switchResult: consensus.LedgerSwitchBusy}
	f := newRouterFixture(t, withService(svc), withoutIdentity(), withEngine(engine))
	r, a := f.router, f.adaptor
	a.SetOperatingMode(consensus.OpModeConnected)
	engine.switchHook = func(id consensus.LedgerID) {
		selected, err := a.GetLedger(id)
		require.NoError(t, err)
		require.NoError(t, a.OnLedgerSwitched(selected))
	}

	local := svc.GetClosedLedger()
	require.NotNil(t, local)
	stateMap, err := local.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := local.TxMapSnapshot()
	require.NoError(t, err)
	hdr := local.Header()
	hdr.LedgerIndex = local.Sequence() + 5
	hdr.ParentHash = [32]byte{0xF1}
	hdr.Hash = header.CalculateHash(hdr)
	initialCandidate, err := svc.BootstrapLedgerWithState(t.Context(), &hdr, stateMap, txMap)
	require.NoError(t, err)
	require.True(t, initialCandidate)

	switched := r.catchupReplay.completeStoredConsensusRecovery(
		hdr.LedgerIndex,
		hdr.Hash,
		hdr.ParentHash,
		initialCandidate,
	)

	assert.False(t, switched)
	assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
	assert.Equal(t, uint32(0), r.catchupReplay.lastHandoffSeq)
	assert.Equal(t, consensusRecovery{targetHash: hdr.Hash}, r.catchupReplay.consensusRecovery)

	engine.switchResult = consensus.LedgerSwitchAccepted
	r.maintenanceTick()

	assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	assert.Equal(t, hdr.LedgerIndex, r.catchupReplay.lastHandoffSeq)
	assert.Equal(t, consensusRecovery{anchorHash: hdr.Hash, anchorSeq: hdr.LedgerIndex}, r.catchupReplay.consensusRecovery)
	assert.Equal(t, []consensus.LedgerID{
		consensus.LedgerID(hdr.Hash),
		consensus.LedgerID(hdr.Hash),
	}, engine.getLedgers())

	r.catchupReplay.historyMu.Lock()
	assert.Equal(t, catchupTarget{
		seq:  hdr.LedgerIndex - 1,
		hash: hdr.ParentHash,
	}, r.catchupReplay.history)
	assert.Zero(t, r.catchupReplay.historyFloor)
	r.catchupReplay.historyMu.Unlock()
}

func TestStoredConsensusCandidateRetriesUntilEngineAccepts(t *testing.T) {
	tests := []struct {
		name        string
		firstResult consensus.LedgerSwitchResult
	}{
		{name: "busy", firstResult: consensus.LedgerSwitchBusy},
		{name: "quorum unavailable", firstResult: consensus.LedgerSwitchIrrelevant},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService(t, nonStandaloneServiceConfig)
			t.Cleanup(svc.Stop)
			local := svc.GetClosedLedger()
			require.NotNil(t, local)
			require.NoError(t, svc.SwitchToPreferredLedger(local))

			engine := &mockEngine{switchResult: tt.firstResult}
			f := newRouterFixture(t, withService(svc), withoutIdentity(), withEngine(engine))
			r, a := f.router, f.adaptor
			a.SetOperatingMode(consensus.OpModeConnected)
			engine.switchHook = func(id consensus.LedgerID) {
				selected, err := a.GetLedger(id)
				require.NoError(t, err)
				require.NoError(t, a.OnLedgerSwitched(selected))
			}
			_, started := r.startLifecycle(t.Context())
			require.True(t, started)
			t.Cleanup(r.stopLifecycle)

			stateMap, err := local.StateMapSnapshot()
			require.NoError(t, err)
			txMap, err := local.TxMapSnapshot()
			require.NoError(t, err)
			hdr := local.Header()
			hdr.LedgerIndex = local.Sequence() + 5
			hdr.ParentHash = [32]byte{0xF2}
			hdr.Hash = header.CalculateHash(hdr)
			initialCandidate, err := svc.BootstrapLedgerWithState(t.Context(), &hdr, stateMap, txMap)
			require.NoError(t, err)
			require.False(t, initialCandidate)

			r.catchupReplay.onLedgerFullyValidated(hdr.LedgerIndex, hdr.Hash)
			r.catchupReplay.lifecycleWG.Wait()
			require.Equal(t, []consensus.LedgerID{consensus.LedgerID(hdr.Hash)}, engine.getLedgers())

			assert.Equal(t, local.Hash(), svc.GetClosedLedger().Hash())
			assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
			assert.Equal(t, uint32(0), r.catchupReplay.lastHandoffSeq)
			assert.Equal(t, hdr.Hash, r.catchupReplay.consensusRecovery.targetHash)

			engine.switchResult = consensus.LedgerSwitchAccepted
			r.maintenanceTick()
			r.catchupReplay.lifecycleWG.Wait()

			assert.Equal(t, hdr.Hash, svc.GetClosedLedger().Hash())
			assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
			assert.Equal(t, hdr.LedgerIndex, r.catchupReplay.lastHandoffSeq)
			assert.Equal(t, consensusRecovery{
				anchorHash: hdr.Hash,
				anchorSeq:  hdr.LedgerIndex,
			}, r.catchupReplay.consensusRecovery)
			assert.Equal(t, []consensus.LedgerID{
				consensus.LedgerID(hdr.Hash),
				consensus.LedgerID(hdr.Hash),
			}, engine.getLedgers())
		})
	}
}
