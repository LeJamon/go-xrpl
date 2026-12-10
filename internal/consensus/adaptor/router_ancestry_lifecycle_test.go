package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func TestHeaderDiscoveryLateCanceledReplyDoesNotChargePeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	base := f.svc.GetClosedLedger()
	parent := base
	var target standardReplayTestLink
	for range 30 {
		target = buildAlternativeReplaySuccessor(t, parent, time.Second)
		parent = target.ledger
	}
	svc := f.svc
	signTime := base.CloseTime()
	svc.SetValidatedLedgerAt(base.Sequence(), base.Hash(), signTime)
	svc.SetValidatedLedgerAgeClock(func() time.Time { return signTime.Add(90 * time.Second) })
	require.False(t, f.router.invalidFutureLedgerSequence(target.seq))
	startTestHeaderDiscovery(t, f.router, base.Sequence(), target, 7, catchupSourceQuorum)
	f.router.catchupReplay.cancelHeaderDiscovery()
	sendTestHeaderReply(t, f.router, 7, target)
	require.Empty(t, f.net.calls("IncPeerBadData"))
	require.Nil(t, f.router.catchupReplay.headerDiscovery)
	_, published := f.router.catchupReplay.lookupSeqHash(target.seq)
	require.False(t, published)
}

func TestRequestedRecoveryTransactionReplyRespectsValidationWindow(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	seq := f.svc.GetValidatedLedgerIndex() + 30
	paymentService := closedLedgerWithPayment(t)
	t.Cleanup(paymentService.Stop)
	paymentLedger := paymentService.GetClosedLedger()
	h := paymentLedger.Header()
	h.LedgerIndex = seq
	hash := header.CalculateHash(h)
	txMap, err := paymentLedger.TxMapSnapshot()
	require.NoError(t, err)
	wire, err := txMap.WalkWireNodes()
	require.NoError(t, err)
	require.Greater(t, len(wire), 1)
	il := inbound.New(hash, seq, 7, f.router.logger, inbound.WithTransactionOnly())
	require.NoError(t, il.GotBase([]message.LedgerNode{
		{NodeData: header.AddRaw(h, false)}, {}, {NodeData: wire[0].Data},
	}))
	require.False(t, il.IsComplete())
	f.router.catchupReplay.recordValidationCatchupTarget(seq, hash, 7, catchupSourceQuorum)
	f.router.catchupReplay.fetchTracker.Track(il)
	require.True(t, f.router.invalidFutureLedgerSequence(seq))
	data := &message.LedgerData{
		LedgerHash: hash[:], LedgerSeq: seq, InfoType: message.LedgerInfoTxNode,
	}
	for _, node := range wire[1:] {
		data.Nodes = append(data.Nodes, message.LedgerNode{NodeID: node.NodeID, NodeData: node.Data})
	}
	f.router.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7, Type: message.TypeLedgerData, Payload: encodePayload(t, data),
	})
	bad := f.net.calls("IncPeerBadData")
	require.Empty(t, bad)
	require.False(t, il.IsComplete())
	svc := f.svc
	base := svc.GetValidatedLedger()
	signTime := base.CloseTime()
	svc.SetValidatedLedgerAt(base.Sequence(), base.Hash(), signTime)
	svc.SetValidatedLedgerAgeClock(func() time.Time { return signTime.Add(90 * time.Second) })
	require.False(t, f.router.invalidFutureLedgerSequence(seq))
	f.router.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7, Type: message.TypeLedgerData, Payload: encodePayload(t, data),
	})
	require.Empty(t, f.net.calls("IncPeerBadData"))
	require.True(t, il.IsComplete())
}

func TestHeaderDiscoveryReplacesWeakerAcquiredBranch(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	second := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	old := buildAlternativeReplaySuccessor(t, base, 2*time.Second)
	f.router.catchupReplay.recordAcquiredSeqHash(old.seq, old.hash, base.Hash())
	startTestHeaderDiscovery(t, f.router, base.Sequence(), second, 7, catchupSourceQuorum)
	sendTestHeaderReply(t, f.router, 7, second)
	sendTestHeaderReply(t, f.router, 7, first)
	entry, known := f.router.catchupReplay.lookupSeqHash(first.seq)
	require.True(t, known)
	require.Equal(t, first.hash, entry.hash)
	require.True(t, f.router.catchupReplay.recoveryAnchorReachesTarget(base.Sequence(), base.Hash(), second.hash))
}

func TestHeaderDiscoveryRetiresSameTargetFullStatePivot(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	target := buildAlternativeReplaySuccessor(t, base, time.Second)
	require.True(t, f.router.catchupReplay.beginFrozenPivotRecovery(target.seq, target.hash, 7))
	acquisition := f.router.catchupReplay.fetchTracker.Find(target.hash)
	require.NotNil(t, acquisition)
	require.False(t, acquisition.TransactionOnly())
	require.True(t, f.router.catchupReplay.standardReplay.isActive())
	startTestHeaderDiscovery(t, f.router, base.Sequence(), target, 7, catchupSourceQuorum)
	require.False(t, f.router.catchupReplay.standardReplay.isActive())
	require.Nil(t, f.router.catchupReplay.fetchTracker.Find(target.hash))
	sendTestHeaderReply(t, f.router, 7, target)
	entry, known := f.router.catchupReplay.lookupSeqHash(target.seq)
	require.True(t, known)
	require.Equal(t, target.hash, entry.hash)
}
