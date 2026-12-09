package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sendReplayAvailabilityResponse(t *testing.T, r *Router, peerID uint64, hash [32]byte, reply message.ReplyError) {
	t.Helper()
	payload, err := message.Encode(&message.ReplayDeltaResponse{
		LedgerHash: hash[:],
		Error:      reply,
	})
	require.NoError(t, err)
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  peermanagement.PeerID(peerID),
		Type:    message.TypeReplayDeltaResponse,
		Payload: payload,
	})
}

func TestRouter_ReplayDeltaAvailabilityRetriesSuitablePeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parent := f.svc.GetClosedLedger()
	require.NotNil(t, parent)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)

	target := [32]byte{0xA1}
	seq := parent.Sequence() + 1
	require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
	sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoLedger)

	assert.Equal(t, []netCall{
		replayDeltaRequest(7, target),
		replayDeltaRequest(8, target),
	}, f.net.calls("RequestReplayDelta"))
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"), "a suitable replay peer should be retried before standard replay")
	assert.True(t, f.router.catchupReplay.replayer.Has(target), "the alternative peer should own the replay acquisition")
	f.router.catchupReplay.acquisitionMu.Lock()
	_, retained := f.router.catchupReplay.replayAvailabilityRetries[target]
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.True(t, retained, "bounded retry state should survive while the alternative is in flight")
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint64(2), metrics.ReplayDeltaRequested)
	assert.Equal(t, uint64(1), metrics.ReplayDeltaNoLedger)
	assert.Zero(t, metrics.ReplayDeltaNoNode)
	assert.Equal(t, uint64(1), metrics.ReplayDeltaAvailabilityFallbacks)

	f.router.catchupReplay.replayer.Abandon(target)
	f.router.catchupReplay.expireReplayAvailabilityRetries()
	f.router.catchupReplay.acquisitionMu.Lock()
	_, retained = f.router.catchupReplay.replayAvailabilityRetries[target]
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.False(t, retained, "retry state should be reaped after the replay is abandoned")
}

func TestRouter_ReplayDeltaAvailabilitySkipsPeerWithoutReplaySupport(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parent := f.svc.GetClosedLedger()
	require.NotNil(t, parent)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(8, 9)
	f.net.peerSupportsReplay = func(peer uint64) bool { return peer != 8 }

	target := [32]byte{0xA5}
	seq := parent.Sequence() + 1
	require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
	sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoLedger)

	assert.Equal(t, []netCall{
		replayDeltaRequest(7, target),
		replayDeltaRequest(9, target),
	}, f.net.calls("RequestReplayDelta"))
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestRouter_ReplayDeltaAvailabilityIgnoresDelayedPriorPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	svc := f.svc
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	resp, target, seq := buildEmptyClosedSuccessorResponse(t, svc)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)
	require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
	sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoLedger)

	assert.Equal(t, []netCall{
		replayDeltaRequest(7, target),
		replayDeltaRequest(8, target),
	}, f.net.calls("RequestReplayDelta"))

	// The first peer's delayed availability reply must not displace or
	// abandon the active replacement acquisition.
	sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoNode)
	assert.Equal(t, []netCall{
		replayDeltaRequest(7, target),
		replayDeltaRequest(8, target),
	}, f.net.calls("RequestReplayDelta"))
	assert.True(t, f.router.catchupReplay.replayer.Has(target))
	charges := []netCall{
		{method: "IncPeerBadData", peer: 7, reason: "replay-delta-verify"},
		{method: "IncPeerBadData", peer: 7, reason: "replay-delta-verify"},
	}
	assert.Equal(t, charges, f.net.calls("IncPeerBadData"))
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint64(2), metrics.ReplayDeltaRequested)
	assert.Equal(t, uint64(1), metrics.ReplayDeltaNoLedger)
	assert.Zero(t, metrics.ReplayDeltaNoNode, "delayed availability response from old peer is not a matched fallback")
	assert.Equal(t, uint64(1), metrics.ReplayDeltaAvailabilityFallbacks)

	payload, err := message.Encode(resp)
	require.NoError(t, err)
	f.router.handleMessage(&peermanagement.InboundMessage{
		PeerID:  8,
		Type:    message.TypeReplayDeltaResponse,
		Payload: payload,
	})

	assert.Zero(t, f.router.catchupReplay.replayer.Count(), "the replacement peer's valid response must remain usable")
	stored, err := svc.GetLedgerByHash(target)
	require.NoError(t, err)
	assert.NotNil(t, stored)
	assert.Equal(t, charges, f.net.calls("IncPeerBadData"))
}

func TestRouter_ReplayDeltaAvailabilityIgnoresRotatedPeer(t *testing.T) {
	for name, validPeer := range map[string]uint64{"current peer": 8, "prior peer": 7} {
		t.Run(name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			svc := f.svc
			parent := svc.GetClosedLedger()
			resp, target, seq := buildEmptyClosedSuccessorResponse(t, svc)
			require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
			rd := f.router.catchupReplay.replayer.Find(target)
			rd.NoteSubTaskRetry(8)
			state := rd.State()
			sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoLedger)
			sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoNode)
			require.Same(t, rd, f.router.catchupReplay.replayer.Find(target))
			assert.Equal(t, state, rd.State())
			assert.Zero(t, f.router.FastSyncMetrics().ReplayDeltaAvailabilityFallbacks)
			assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
			payload, err := message.Encode(resp)
			require.NoError(t, err)
			f.router.handleMessage(&peermanagement.InboundMessage{
				PeerID: peermanagement.PeerID(validPeer), Type: message.TypeReplayDeltaResponse, Payload: payload,
			})
			assert.Zero(t, f.router.catchupReplay.replayer.Count())
			stored, err := svc.GetLedgerByHash(target)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, target, stored.Hash())
		})
	}
}

func TestRouter_ReplayDeltaAvailabilityFallsBackToTransactionReplayAfterBound(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parent := f.svc.GetClosedLedger()
	require.NotNil(t, parent)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(8, 9, 10, 11)

	target := [32]byte{0xA2}
	seq := parent.Sequence() + 1
	require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
	for _, peerID := range []uint64{7, 8, 9, 10} {
		sendReplayAvailabilityResponse(t, f.router, peerID, target, message.ReplyErrorNoNode)
	}

	assert.Equal(t, []netCall{
		replayDeltaRequest(7, target),
		replayDeltaRequest(8, target),
		replayDeltaRequest(9, target),
		replayDeltaRequest(10, target),
	}, f.net.calls("RequestReplayDelta"), "availability retries must remain bounded")
	legacy := f.net.calls("RequestLedgerBaseFromPeer")
	require.NotEmpty(t, legacy)
	for _, call := range legacy {
		assert.Equal(t, target, call.hash)
		assert.Equal(t, seq, call.seq)
	}
	il := f.router.catchupReplay.fetchTracker.Find(target)
	require.NotNil(t, il)
	assert.True(t, il.TransactionOnly(), "a verified parent permits tx-only replay")
	assert.Zero(t, f.router.catchupReplay.replayer.Count())
	f.router.catchupReplay.acquisitionMu.Lock()
	_, retained := f.router.catchupReplay.replayAvailabilityRetries[target]
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.False(t, retained, "retry state must be cleared after bounded fallback")
	metrics := f.router.FastSyncMetrics()
	assert.Equal(t, uint64(4), metrics.ReplayDeltaRequested)
	assert.Zero(t, metrics.ReplayDeltaNoLedger)
	assert.Equal(t, uint64(4), metrics.ReplayDeltaNoNode)
	assert.Equal(t, uint64(4), metrics.ReplayDeltaAvailabilityFallbacks)
}

func TestRouter_ReplayDeltaAvailabilityExpiredBudgetDoesNotRestart(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	parent := f.svc.GetClosedLedger()
	require.NotNil(t, parent)

	f.net.selectLedgerPeers = selectLedgerPeersFrom(8)

	target := [32]byte{0xA4}
	seq := parent.Sequence() + 1
	require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
	f.router.catchupReplay.acquisitionMu.Lock()
	f.router.catchupReplay.replayAvailabilityRetries = map[[32]byte]replayAvailabilityRetryState{
		target: {
			peers:     []uint64{7},
			retries:   1,
			expiresAt: time.Now().Add(-time.Second),
		},
	}
	f.router.catchupReplay.acquisitionMu.Unlock()

	// An active replacement keeps its expired marker until the response
	// arrives, preventing maintenance from opening a fresh retry budget.
	f.router.catchupReplay.expireReplayAvailabilityRetries()
	f.router.catchupReplay.acquisitionMu.Lock()
	_, retained := f.router.catchupReplay.replayAvailabilityRetries[target]
	f.router.catchupReplay.acquisitionMu.Unlock()
	require.True(t, retained)

	sendReplayAvailabilityResponse(t, f.router, 7, target, message.ReplyErrorNoLedger)

	assert.Equal(t, []netCall{replayDeltaRequest(7, target)}, f.net.calls("RequestReplayDelta"), "an expired budget must not issue another replay request")
	legacy := f.net.calls("RequestLedgerBaseFromPeer")
	require.NotEmpty(t, legacy)
	il := f.router.catchupReplay.fetchTracker.Find(target)
	require.NotNil(t, il)
	assert.True(t, il.TransactionOnly())
	f.router.catchupReplay.acquisitionMu.Lock()
	_, retained = f.router.catchupReplay.replayAvailabilityRetries[target]
	f.router.catchupReplay.acquisitionMu.Unlock()
	assert.False(t, retained)
}

func TestRouter_ReplayDeltaAvailabilityChargesPeerAndPreservesRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply message.ReplyError
	}{
		{name: "no node", reply: message.ReplyErrorNoNode},
		{name: "no ledger", reply: message.ReplyErrorNoLedger},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			parent := f.svc.GetClosedLedger()
			require.NotNil(t, parent)

			target := [32]byte{0xA3}
			seq := parent.Sequence() + 1
			require.NoError(t, f.router.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
			sendReplayAvailabilityResponse(t, f.router, 7, target, tc.reply)

			assert.Equal(t, []netCall{{method: "IncPeerBadData", peer: 7, reason: "replay-delta-verify"}}, f.net.calls("IncPeerBadData"))
			legacy := f.net.calls("RequestLedgerBaseFromPeer")
			require.Len(t, legacy, 1)
			il := f.router.catchupReplay.fetchTracker.Find(target)
			require.NotNil(t, il)
			assert.True(t, il.TransactionOnly())
			metrics := f.router.FastSyncMetrics()
			assert.Equal(t, uint64(1), metrics.ReplayDeltaRequested)
			assert.Equal(t, uint64(1), metrics.ReplayDeltaAvailabilityFallbacks)
			if tc.reply == message.ReplyErrorNoNode {
				assert.Equal(t, uint64(1), metrics.ReplayDeltaNoNode)
				assert.Zero(t, metrics.ReplayDeltaNoLedger)
			} else {
				assert.Equal(t, uint64(1), metrics.ReplayDeltaNoLedger)
				assert.Zero(t, metrics.ReplayDeltaNoNode)
			}
		})
	}
}
