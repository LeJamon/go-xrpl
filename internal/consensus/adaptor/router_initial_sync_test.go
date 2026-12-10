package adaptor

import (
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

type trackingCheckSender struct {
	noopSender
	mu   sync.Mutex
	seqs []uint32
}

func TestRouter_MalformedMatchingBaseCannotFallThrough(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	engine := &mockEngine{}
	a := New(Config{LedgerService: svc})
	r := newTestRouter(engine, a, make(chan *peermanagement.InboundMessage, 1))
	target := [32]byte{0x72}
	seq := svc.GetClosedLedgerIndex() + 100
	acquisition := inbound.New(target, seq, 7, nil)
	r.catchupReplay.fetchTracker.Track(acquisition)

	ld := &message.LedgerData{
		LedgerHash: target[:],
		LedgerSeq:  seq,
		InfoType:   message.LedgerInfoBase,
		Nodes:      []message.LedgerNode{{NodeData: []byte{1, 2, 3}}},
	}
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  7,
		Type:    message.TypeLedgerData,
		Payload: encodePayload(t, ld),
	})

	require.Same(t, acquisition, r.catchupReplay.fetchTracker.Find(target))
	require.False(t, acquisition.Snapshot().HaveHeader)
	require.True(t, svc.NeedsInitialSync())
	require.Empty(t, engine.getLedgers())
}

func (s *trackingCheckSender) CheckTracking(seq uint32) {
	s.mu.Lock()
	s.seqs = append(s.seqs, seq)
	s.mu.Unlock()
}

func TestRouter_UnmatchedBaseCannotAdoptHeader(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	engine := &mockEngine{}
	a := New(Config{LedgerService: svc})
	r := newTestRouter(engine, a, make(chan *peermanagement.InboundMessage, 1))

	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	closedHash := closed.Hash()
	closedSeq := closed.Sequence()
	target := [32]byte{0x71}

	ld := &message.LedgerData{
		LedgerHash: target[:],
		LedgerSeq:  closedSeq + 100,
		InfoType:   message.LedgerInfoBase,
		Nodes: []message.LedgerNode{
			{NodeData: []byte{1, 2, 3}},
		},
	}
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  7,
		Type:    message.TypeLedgerData,
		Payload: encodePayload(t, ld),
	})

	require.True(t, svc.NeedsInitialSync())
	require.Equal(t, closedSeq, svc.GetClosedLedgerIndex())
	require.Equal(t, closedHash, svc.GetClosedLedger().Hash())
	require.Empty(t, engine.getLedgers())
	_, err := a.GetLedger(consensus.LedgerID(target))
	require.Error(t, err)
}

func TestAdaptor_ValidationQuorumChecksPeerTrackingDuringInitialSync(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	sender := &trackingCheckSender{}
	a := New(Config{LedgerService: svc, Sender: sender})
	target := consensus.LedgerID{0x44}

	a.OnLedgerFullyValidated(target, 10_000)

	sender.mu.Lock()
	require.Equal(t, []uint32{10_000}, sender.seqs)
	sender.mu.Unlock()
	require.True(t, svc.NeedsInitialSync())
	require.Nil(t, svc.GetValidatedLedger())
	require.Zero(t, svc.GetValidatedLedgerIndex())
}

func TestAdaptor_ValidationQuorumConfirmsCurrentInitialLedger(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	a := New(Config{LedgerService: svc})
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	require.True(t, svc.NeedsInitialSync())
	svc.SetValidatedLedgerAt(closed.Sequence(), closed.Hash(), closed.CloseTime())
	require.Equal(t, closed.Hash(), svc.GetValidatedLedger().Hash())
	require.True(t, svc.NeedsInitialSync())

	a.OnLedgerFullyValidated(consensus.LedgerID(closed.Hash()), closed.Sequence())

	require.False(t, svc.NeedsInitialSync())
	require.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	require.Equal(t, closed.Hash(), svc.GetClosedLedger().Hash())
	require.Equal(t, closed.Hash(), svc.GetValidatedLedger().Hash())
}

func TestRouter_InitialSyncFarPeerStatusRequiresCorroboration(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	a, sender := newRecordingAdaptor(t, svc)
	r := newTestRouter(nil, a, make(chan *peermanagement.InboundMessage, 2))
	closed := svc.GetClosedLedgerIndex()
	targetSeq := closed + maxForwardDeltaGap + 1
	targetHash := [32]byte{0x91}

	r.handleStatusChange(statusChangeMessage(t, 7, targetSeq, targetHash))

	r.catchupReplay.peersMu.RLock()
	_, admitted := r.catchupReplay.peerStates[7]
	_, staged := r.catchupReplay.peerStatusCandidates[7]
	r.catchupReplay.peersMu.RUnlock()
	require.False(t, admitted)
	require.True(t, staged)
	require.Empty(t, a.PeerReportedLedgers())
	require.Zero(t, acquireCount(sender))
	require.Equal(t, catchupTarget{}, r.catchupReplay.catchup)

	r.handleStatusChange(statusChangeMessage(t, 8, targetSeq, targetHash))

	r.catchupReplay.peersMu.RLock()
	require.Len(t, r.catchupReplay.peerStates, 2)
	require.Empty(t, r.catchupReplay.peerStatusCandidates)
	r.catchupReplay.peersMu.RUnlock()
	require.Len(t, a.PeerReportedLedgers(), 2)
	require.GreaterOrEqual(t, acquireCount(sender), 1)
	seq, hash, _ := r.catchupReplay.bestCatchupTarget()
	require.Equal(t, targetSeq, seq)
	require.Equal(t, targetHash, hash)
}

func TestRouter_InitialSyncStagedFarPeerPromotedByTrustedTarget(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	a, sender := newRecordingAdaptor(t, svc)
	r := newTestRouter(nil, a, make(chan *peermanagement.InboundMessage, 1))
	targetSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
	targetHash := [32]byte{0x92}

	r.handleStatusChange(statusChangeMessage(t, 7, targetSeq, targetHash))
	r.catchupReplay.peersMu.RLock()
	_, staged := r.catchupReplay.peerStatusCandidates[7]
	r.catchupReplay.peersMu.RUnlock()
	require.True(t, staged)
	require.Zero(t, acquireCount(sender))

	r.catchupReplay.onLedgerFullyValidated(targetSeq, targetHash)

	r.catchupReplay.peersMu.RLock()
	_, admitted := r.catchupReplay.peerStates[7]
	_, staged = r.catchupReplay.peerStatusCandidates[7]
	r.catchupReplay.peersMu.RUnlock()
	require.True(t, admitted)
	require.False(t, staged)
	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(targetHash)}, a.PeerReportedLedgers())
	require.GreaterOrEqual(t, acquireCount(sender), 1)
}
