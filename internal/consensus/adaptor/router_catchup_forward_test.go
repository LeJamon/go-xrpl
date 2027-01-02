package adaptor

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeProvisionalWarmRouter(t *testing.T, opts ...fixtureOption) (*Router, *recordingSender, *service.Service) {
	t.Helper()
	db, rm := newHistoryRepairStores(t)
	writeLedgerHistory(t, db, rm, 2).Stop()
	svc := restartFastLoad(t, db, rm)
	require.False(t, svc.NeedsInitialSync())
	a, sender := newRecordingAdaptor(t, svc)
	opts = append(opts, withService(svc))
	return newTestRouter(nil, a, make(chan *peermanagement.InboundMessage, 1), opts...), sender, svc
}

func TestRouter_ForwardDeltaStep(t *testing.T) {
	for _, provisional := range []bool{false, true} {
		name := "closed"
		if provisional {
			name = "provisional"
		}
		t.Run(name, func(t *testing.T) {
			var r *Router
			var sender *recordingSender
			var svc *service.Service
			if provisional {
				r, sender, svc = makeProvisionalWarmRouter(t)
				require.Equal(t, consensus.OpModeDisconnected, r.adaptor.GetOperatingMode())
			} else {
				r, _, sender, svc = makeRouter(t)
			}
			closed := svc.GetClosedLedger()
			child, tip := [32]byte{0xB1}, [32]byte{0xF0}
			c := r.catchupReplay
			c.recordSeqHash(closed.Sequence()+1, child, closed.Hash(), true)
			recordPreferredPeerCatchupTarget(r, 7, closed.Sequence()+5, tip)
			c.armCatchupTowardTarget()
			require.True(t, c.registry.deltas.Has(child))
			c.armCatchupTowardTarget()
			require.Len(t, sender.replayCalls(), 1)
			assert.Equal(t, child, sender.replayCalls()[0].hash)
			assert.Empty(t, sender.legacyCalls())
			assert.Equal(t, 1, c.catchupInFlight())
			assert.Equal(t, closed.Hash(), svc.GetClosedLedger().Hash())
			assert.Equal(t, provisional, svc.IsFastLoadProvisional())
		})
	}
}

func TestRouter_ProvisionalWarmStartAcquisitionLimits(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedgerIndex()
	target := closed + maxForwardDeltaGap + 1
	trackCatchupPeer(r, 7, target+1)
	full, second, child := [32]byte{0xF1}, [32]byte{0xF2}, [32]byte{0xB1}
	c := r.catchupReplay
	require.True(t, c.startLedgerAcquisition(target, full, 7))
	require.False(t, c.startLedgerAcquisition(target+1, second, 7))
	require.True(t, c.startLedgerAcquisition(closed+1, child, 7))
	assert.NotNil(t, c.registry.Find(full))
	assert.Nil(t, c.registry.Find(second))
	assert.True(t, c.registry.isAcquiring(child))
	require.Len(t, sender.legacyCalls(), 1)
	assert.Equal(t, full, sender.legacyCalls()[0].hash)
	require.Len(t, sender.replayCalls(), 1)
	assert.Equal(t, child, sender.replayCalls()[0].hash)
}

func TestRouter_ProvisionalWarmStartEventOrder(t *testing.T) {
	for _, tc := range []struct {
		name            string
		gap             uint32
		validationFirst bool
	}{
		{"linked/status first", 2, false},
		{"linked/validation first", 2, true},
		{"missing link/status first", 3, false},
		{"missing link/validation first", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sender, svc := makeProvisionalWarmRouter(t)
			seq := svc.GetClosedLedgerIndex() + tc.gap
			tip, parent := [32]byte{0xF0}, [32]byte{0xB1}
			trackCatchupPeer(r, 7, seq)
			status := statusChangeMessageWithParent(t, 7, seq, tip, parent, true)
			validation := catchupValidation(t, r, seq, tip)
			if tc.validationFirst {
				r.catchupReplay.maybeAcquireFromValidation(validation, 7)
				assert.Empty(t, sender.replayCalls())
				assert.Empty(t, sender.legacyCalls())
				r.handleMessage(status)
			} else {
				r.handleMessage(status)
				if tc.gap == 2 {
					assert.Empty(t, sender.legacyCalls())
				}
				r.catchupReplay.maybeAcquireFromValidation(validation, 7)
			}
			if tc.gap == 2 {
				require.Len(t, sender.replayCalls(), 1)
				assert.Equal(t, parent, sender.replayCalls()[0].hash)
				assert.Empty(t, sender.legacyCalls())
			} else {
				assert.Empty(t, sender.replayCalls())
				require.Len(t, sender.legacyCalls(), 1)
				if tc.validationFirst {
					assert.Equal(t, seq, sender.legacyCalls()[0].seq)
				} else {
					assert.Zero(t, sender.legacyCalls()[0].seq)
				}
				assert.Equal(t, tip, sender.legacyCalls()[0].hash)
			}
			assert.True(t, svc.IsFastLoadProvisional())
		})
	}
}

func TestRouter_TrustedHashReconcilesConflictingPeerParent(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	seq := closed.Sequence() + 1
	hash := [32]byte{}
	for i := range hash {
		hash[i] = 0xff
	}
	wrongParent := [32]byte{0x01}
	setPeer := func(peerID peermanagement.PeerID, parent [32]byte) {
		r.catchupReplay.view.setPeer(peerID, peerLedgerState{
			LedgerSeq: seq, LedgerHash: hash, parentHash: parent, haveParent: true,
		})
		r.adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID(hash))
		r.catchupReplay.reconcilePeerSeqHash(seq)
	}

	setPeer(7, wrongParent)
	entry, ok := r.catchupReplay.view.SeqHash(seq)
	require.True(t, ok)
	require.Equal(t, wrongParent, entry.parentHash)
	r.catchupReplay.recordValidationSeqHash(seq, hash)
	setPeer(8, closed.Hash())

	entry, ok = r.catchupReplay.view.SeqHash(seq)
	require.True(t, ok)
	assert.Equal(t, seqHashSourceValidation, entry.source)
	assert.True(t, entry.haveParent)
	assert.Equal(t, closed.Hash(), entry.parentHash)
	nextSeq, nextHash, parentLedger, replay, _ := r.catchupReplay.recovery.recoveryForwardStep(svc, seq, hash, consensusRecovery{})
	assert.True(t, replay)
	require.NotNil(t, parentLedger)
	assert.Equal(t, closed.Hash(), parentLedger.Hash())
	assert.Equal(t, seq, nextSeq)
	assert.Equal(t, hash, nextHash)
}

func TestRouter_ConflictingPeerParentsClearSeededPredecessor(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	seq := closed.Sequence() + 2
	hash := [32]byte{0xff}
	setPeer := func(peerID peermanagement.PeerID, parent [32]byte) {
		r.catchupReplay.view.setPeer(peerID, peerLedgerState{
			LedgerSeq: seq, LedgerHash: hash, parentHash: parent, haveParent: true,
		})
		r.adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID(hash))
		r.catchupReplay.reconcilePeerSeqHash(seq)
	}

	setPeer(7, [32]byte{0x01})
	_, seeded := r.catchupReplay.view.SeqHash(seq - 1)
	require.True(t, seeded)
	setPeer(8, [32]byte{0x02})

	entry, ok := r.catchupReplay.view.SeqHash(seq)
	require.True(t, ok)
	assert.False(t, entry.haveParent)
	_, seeded = r.catchupReplay.view.SeqHash(seq - 1)
	assert.False(t, seeded)
}

func TestRouter_ProvisionalWarmStartMaintenanceFallsBackAfterGrace(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	tipSeq := closed.Sequence() + 2
	trackCatchupPeer(r, 7, tipSeq)
	r.catchupReplay.maybeAcquireFromValidation(catchupValidation(t, r, tipSeq, [32]byte{0xF0}), 7)
	assert.Empty(t, sender.replayCalls())
	assert.Empty(t, sender.legacyCalls())
	firstWait := r.catchupReplay.view.linkageSince()
	require.False(t, firstWait.IsZero())

	latestSeq, latestHash := tipSeq+1, [32]byte{0xF1}
	r.catchupReplay.maybeAcquireFromValidation(catchupValidation(t, r, latestSeq, latestHash), 7)
	assert.Equal(t, firstWait, r.catchupReplay.view.linkageSince())
	r.catchupReplay.view.setLinkageSince(time.Now().Add(-catchupLinkageGracePeriod))

	r.maintenanceTick()

	assert.Empty(t, sender.replayCalls())
	legacy := sender.legacyCalls()
	require.Len(t, legacy, 1)
	assert.Equal(t, latestSeq, legacy[0].seq)
	assert.Equal(t, latestHash, legacy[0].hash)
}

func TestAdaptor_FastLoadedLedgerIsReplacedBySameHeightQuorum(t *testing.T) {
	r, _, svc := makeProvisionalWarmRouter(t)
	_, started := r.startLifecycle(t.Context())
	require.True(t, started)
	t.Cleanup(r.stopLifecycle)
	loaded := svc.GetValidatedLedger()
	require.NotNil(t, loaded)

	stateMap, err := loaded.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := loaded.TxMapSnapshot()
	require.NoError(t, err)
	replacementHeader := loaded.Header()
	replacementHeader.Validated = false
	replacementHeader.CloseTime = replacementHeader.CloseTime.Add(time.Second)
	replacementHeader.Hash = header.CalculateHash(replacementHeader)
	replacementHash := replacementHeader.Hash
	initialCandidate, err := svc.BootstrapLedgerWithState(
		context.Background(),
		&replacementHeader,
		stateMap,
		txMap,
	)
	require.NoError(t, err)
	require.True(t, initialCandidate)

	switchDone := make(chan error, 1)
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	engine.switchHook = func(id consensus.LedgerID) {
		selected, err := r.adaptor.GetLedger(id)
		if err == nil {
			err = r.adaptor.OnLedgerSwitched(selected)
		}
		switchDone <- err
	}
	r.engine = engine
	r.catchupReplay.engine = r.engine
	tracker := rcl.NewValidationTracker(1)
	node := consensus.NodeID{1}
	tracker.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
	now := time.Now()
	require.True(t, tracker.Add(&consensus.Validation{
		LedgerID:  consensus.LedgerID(replacementHash),
		LedgerSeq: replacementHeader.LedgerIndex,
		NodeID:    node,
		SignTime:  now,
		SeenTime:  now,
		Full:      true,
	}))
	r.adaptor.SetValidationHistorian(tracker)
	r.adaptor.OnLedgerFullyValidated(
		consensus.LedgerID(replacementHash),
		replacementHeader.LedgerIndex,
	)

	select {
	case err = <-switchDone:
		require.NoError(t, err)
	case <-time.After(progressTimeout):
		t.Fatal("quorum-backed provisional replacement was not handed to consensus")
	}
	require.Equal(t, replacementHash, svc.GetClosedLedger().Hash())
	require.Eventually(t, func() bool {
		validated := svc.GetValidatedLedger()
		return validated != nil && validated.Hash() == replacementHash &&
			!svc.IsFastLoadProvisional() && !svc.NeedsInitialSync()
	}, progressTimeout, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return r.adaptor.GetOperatingMode() == consensus.OpModeTracking
	}, progressTimeout, 10*time.Millisecond)
	require.Contains(t, engine.getLedgers(), consensus.LedgerID(replacementHash))
}

func TestRouter_FastLoadedSameHeightQuorumAcquiresUnknownReplacement(t *testing.T) {
	r, sender, svc := makeProvisionalWarmRouter(t)
	loaded := svc.GetValidatedLedger()
	require.NotNil(t, loaded)
	peerID := peermanagement.PeerID(7)
	replacementHash := loaded.Hash()
	replacementHash[0] ^= 0xFF
	v := catchupValidation(t, r, loaded.Sequence(), replacementHash)
	r.catchupReplay.maybeAcquireFromValidation(v, uint64(peerID))

	r.adaptor.OnLedgerFullyValidated(
		consensus.LedgerID(replacementHash),
		loaded.Sequence(),
	)

	require.Eventually(t, func() bool {
		return len(sender.legacyCalls()) == 1
	}, progressTimeout, 10*time.Millisecond)
	assert.Empty(t, sender.replayCalls())
	legacy := sender.legacyCalls()
	require.Len(t, legacy, 1)
	assert.Equal(t, loaded.Sequence(), legacy[0].seq)
	assert.Equal(t, replacementHash, legacy[0].hash)
	assert.Equal(t, uint64(peerID), legacy[0].peerID)
	assert.Empty(t, r.catchupReplay.view.Peers())
	assert.True(t, svc.IsFastLoadProvisional())
	assert.Equal(t, loaded.Hash(), svc.GetClosedLedger().Hash())
}

// A completed forward fetch must advance recovery independently of consensus:
// the closed ledger can still be older than the verified replay parent.
func TestRouter_ForwardWalkStoresNextForConsensus(t *testing.T) {
	r, _, rs, svc := makeRouter(t)
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	c := parent.Sequence()

	// A real forward child at c+1 anchored on our closed ledger, completable on
	// GotBase + state nodes alone.
	rootHash, rootData, wire := buildSelfHealSourceState(t)
	hdr := header.LedgerHeader{
		CloseTimeResolution: 10,
		LedgerIndex:         c + 1,
		ParentHash:          parent.Hash(),
		AccountHash:         rootHash,
	}
	data := header.AddRaw(hdr, false)
	childHash := sha512half.Sum(protocol.HashPrefixLedgerMaster().Bytes(), data)

	il := inbound.New(childHash, c+1, 7, serveTestLogger())
	require.NoError(t, il.GotBase([]message.LedgerNode{{NodeData: data}, {NodeData: rootData}}))
	require.NoError(t, il.GotStateNodes(wire))
	il.CollectMissingRequest(false)
	require.True(t, il.IsComplete())
	r.catchupReplay.registry.Track(il)

	// Record the next forward child (c+2) anchored on the child we're about to
	// adopt, plus a far tip so the walk still has somewhere to go.
	var next2 [32]byte
	next2[0] = 0xB2
	r.catchupReplay.recordSeqHash(c+2, next2, childHash, true)
	var tipHash [32]byte
	tipHash[0] = 0xF0
	trackCatchupPeer(r, 7, c+10, tipHash)
	r.catchupReplay.recordCatchupTarget(c+10, tipHash, 7)

	r.catchupReplay.completeInboundLedger(il)

	require.Equal(t, c, svc.GetClosedLedgerIndex())
	stored, err := svc.GetLedgerByHash(childHash)
	require.NoError(t, err)
	require.Equal(t, c+1, stored.Sequence())
	replays := rs.replayCalls()
	require.Len(t, replays, 1, "continue past the stored child instead of deduplicating it forever")
	assert.Equal(t, next2, replays[0].hash)
	assert.Empty(t, rs.legacyCalls())
	r.catchupReplay.armCatchupTowardTarget()
	assert.Len(t, rs.replayCalls(), 1, "the next step stays deduplicated")
}

func TestRouter_ForwardReplayUsesValidatedBaseAfterObserverFork(t *testing.T) {
	r, _, rs, svc := makeRouter(t)
	validated := svc.GetClosedLedger()
	svc.SetValidatedLedgerAt(validated.Sequence(), validated.Hash(), time.Now())
	require.Equal(t, validated.Hash(), svc.GetValidatedLedger().Hash())
	_, err := svc.AcceptConsensusResult(context.Background(), validated, nil, nil, time.Now(), true)
	require.NoError(t, err)
	local := svc.GetClosedLedger()
	require.Greater(t, local.Sequence(), validated.Sequence())

	nextHash := [32]byte{0xB1}
	tipHash := [32]byte{0xF0}
	r.catchupReplay.recordSeqHash(validated.Sequence()+1, nextHash, validated.Hash(), true)
	trackCatchupPeer(r, 7, validated.Sequence()+5, tipHash)
	r.catchupReplay.recordCatchupTarget(validated.Sequence()+5, tipHash, 7)
	r.catchupReplay.armCatchupTowardTarget()

	replays := rs.replayCalls()
	require.Len(t, replays, 1)
	require.Equal(t, nextHash, replays[0].hash)
	require.Empty(t, rs.legacyCalls(), "a speculative close must not force full-state acquisition")
	require.Equal(t, local.Hash(), svc.GetClosedLedger().Hash(), "acquisition must not mutate consensus")
}

func TestRouter_ForwardDeltaFailureCooldownUsesChildHash(t *testing.T) {
	r, _, rs, svc := makeRouter(t)
	closed := svc.GetClosedLedgerIndex()
	closedHash := svc.GetClosedLedger().Hash()
	nextHash := [32]byte{0xB1}
	tipHash := [32]byte{0xF0}
	r.catchupReplay.recordSeqHash(closed+1, nextHash, closedHash, true)
	trackCatchupPeer(r, 7, closed+5, tipHash)
	r.catchupReplay.recordCatchupTarget(closed+5, tipHash, 7)

	il := inbound.New(nextHash, closed+1, 7, serveTestLogger())
	r.catchupReplay.registry.Track(il)
	r.catchupReplay.failInboundAcquisition(il)
	r.catchupReplay.armCatchupTowardTarget()

	assert.Empty(t, rs.replayCalls())
	assert.Empty(t, rs.legacyCalls())
	assert.True(t, r.catchupReplay.admission.catchupRetryBlocked(nextHash, time.Now()))
	assert.False(t, r.catchupReplay.admission.catchupRetryBlocked(tipHash, time.Now()))
}

func TestGetCandidateLedger(t *testing.T) {
	tests := []struct {
		seq  uint32
		want uint32
	}{
		{0, 0},
		{1, 256},
		{255, 256},
		{256, 256},
		{257, 512},
		{512, 512},
		{513, 768},
		{1024, 1024},
		{1025, 1280},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, getCandidateLedger(tc.seq), "getCandidateLedger(%d)", tc.seq)
	}
}

func TestRouter_OurLCLMatchesPeers(t *testing.T) {
	tests := []struct {
		name    string
		peers   func(uint32, [32]byte) []peerLedgerState
		matches bool
	}{
		{name: "no peers", matches: true},
		{
			name: "majority agrees",
			peers: func(seq uint32, hash [32]byte) []peerLedgerState {
				return []peerLedgerState{
					{LedgerSeq: seq, LedgerHash: hash},
					{LedgerSeq: seq, LedgerHash: hash},
					{LedgerSeq: seq, LedgerHash: fixedKey32(0xFF)},
				}
			},
			matches: true,
		},
		{
			name: "majority disagrees",
			peers: func(seq uint32, _ [32]byte) []peerLedgerState {
				foreign := fixedKey32(0xCC)
				return []peerLedgerState{
					{LedgerSeq: seq, LedgerHash: foreign},
					{LedgerSeq: seq, LedgerHash: foreign},
					{LedgerSeq: seq, LedgerHash: foreign},
				}
			},
		},
		{
			name: "peers at another sequence",
			peers: func(seq uint32, _ [32]byte) []peerLedgerState {
				return []peerLedgerState{
					{LedgerSeq: seq + 10, LedgerHash: fixedKey32(0x01)},
					{LedgerSeq: seq + 10, LedgerHash: fixedKey32(0x02)},
				}
			},
			matches: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, svc := newTestAdaptorWithService(t)
			router := newTestRouter(&mockEngine{}, a, make(chan *peermanagement.InboundMessage, 4), withService(svc))
			closed := a.ledgerService.GetClosedLedger()
			require.NotNil(t, closed)

			if test.peers != nil {
				for i, state := range test.peers(closed.Sequence(), closed.Hash()) {
					router.catchupReplay.view.setPeer(peermanagement.PeerID(i+1), state)
				}
			}
			assert.Equal(t, test.matches, router.catchupReplay.ourLCLMatchesPeers())
		})
	}
}
