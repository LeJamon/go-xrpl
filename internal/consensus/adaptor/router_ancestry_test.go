package adaptor

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startTestHeaderDiscovery(
	t *testing.T,
	r *Router,
	baseSeq uint32,
	target standardReplayTestLink,
	peerID uint64,
	source catchupTargetSource,
) {
	t.Helper()
	r.catchupReplay.recordValidationCatchupTarget(target.seq, target.hash, peerID, source)
	base := r.adaptor.LedgerService().GetClosedLedger()
	require.NotNil(t, base)
	require.Equal(t, baseSeq, base.Sequence())
	require.True(t, r.catchupReplay.headerDiscovery.Start(base.Sequence(), base.Hash(), catchupTarget{seq: target.seq, hash: target.hash, source: source}, peerID))
}

func quorumTarget(link standardReplayTestLink) catchupTarget {
	return catchupTarget{seq: link.seq, hash: link.hash, source: catchupSourceQuorum}
}

func sendTestHeaderReply(t *testing.T, r *Router, peerID uint64, link standardReplayTestLink) {
	t.Helper()
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID: peermanagement.PeerID(peerID),
		Type:   message.TypeLedgerData,
		Payload: encodePayload(t, &message.LedgerData{
			LedgerHash: link.hash[:],
			LedgerSeq:  link.seq,
			InfoType:   message.LedgerInfoBase,
			Nodes:      []message.LedgerNode{{NodeData: link.response.LedgerHeader}},
		}),
	})
}

func TestRouter_HeaderDiscoveryCommitsVerifiedChain(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	links := make([]standardReplayTestLink, 0, 3)
	parent := base
	for range 3 {
		link := buildAlternativeReplaySuccessor(t, parent, time.Second)
		links = append(links, link)
		parent = link.ledger
	}

	startTestHeaderDiscovery(t, f.router, base.Sequence(), links[2], 7, catchupSourceQuorum)
	requests := f.net.calls("RequestLedgerHeaderFromPeer")
	require.Len(t, requests, 1)
	assert.Equal(t, links[2].hash, requests[0].hash)

	for i := len(links) - 1; i >= 0; i-- {
		sendTestHeaderReply(t, f.router, 7, links[i])
		if i > 0 {
			requests = f.net.calls("RequestLedgerHeaderFromPeer")
			require.Len(t, requests, len(links)-i+1)
			assert.Equal(t, links[i-1].hash, requests[len(requests)-1].hash)
		}
		for _, link := range links {
			_, known := f.router.catchupReplay.view.SeqHash(link.seq)
			if i > 0 {
				assert.False(t, known, "partial header walk must not publish sequence %d", link.seq)
			}
		}
	}

	for _, link := range links {
		entry, known := f.router.catchupReplay.view.SeqHash(link.seq)
		require.True(t, known)
		assert.Equal(t, link.hash, entry.hash)
		assert.Equal(t, link.ledger.ParentHash(), entry.parentHash)
	}
	assert.Nil(t, f.router.catchupReplay.headerDiscovery.session)
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"), "header discovery must not start a full-state pivot")
}

func TestRouter_HeaderDiscoveryRetriesMalformedHeaderOnAlternatePeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	trackCatchupPeer(f.router, 8, link.seq)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	f.router.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7,
		Type:   message.TypeLedgerData,
		Payload: encodePayload(t, &message.LedgerData{
			LedgerHash: link.hash[:],
			LedgerSeq:  link.seq,
			InfoType:   message.LedgerInfoBase,
			Nodes:      []message.LedgerNode{{NodeData: []byte{1}}},
		}),
	})

	requests := f.net.calls("RequestLedgerHeaderFromPeer")
	require.Len(t, requests, 2)
	assert.Equal(t, uint64(7), requests[0].peer)
	assert.Equal(t, uint64(8), requests[1].peer)
	bad := f.net.calls("IncPeerBadData")
	require.Len(t, bad, 1)
	assert.Equal(t, uint64(7), bad[0].peer)
	assert.Equal(t, "ledger-header-ancestry", bad[0].reason)

	sendTestHeaderReply(t, f.router, 8, link)
	entry, known := f.router.catchupReplay.view.SeqHash(link.seq)
	require.True(t, known)
	assert.Equal(t, link.hash, entry.hash)
}

func TestRouter_HeaderDiscoveryRejectsMalformedErrorReply(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	trackCatchupPeer(f.router, 8, link.seq)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	f.router.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7,
		Type:   message.TypeLedgerData,
		Payload: encodePayload(t, &message.LedgerData{
			LedgerHash: link.hash[:],
			LedgerSeq:  link.seq,
			InfoType:   message.LedgerInfoBase,
			Error:      message.ReplyErrorNoLedger,
			ErrorSet:   true,
			Nodes:      []message.LedgerNode{{}},
		}),
	})

	requests := f.net.calls("RequestLedgerHeaderFromPeer")
	require.Len(t, requests, 2)
	assert.Equal(t, uint64(8), requests[1].peer)
	require.Len(t, f.net.calls("IncPeerBadData"), 1)
	assert.Equal(t, "ledger-header-ancestry", f.net.calls("IncPeerBadData")[0].reason)
	sendTestHeaderReply(t, f.router, 8, link)
	_, known := f.router.catchupReplay.view.SeqHash(link.seq)
	assert.True(t, known)
}

func TestRouter_HeaderDiscoveryRetiresTerminalSessionOnlyAfterNewAnchor(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	newer := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), first, 7, catchupSourceQuorum)

	f.router.catchupReplay.headerDiscovery.session.terminal = true
	f.router.catchupReplay.headerDiscovery.session.deadline = time.Now().Add(-time.Second)
	f.router.catchupReplay.recordValidationCatchupTarget(newer.seq, newer.hash, 7, catchupSourceQuorum)
	assert.False(t, f.router.catchupReplay.headerDiscovery.Start(base.Sequence(), base.Hash(), quorumTarget(newer), 7))
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "a moving target must not reset a terminal session")

	_, err := f.svc.AcceptConsensusResult(context.Background(), f.svc.GetClosedLedger(), nil, nil, time.Now(), true)
	require.NoError(t, err)
	built := f.svc.GetClosedLedger()
	f.router.catchupReplay.onLedgerBuilt(built.Sequence(), built.Hash())
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "an unsupported close must not reset the failed walk")

	storeRecoveryLedger(t, f.svc, first.ledger)
	f.svc.PromoteStoredValidatedLedgerAt(first.seq, first.hash, time.Time{})
	require.Equal(t, first.hash, f.svc.GetValidatedLedger().Hash())
	require.True(t, f.router.catchupReplay.headerDiscovery.Start(first.seq, first.hash, quorumTarget(newer), 7))
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 2)
	f.router.catchupReplay.headerDiscovery.Cancel()
}

func TestRouter_HeaderDiscoveryValidWrongParentFallsBackWithoutChargingPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	svc := f.svc
	base := svc.GetClosedLedger()
	require.NotNil(t, base)
	ancestor, err := svc.GetLedgerBySequence(base.Sequence() - 1)
	require.NoError(t, err)
	wrongParent := buildAlternativeReplaySuccessor(t, ancestor, time.Second)
	wrongTarget := buildAlternativeReplaySuccessor(t, wrongParent.ledger, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), wrongTarget, 7, catchupSourceQuorum)

	sendTestHeaderReply(t, f.router, 7, wrongTarget)

	bad := f.net.calls("IncPeerBadData")
	assert.Empty(t, bad, "a valid header on the wrong branch is a conflict, not malformed peer data")
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	assert.NotEmpty(t, f.net.calls("RequestLedgerBaseFromPeer"), "conflicting ancestry must fall back to a full-state acquisition")
	entry, known := f.router.catchupReplay.view.SeqHash(wrongTarget.seq)
	assert.False(t, known)
	assert.Equal(t, [32]byte{}, entry.hash)
	assert.True(t, f.router.catchupReplay.headerDiscovery.session.terminal)
}
