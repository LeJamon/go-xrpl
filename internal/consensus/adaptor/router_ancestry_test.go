package adaptor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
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
	require.True(t, r.catchupReplay.startHeaderParentDiscovery(base, target.seq, target.hash, peerID, source))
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

func TestRouter_HeaderDiscoveryRequiresTrustedCurrentTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)

	assert.False(t, f.router.catchupReplay.startHeaderParentDiscovery(base, link.seq, link.hash, 7, catchupSourcePeer))
	assert.Empty(t, f.net.calls("RequestLedgerHeaderFromPeer"))

	f.router.catchupReplay.recordCatchupTarget(link.seq, link.hash, 7)
	assert.False(t, f.router.catchupReplay.startHeaderParentDiscovery(base, link.seq, link.hash, 7, catchupSourceQuorum))
	assert.Empty(t, f.net.calls("RequestLedgerHeaderFromPeer"))

	f.router.catchupReplay.recordValidationCatchupTarget(link.seq, link.hash, 7, catchupSourceQuorum)
	assert.True(t, f.router.catchupReplay.startHeaderParentDiscovery(base, link.seq, link.hash, 7, catchupSourceQuorum))
	requests := f.net.calls("RequestLedgerHeaderFromPeer")
	require.Len(t, requests, 1)
	assert.Equal(t, uint64(7), requests[0].peer)
	assert.Equal(t, link.hash, requests[0].hash)
}

func TestRouter_HeaderDiscoveryFreezesTrustedTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	newer := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)

	startTestHeaderDiscovery(t, f.router, base.Sequence(), first, 7, catchupSourceQuorum)
	require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	f.router.catchupReplay.recordValidationCatchupTarget(newer.seq, newer.hash, 7, catchupSourceQuorum)
	require.True(t, f.router.catchupReplay.startHeaderParentDiscovery(base, newer.seq, newer.hash, 7, catchupSourceQuorum))

	f.router.catchupReplay.headerDiscoveryMu.Lock()
	current := *f.router.catchupReplay.headerDiscovery
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
	assert.Equal(t, first.seq, current.targetSeq)
	assert.Equal(t, first.hash, current.targetHash)
	assert.Equal(t, first.seq, current.nextSeq)
	assert.Equal(t, first.hash, current.nextHash)
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "a moving trusted target must wait for the frozen walk")
	f.router.catchupReplay.cancelHeaderDiscovery()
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
			_, known := f.router.catchupReplay.lookupSeqHash(link.seq)
			if i > 0 {
				assert.False(t, known, "partial header walk must not publish sequence %d", link.seq)
			}
		}
	}

	for _, link := range links {
		entry, known := f.router.catchupReplay.lookupSeqHash(link.seq)
		require.True(t, known)
		assert.Equal(t, link.hash, entry.hash)
		assert.Equal(t, link.ledger.ParentHash(), entry.parentHash)
	}
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.Nil(t, f.router.catchupReplay.headerDiscovery)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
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
	entry, known := f.router.catchupReplay.lookupSeqHash(link.seq)
	require.True(t, known)
	assert.Equal(t, link.hash, entry.hash)
}

func TestRouter_HeaderDiscoveryRetriesTransientSendError(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	trackCatchupPeer(f.router, 8, link.seq)
	failed := false
	f.net.requestLedgerHeaderFromPeer = func(peer uint64, _ [32]byte, _ uint32, _ bool) error {
		if peer == 7 && !failed {
			failed = true
			return errors.New("temporary overlay failure")
		}
		return nil
	}

	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)
	requests := f.net.calls("RequestLedgerHeaderFromPeer")
	require.Len(t, requests, 2)
	assert.Equal(t, uint64(7), requests[0].peer)
	assert.Equal(t, uint64(8), requests[1].peer)

	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.True(t, f.router.catchupReplay.headerDiscovery.pending)
	assert.Equal(t, uint64(8), f.router.catchupReplay.headerDiscovery.peerID)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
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
	_, known := f.router.catchupReplay.lookupSeqHash(link.seq)
	assert.True(t, known)
}

func TestRouter_HeaderDiscoveryTimeoutRotatesPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	trackCatchupPeer(f.router, 8, link.seq)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	f.router.catchupReplay.headerDiscoveryMu.Lock()
	f.router.catchupReplay.headerDiscovery.lastSentAt = time.Now().Add(-headerDiscoveryRetryInterval)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
	f.router.catchupReplay.tickHeaderDiscovery(time.Now())

	requests := f.net.calls("RequestLedgerHeaderFromPeer")
	require.Len(t, requests, 2)
	assert.Equal(t, uint64(8), requests[1].peer)
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	_, excluded := f.router.catchupReplay.headerDiscovery.excludedPeers[7]
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
	assert.True(t, excluded)
}

func TestRouter_HeaderDiscoveryHonorsWholeSessionDeadline(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	f.router.catchupReplay.headerDiscoveryMu.Lock()
	f.router.catchupReplay.headerDiscovery.deadline = time.Now().Add(-time.Second)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
	f.router.catchupReplay.tickHeaderDiscovery(time.Now())

	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.True(t, f.router.catchupReplay.headerDiscovery.terminal)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
}

func TestRouter_HeaderDiscoveryRejectsReplyAfterDeadline(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	f.router.catchupReplay.headerDiscoveryMu.Lock()
	f.router.catchupReplay.headerDiscovery.deadline = time.Now().Add(-time.Second)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()

	handled := f.router.catchupReplay.handleHeaderDiscoveryReply(&message.LedgerData{
		LedgerHash: link.hash[:],
		LedgerSeq:  link.seq,
		InfoType:   message.LedgerInfoBase,
		Nodes:      []message.LedgerNode{{NodeData: link.response.LedgerHeader}},
	}, 7)
	assert.True(t, handled)
	_, known := f.router.catchupReplay.lookupSeqHash(link.seq)
	assert.False(t, known, "a reply arriving after the session deadline must not publish")
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.True(t, f.router.catchupReplay.headerDiscovery.terminal)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
}

func TestRouter_HeaderDiscoveryRetiresTerminalSessionOnlyAfterNewAnchor(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	newer := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), first, 7, catchupSourceQuorum)

	f.router.catchupReplay.headerDiscoveryMu.Lock()
	f.router.catchupReplay.headerDiscovery.terminal = true
	f.router.catchupReplay.headerDiscovery.deadline = time.Now().Add(-time.Second)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
	f.router.catchupReplay.recordValidationCatchupTarget(newer.seq, newer.hash, 7, catchupSourceQuorum)
	assert.False(t, f.router.catchupReplay.startHeaderParentDiscovery(base, newer.seq, newer.hash, 7, catchupSourceQuorum))
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "a moving target must not reset a terminal session")

	_, err := f.svc.AcceptConsensusResult(context.Background(), f.svc.GetClosedLedger(), nil, nil, time.Now(), true)
	require.NoError(t, err)
	built := f.svc.GetClosedLedger()
	f.router.catchupReplay.onLedgerBuilt(built.Sequence(), built.Hash())
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1, "an unsupported close must not reset the failed walk")

	storeRecoveryLedger(t, f.svc, first.ledger)
	f.svc.PromoteStoredValidatedLedgerAt(first.seq, first.hash, time.Time{})
	require.Equal(t, first.hash, f.svc.GetValidatedLedger().Hash())
	require.True(t, f.router.catchupReplay.startHeaderParentDiscovery(f.svc.GetValidatedLedger(), newer.seq, newer.hash, 7, catchupSourceQuorum))
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 2)
	f.router.catchupReplay.cancelHeaderDiscovery()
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
	entry, known := f.router.catchupReplay.lookupSeqHash(wrongTarget.seq)
	assert.False(t, known)
	assert.Equal(t, [32]byte{}, entry.hash)
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.True(t, f.router.catchupReplay.headerDiscovery.terminal)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
}

func TestRouter_HeaderDiscoveryWrongEmbeddedSequenceIsConflict(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	wrong := link
	h := link.ledger.Header()
	h.LedgerIndex--
	h.Hash = header.CalculateHash(h)
	wrong.hash = h.Hash
	wrong.response = &message.ReplayDeltaResponse{
		LedgerHash:   h.Hash[:],
		LedgerHeader: header.AddRaw(h, false),
	}
	startTestHeaderDiscovery(t, f.router, base.Sequence(), wrong, 7, catchupSourceQuorum)

	sendTestHeaderReply(t, f.router, 7, wrong)
	assert.Empty(t, f.net.calls("IncPeerBadData"), "authentic wrong-sequence ancestry is a branch conflict")
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.True(t, f.router.catchupReplay.headerDiscovery.terminal)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
	_, known := f.router.catchupReplay.lookupSeqHash(wrong.seq)
	assert.False(t, known)
}

func TestRouter_HeaderDiscoveryPublishesNoPrefixAfterLateConflict(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	second := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), second, 7, catchupSourceQuorum)

	sendTestHeaderReply(t, f.router, 7, second)
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	buffered := f.router.catchupReplay.headerDiscovery.headers[second.seq]
	buffered.ParentHash = [32]byte{0x99}
	f.router.catchupReplay.headerDiscovery.headers[second.seq] = buffered
	f.router.catchupReplay.headerDiscoveryMu.Unlock()

	// The final reply makes the session complete, but the buffered successor
	// now describes a conflicting branch. Finish must validate the whole walk
	// before publishing first's acquired sequence entry.
	sendTestHeaderReply(t, f.router, 7, first)
	for _, seq := range []uint32{first.seq, second.seq} {
		_, known := f.router.catchupReplay.lookupSeqHash(seq)
		assert.False(t, known, "conflicting walk must not publish prefix at %d", seq)
	}
	f.router.catchupReplay.headerDiscoveryMu.Lock()
	assert.True(t, f.router.catchupReplay.headerDiscovery.terminal)
	f.router.catchupReplay.headerDiscoveryMu.Unlock()
}

func TestRouter_HeaderDiscoveryDropsOutOfOrderPeerReply(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	// The request is bound to peer 7. A valid header from another peer must
	// remain untrusted and must not advance or retry the walk.
	f.router.catchupReplay.handleHeaderDiscoveryReply(&message.LedgerData{
		LedgerHash: link.hash[:],
		LedgerSeq:  link.seq,
		InfoType:   message.LedgerInfoBase,
		Nodes:      []message.LedgerNode{{NodeData: link.response.LedgerHeader}},
	}, 8)
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	_, known := f.router.catchupReplay.lookupSeqHash(link.seq)
	assert.False(t, known)

	sendTestHeaderReply(t, f.router, 7, link)
	_, known = f.router.catchupReplay.lookupSeqHash(link.seq)
	assert.True(t, known)
}

func TestRouter_HeaderDiscoveryIgnoresDuplicatePriorReply(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	first := buildAlternativeReplaySuccessor(t, base, time.Second)
	second := buildAlternativeReplaySuccessor(t, first.ledger, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), second, 7, catchupSourceQuorum)

	sendTestHeaderReply(t, f.router, 7, second)
	requestsAfterFirst := len(f.net.calls("RequestLedgerHeaderFromPeer"))
	require.Equal(t, 2, requestsAfterFirst)

	// Header replies do not carry a request ID. A delayed duplicate for the
	// previous step is valid wire traffic and must not poison the peer or
	// restart the current request.
	sendTestHeaderReply(t, f.router, 7, second)
	assert.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), requestsAfterFirst)
	assert.Empty(t, f.net.calls("IncPeerBadData"))

	sendTestHeaderReply(t, f.router, 7, first)
	entry, known := f.router.catchupReplay.lookupSeqHash(first.seq)
	require.True(t, known)
	assert.Equal(t, first.hash, entry.hash)
}

func TestRouter_HeaderDiscoveryCancellationDoesNotPublishStaleReply(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	require.NotNil(t, base)
	link := buildAlternativeReplaySuccessor(t, base, time.Second)
	startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)

	f.router.catchupReplay.cancelHeaderDiscovery()
	handled := f.router.catchupReplay.handleHeaderDiscoveryReply(&message.LedgerData{
		LedgerHash: link.hash[:],
		LedgerSeq:  link.seq,
		InfoType:   message.LedgerInfoBase,
		Nodes:      []message.LedgerNode{{NodeData: link.response.LedgerHeader}},
	}, 7)
	assert.True(t, handled)
	_, known := f.router.catchupReplay.lookupSeqHash(link.seq)
	assert.False(t, known, "canceled generation must not commit a stale header")
}
