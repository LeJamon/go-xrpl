package adaptor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testPeerSessions struct {
	mu        sync.RWMutex
	connected map[peermanagement.PeerID]bool
}

func (s *testPeerSessions) IsPeerConnected(peerID peermanagement.PeerID) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connected[peerID]
}

func (s *testPeerSessions) set(peerID peermanagement.PeerID, connected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected[peerID] = connected
}

type disconnectingPeerSession struct {
	checks atomic.Uint32
}

func (s *disconnectingPeerSession) IsPeerConnected(peermanagement.PeerID) bool {
	return s.checks.Add(1) == 1
}

func trackCatchupPeer(r *Router, peerID peermanagement.PeerID, seq uint32, hashes ...[32]byte) {
	var hash [32]byte
	if len(hashes) > 0 {
		hash = hashes[0]
	}
	r.catchupReplay.peersMu.Lock()
	r.catchupReplay.peerStates[peerID] = &peerLedgerState{LedgerSeq: seq, LedgerHash: hash}
	r.catchupReplay.peersMu.Unlock()
	if hash != ([32]byte{}) {
		r.adaptor.UpdatePeerLCL(uint64(peerID), consensus.LedgerID(hash))
	}
}

func TestRouter_DropsQueuedStatusAfterPeerDisconnect(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true, 2: true}}
	r.setPeerSessionView(sessions)
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xD0}
	queued := statusChangeMessage(t, 1, targetSeq, targetHash)

	sessions.set(1, false)
	r.HandlePeerDisconnect(1)
	trackCatchupPeer(r, 2, targetSeq)
	r.handleMessage(queued)

	r.catchupReplay.peersMu.RLock()
	_, restored := r.catchupReplay.peerStates[1]
	r.catchupReplay.peersMu.RUnlock()
	assert.False(t, restored)
	assert.Empty(t, a.PeerReportedLedgers())
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Empty(t, f.net.calls("RequestReplayDelta"))
	seq, hash, preferred := r.catchupReplay.bestCatchupTarget()
	assert.Zero(t, seq)
	assert.Zero(t, hash)
	assert.Zero(t, preferred)
}

func TestRouter_CleansStatusWhenDisconnectRacesDispatch(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	r.setPeerSessionView(&disconnectingPeerSession{})
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xCF}

	r.handleMessage(statusChangeMessage(t, 1, targetSeq, targetHash))

	r.catchupReplay.peersMu.RLock()
	_, restored := r.catchupReplay.peerStates[1]
	r.catchupReplay.peersMu.RUnlock()
	assert.False(t, restored)
	assert.Empty(t, a.PeerReportedLedgers())
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Empty(t, f.net.calls("RequestReplayDelta"))
}

func TestRouter_QueuesDisconnectCleanupOffOverlayLoop(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xCE}
	il := inbound.New(targetHash, targetSeq, 1, serveTestLogger())
	r.catchupReplay.fetchTracker.Track(il)
	for peerID := peermanagement.PeerID(1); peerID <= 128; peerID++ {
		trackCatchupPeer(r, peerID, targetSeq)
	}

	r.catchupReplay.peersMu.Lock()
	queued := make(chan struct{})
	go func() {
		for peerID := peermanagement.PeerID(1); peerID <= 128; peerID++ {
			r.queuePeerDisconnect(peerID)
		}
		close(queued)
	}()
	select {
	case <-queued:
	case <-time.After(progressTimeout):
		r.catchupReplay.peersMu.Unlock()
		t.Fatal("queuePeerDisconnect blocked on peer cleanup")
	}
	r.catchupReplay.peersMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		r.Run(ctx)
	}()
	require.Eventually(t, func() bool {
		r.catchupReplay.peersMu.RLock()
		remaining := len(r.catchupReplay.peerStates)
		r.catchupReplay.peersMu.RUnlock()
		return remaining == 0 && !containsPeer(il.Peers(), 1)
	}, progressTimeout, time.Millisecond)
	cancel()
	select {
	case <-runDone:
	case <-time.After(progressTimeout):
		t.Fatal("router did not join peer disconnect cleanup")
	}
}

func TestRouter_CatchupRevalidatesPeerHint(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xD1}
	sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{1: false, 2: true}}
	r.setPeerSessionView(sessions)

	trackCatchupPeer(r, 1, targetSeq, targetHash)
	trackCatchupPeer(r, 2, targetSeq, targetHash)
	r.catchupReplay.ensureCatchupAcquisition(targetSeq, targetHash, 1)

	require.Equal(t, []netCall{{method: "RequestLedgerBaseFromPeer", peer: 2, hash: targetHash, seq: targetSeq}}, f.net.calls("RequestLedgerBaseFromPeer"))
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.Equal(t, []uint64{2}, il.Peers())
	seq, hash, preferred := r.catchupReplay.bestCatchupTarget()
	assert.Equal(t, targetSeq, seq)
	assert.Equal(t, targetHash, hash)
	assert.Equal(t, uint64(2), preferred)
}

func TestRouter_CatchupDisconnectErrorRetargetsImmediately(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "peer not found", err: peermanagement.ErrPeerNotFound},
		{name: "connection closed", err: peermanagement.ErrConnectionClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, svc := f.router, f.svc
			targetSeq := svc.GetClosedLedgerIndex() + 40
			targetHash := [32]byte{0xD2}
			sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true, 2: true}}
			r.setPeerSessionView(sessions)
			trackCatchupPeer(r, 1, targetSeq, targetHash)
			trackCatchupPeer(r, 2, targetSeq, targetHash)
			failBaseRequests(f.net, map[uint64]error{1: tc.err})

			r.catchupReplay.ensureCatchupAcquisition(targetSeq, targetHash, 1)

			calls := f.net.calls("RequestLedgerBaseFromPeer")
			require.Len(t, calls, 2)
			assert.Equal(t, uint64(1), calls[0].peer)
			assert.Equal(t, uint64(2), calls[1].peer)
			il := r.catchupReplay.fetchTracker.Find(targetHash)
			require.NotNil(t, il)
			assert.Equal(t, []uint64{2}, il.Peers())
			r.catchupReplay.peersMu.RLock()
			_, stale := r.catchupReplay.peerStates[1]
			r.catchupReplay.peersMu.RUnlock()
			assert.False(t, stale)
		})
	}
}

func TestRouter_AdmissionDisconnectRunsOutsideAcquisitionLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rearm bool
	}{
		{name: "catch-up admission"},
		{name: "frozen pivot rearm", rearm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			c := f.router.catchupReplay
			seq := f.svc.GetClosedLedgerIndex() + 40
			hash := [32]byte{0xD3}
			f.router.setPeerSessionView(&testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true, 2: true}})
			trackCatchupPeer(f.router, 1, seq, hash)
			trackCatchupPeer(f.router, 2, seq, hash)
			if tc.rearm {
				require.True(t, c.beginFrozenPivotRecovery(seq, hash, 1))
				require.True(t, c.fetchTracker.DiscardExpected(c.fetchTracker.Find(hash)))
				f.net.reset()
			}
			failBaseRequests(f.net, map[uint64]error{1: peermanagement.ErrPeerNotFound})

			var disconnected []peermanagement.PeerID
			c.onPeerDisconnect = func(peerID peermanagement.PeerID) {
				for name, mu := range map[string]*sync.Mutex{"acquisitionMu": &c.acquisitionMu, "replayCommitMu": &c.replayCommitMu} {
					if mu.TryLock() {
						mu.Unlock()
					} else {
						t.Errorf("%s held during disconnect", name)
					}
				}
				disconnected = append(disconnected, peerID)
				f.router.HandlePeerDisconnect(peerID)
			}

			if tc.rearm {
				require.True(t, c.rebootstrapFrozenPivotIfStalled(time.Now()))
			} else {
				c.ensureCatchupAcquisition(seq, hash, 1)
			}

			assert.Equal(t, []peermanagement.PeerID{1}, disconnected)
			assert.Equal(t, []netCall{
				{method: "RequestLedgerBaseFromPeer", peer: 1, hash: hash, seq: seq},
				{method: "RequestLedgerBaseFromPeer", peer: 2, hash: hash, seq: seq},
			}, f.net.calls("RequestLedgerBaseFromPeer"))
			c.peersMu.RLock()
			_, stale := c.peerStates[1]
			c.peersMu.RUnlock()
			assert.False(t, stale)
		})
	}
}

func TestRouter_ReplayAdmissionSkipsPeersAwaitingDisconnect(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	c := f.router.catchupReplay
	seq := f.svc.GetClosedLedgerIndex() + 1
	firstHash, secondHash := [32]byte{0xD4}, [32]byte{0xD5}
	trackCatchupPeer(f.router, 1, seq+1)
	trackCatchupPeer(f.router, 2, seq+1)
	failBaseRequests(f.net, map[uint64]error{1: peermanagement.ErrConnectionClosed})
	var disconnected []peermanagement.PeerID
	c.onPeerDisconnect = func(peerID peermanagement.PeerID) {
		disconnected = append(disconnected, peerID)
		f.router.HandlePeerDisconnect(peerID)
	}

	c.acquisitionMu.Lock()
	first, _ := c.startLedgerReplayAcquisitionLegacyLocked(seq, firstHash, 1)
	second, _ := c.startLedgerReplayAcquisitionLegacyLocked(seq+1, secondHash, 1)
	c.unlockAcquisition()

	assert.Equal(t, []netCall{
		{method: "RequestLedgerBaseFromPeer", peer: 1, hash: firstHash, seq: seq},
		{method: "RequestLedgerBaseFromPeer", peer: 2, hash: firstHash, seq: seq},
		{method: "RequestLedgerBaseFromPeer", peer: 2, hash: secondHash, seq: seq + 1},
	}, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Equal(t, []peermanagement.PeerID{1}, disconnected)
	require.NotNil(t, first)
	require.NotNil(t, second)
	assert.Equal(t, []uint64{2}, first.Peers())
	assert.Equal(t, []uint64{2}, second.Peers())
}

func TestRouter_LegacyAcquisitionSeedsFivePeers(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xE1}
	f.net.selectLedgerPeers = ledgerPeers(8, 9, 10, 11, 12)

	r.catchupReplay.startLedgerAcquisitionLegacy(targetSeq, targetHash, 7)

	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, acquisitionPeerStart)
	assert.ElementsMatch(t, []uint64{7, 8, 9, 10, 11}, []uint64{
		calls[0].peer, calls[1].peer, calls[2].peer, calls[3].peer, calls[4].peer,
	})
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.ElementsMatch(t, []uint64{7, 8, 9, 10, 11}, il.Peers())
}

func TestRouter_LegacyAcquisitionBroadensOnEachNoProgressInterval(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xE4}
	f.net.selectLedgerPeers = ledgerPeers(8, 9, 10, 11)
	r.catchupReplay.startLedgerAcquisitionLegacy(targetSeq, targetHash, 7)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	require.Len(t, il.Peers(), acquisitionPeerStart)

	f.net.selectLedgerPeers = ledgerPeers(12, 13, 14, 15)
	r.catchupReplay.broadenAcquisitionPeers(il)
	f.net.selectLedgerPeers = ledgerPeers(15, 16, 17)
	r.catchupReplay.broadenAcquisitionPeers(il)

	assert.ElementsMatch(t, []uint64{7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17}, il.Peers())
}

func TestRouter_LegacyAcquisitionKeepsSuccessfulPeers(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xE2}
	f.net.selectLedgerPeers = ledgerPeers(8, 9, 10, 11)
	failBaseRequests(f.net, map[uint64]error{
		8:  peermanagement.ErrPeerNotFound,
		10: peermanagement.ErrConnectionClosed,
	})

	r.catchupReplay.startLedgerAcquisitionLegacy(targetSeq, targetHash, 7)

	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), acquisitionPeerStart)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.ElementsMatch(t, []uint64{7, 9, 11}, il.Peers())
}

func TestRouter_LegacyAcquisitionWaitsWhenEveryPeerDisconnects(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xE3}
	f.net.selectLedgerPeers = ledgerPeers(8, 9, 10, 11)
	failBaseRequests(f.net, map[uint64]error{
		7:  peermanagement.ErrPeerNotFound,
		8:  peermanagement.ErrPeerNotFound,
		9:  peermanagement.ErrPeerNotFound,
		10: peermanagement.ErrPeerNotFound,
		11: peermanagement.ErrPeerNotFound,
	})

	r.catchupReplay.startLedgerAcquisitionLegacy(targetSeq, targetHash, 7)

	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), acquisitionPeerStart)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.Empty(t, il.Peers())
}

func TestRouter_CatchupWaitsWithoutConnectedPeers(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xD2}
	r.catchupReplay.recordCatchupTarget(targetSeq, targetHash, 7)

	for range 20 {
		r.maintenanceTick()
	}

	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Empty(t, f.net.calls("RequestReplayDelta"))
	assert.Nil(t, r.catchupReplay.fetchTracker.Find(targetHash))
}

func TestRouter_CatchupPeerNotFoundWaitsWithoutReplacement(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xD6}
	sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true}}
	r.setPeerSessionView(sessions)
	trackCatchupPeer(r, 1, targetSeq, targetHash)
	failBaseRequests(f.net, map[uint64]error{1: peermanagement.ErrPeerNotFound})

	r.catchupReplay.ensureCatchupAcquisition(targetSeq, targetHash, 1)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.Empty(t, il.Peers())
	for range 20 {
		r.maintenanceTick()
	}
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
}

func TestRouter_DisconnectRemovesPeerFromActiveAcquisitions(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetHash := [32]byte{0xD7}
	il := inbound.New(targetHash, svc.GetClosedLedgerIndex()+40, 1, serveTestLogger())
	for peerID := uint64(2); peerID <= 8; peerID++ {
		require.True(t, il.AddPeer(peerID))
	}
	r.catchupReplay.fetchTracker.Track(il)

	r.HandlePeerDisconnect(1)

	assert.NotContains(t, il.Peers(), uint64(1))
	assert.Len(t, il.Peers(), 7)
	assert.True(t, il.AddPeer(9))
}

func TestRouter_HistoryPeerNotFoundDoesNotHotLoop(t *testing.T) {
	r, sender, svc, targetSeq, targetHash := newRouterWithHistoryGap(t)
	sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true}}
	r.setPeerSessionView(sessions)
	trackCatchupPeer(r, 1, svc.GetClosedLedgerIndex())
	failBaseRequests(sender, map[uint64]error{1: peermanagement.ErrPeerNotFound})
	r.catchupReplay.startHistoryBackfill(targetSeq, targetHash, 1, 0)

	for range 20 {
		r.maintenanceTick()
	}

	require.Len(t, sender.calls("RequestLedgerBaseFromPeer"), 1)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.Empty(t, il.Peers())
	r.catchupReplay.historyMu.Lock()
	preferred := r.catchupReplay.history.peerID
	r.catchupReplay.historyMu.Unlock()
	assert.Zero(t, preferred)
}

func TestRouter_GenericAcquisitionRetargetsDisconnectedPeer(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "peer not found", err: peermanagement.ErrPeerNotFound},
		{name: "connection closed", err: peermanagement.ErrConnectionClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, svc := f.router, f.svc
			targetSeq := svc.GetClosedLedgerIndex() + 40
			targetHash := [32]byte{0xD9}
			r.setPeerSessionView(&testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true, 2: true}})
			trackCatchupPeer(r, 1, targetSeq, targetHash)
			trackCatchupPeer(r, 2, targetSeq-1)
			failBaseRequests(f.net, map[uint64]error{1: tc.err})

			snap, started, reference := r.RequestLedger(targetHash, targetSeq)

			require.True(t, started)
			assert.False(t, reference)
			require.NotNil(t, snap)
			calls := f.net.calls("RequestLedgerBaseFromPeer")
			require.Len(t, calls, 2)
			assert.Equal(t, uint64(1), calls[0].peer)
			assert.Equal(t, uint64(2), calls[1].peer)
			il := r.catchupReplay.fetchTracker.Find(targetHash)
			require.NotNil(t, il)
			assert.Equal(t, inbound.ReasonGeneric, il.Reason())
			assert.Equal(t, []uint64{2}, il.Peers())
		})
	}
}

func TestRouter_GenericAcquisitionWaitsForReplacementPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xDA}
	sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{1: true}}
	r.setPeerSessionView(sessions)
	trackCatchupPeer(r, 1, targetSeq, targetHash)
	failBaseRequests(f.net, map[uint64]error{1: peermanagement.ErrPeerNotFound})

	snap, started, _ := r.RequestLedger(targetHash, targetSeq)
	require.True(t, started)
	require.NotNil(t, snap)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	assert.Empty(t, il.Peers())
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)

	joined, joinedStarted, _ := r.RequestLedger(targetHash, targetSeq)
	assert.True(t, joinedStarted)
	assert.NotNil(t, joined)
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)

	sessions.set(2, true)
	trackCatchupPeer(r, 2, targetSeq, targetHash)
	r.catchupReplay.escalateAcquisition(il)

	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 2)
	assert.Equal(t, uint64(2), calls[1].peer)
	assert.Equal(t, []uint64{2}, il.Peers())
}

func TestRouter_PeerlessAcquisitionSkipsFetchPackEscalation(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	child := svc.GetClosedLedger()
	require.NotNil(t, child)
	parent, err := svc.GetLedgerByHash(child.ParentHash())
	require.NoError(t, err)
	require.NotNil(t, parent)
	il := inbound.NewGeneric(parent.Hash(), parent.Sequence(), 1, serveTestLogger())
	require.NoError(t, il.GotBase(r.buildLedgerBaseNodes(context.Background(), parent)))
	require.True(t, il.RemovePeer(1))

	r.catchupReplay.escalateAcquisition(il)

	assert.False(t, il.FetchPackRequested())
}

func failBaseRequests(n *fakeNetwork, errs map[uint64]error) {
	n.requestLedgerBaseFromPeer = func(peer uint64, _ [32]byte, _ uint32, _ bool) error { return errs[peer] }
}

func containsPeer(peers []uint64, peerID uint64) bool {
	for _, candidate := range peers {
		if candidate == peerID {
			return true
		}
	}
	return false
}

func TestRouter_CatchupBaseRequestFailureUsesInboundRetryTimer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 40
	targetHash := [32]byte{0xD3}
	trackCatchupPeer(r, 7, targetSeq, targetHash)
	sendErr := errors.New("temporary send failure")
	f.net.requestLedgerBaseFromPeer = func(uint64, [32]byte, uint32, bool) error { return sendErr }

	r.catchupReplay.ensureCatchupAcquisition(targetSeq, targetHash, 7)
	il := r.catchupReplay.fetchTracker.Find(targetHash)
	require.NotNil(t, il)
	require.Equal(t, inbound.StateWantBase, il.State())

	for range 20 {
		r.maintenanceTick()
	}
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)

	now := time.Now().Add(4 * time.Second)
	require.Equal(t, inbound.TimerEscalate, il.OnTimer(now))
	r.catchupReplay.escalateAcquisition(il)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 2)
	assert.Equal(t, 1, il.Timeouts())

	for timeout := 2; timeout <= 6; timeout++ {
		now = now.Add(4 * time.Second)
		require.Equal(t, inbound.TimerEscalate, il.OnTimer(now))
		r.catchupReplay.escalateAcquisition(il)
	}
	now = now.Add(4 * time.Second)
	require.Equal(t, inbound.TimerFailed, il.OnTimer(now))
	r.catchupReplay.failInboundAcquisition(il)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 7)
	assert.Nil(t, r.catchupReplay.fetchTracker.Find(targetHash))
	seq, _, _ := r.catchupReplay.bestCatchupTarget()
	assert.Equal(t, targetSeq, seq)
	assert.True(t, r.catchupReplay.catchupRetryBlocked(targetHash, time.Now()))

	for range 20 {
		r.maintenanceTick()
	}
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 7)

	sendErr = nil
	trackCatchupPeer(r, 8, targetSeq, targetHash)
	r.catchupReplay.ensureCatchupAcquisition(targetSeq, targetHash, 8)
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 7)
	assert.Zero(t, r.catchupReplay.catchupInFlight())

	r.catchupReplay.catchupMu.Lock()
	r.catchupReplay.catchupFailures[targetHash] = time.Now().Add(-time.Second)
	r.catchupReplay.catchupMu.Unlock()
	r.catchupReplay.ensureCatchupAcquisition(targetSeq, targetHash, 8)
	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 8)
	assert.Equal(t, uint64(8), calls[7].peer)
	assert.False(t, r.catchupReplay.catchupRetryBlocked(targetHash, time.Now()))
	assert.Equal(t, 1, r.catchupReplay.catchupInFlight())
}

func TestRouter_CatchupUsesReplacementValidationPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a := f.router, f.adaptor
	trusted, err := a.GetValidatorKey()
	require.NoError(t, err)
	v := &consensus.Validation{
		NodeID:    trusted,
		LedgerSeq: 99999,
		LedgerID:  consensus.LedgerID([32]byte{0xD4}),
	}
	failBaseRequests(f.net, map[uint64]error{7: peermanagement.ErrPeerNotFound})

	r.catchupReplay.maybeAcquireFromValidation(v, 7)
	r.catchupReplay.maybeAcquireFromValidation(v, 8)

	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 2)
	assert.Equal(t, uint64(7), calls[0].peer)
	assert.Equal(t, uint64(8), calls[1].peer)
	assert.Equal(t, 1, r.catchupReplay.catchupInFlight())
}

func TestRouter_CatchupFailureCooldownAppliesToDirectAcquisition(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	targetHash := [32]byte{0xD5}
	r.catchupReplay.markFailedCatchupAcquisition(targetHash)

	r.catchupReplay.startLedgerAcquisition(99999, targetHash, 7)

	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Empty(t, f.net.calls("RequestReplayDelta"))
	assert.Zero(t, r.catchupReplay.catchupInFlight())
}
