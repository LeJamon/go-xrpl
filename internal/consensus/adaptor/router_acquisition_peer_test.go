package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound/inboundtest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type ledgerAdvertisement struct {
	first, last uint32
	hash        [32]byte
}

func setPeerAdvertisements(net *fakeNetwork, advertisements map[uint64]ledgerAdvertisement) {
	net.peerLedgerAvailability = func(peerID uint64, hash [32]byte, seq uint32) (bool, uint32, uint32) {
		ad := advertisements[peerID]
		has := hash != ([32]byte{}) && hash == ad.hash || seq != 0 && ad.first != 0 && seq >= ad.first && seq <= ad.last
		return has, ad.first, ad.last
	}
}

func setSelectLedgerPeers(net *fakeNetwork, pool ...uint64) {
	net.selectLedgerPeers = func(_ [32]byte, _ uint32, excluded []uint64, max int) []uint64 {
		return pickPeers(pool, excluded, max)
	}
}

func setReplayCapablePeers(net *fakeNetwork, pool ...uint64) {
	net.replayCapablePeersExcluding = func(excluded []uint64, max int) []uint64 {
		return pickPeers(pool, excluded, max)
	}
}

// setPeerReplaySupport overrides replay support for the listed peers; others
// keep advertising it.
func setPeerReplaySupport(net *fakeNetwork, support map[uint64]bool) {
	net.peerSupportsReplay = func(peerID uint64) bool {
		if supported, ok := support[peerID]; ok {
			return supported
		}
		return true
	}
}

func TestRouter_ValidationRelayAvailability(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(map[bool]string{false: "standard serving peer", true: "replay serving peer"}[replay], func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, a, svc := f.router, f.adaptor, f.svc
			parent := svc.GetClosedLedger()
			_, _, hash, seq := buildSuccessorAgainstParent(t, parent)
			trackCatchupPeer(r, 7, parent.Sequence())
			trackCatchupPeer(r, 8, seq, hash)
			setPeerAdvertisements(f.net, map[uint64]ledgerAdvertisement{
				7: {first: 1, last: parent.Sequence()},
				8: {first: 1, last: seq, hash: hash},
			})
			setPeerReplaySupport(f.net, map[uint64]bool{7: true, 8: replay})
			setReplayCapablePeers(f.net, 7)
			setSelectLedgerPeers(f.net, 7, 8)
			r.catchupReplay.recordAcquiredSeqHash(seq, hash, parent.Hash())
			trusted, err := a.GetValidatorKey()
			require.NoError(t, err)
			v := &consensus.Validation{NodeID: trusted, LedgerSeq: seq, LedgerID: consensus.LedgerID(hash)}
			r.catchupReplay.maybeAcquireFromValidation(v, 7)
			r.catchupReplay.maybeAcquireFromValidation(v, 7)
			if replay {
				require.Equal(t, []netCall{{method: "RequestReplayDelta", peer: 8, hash: hash}}, f.net.calls("RequestReplayDelta"))
				assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
			} else {
				assert.Empty(t, f.net.calls("RequestReplayDelta"))
				require.NotEmpty(t, f.net.calls("RequestLedgerBaseFromPeer"))
				assert.Equal(t, uint64(8), f.net.calls("RequestLedgerBaseFromPeer")[0].peer)
				il := r.catchupReplay.fetchTracker.Find(hash)
				require.NotNil(t, il)
				assert.True(t, il.TransactionOnly())
			}
		})
	}
}

func TestRouter_AcquisitionAvailabilityRanking(t *testing.T) {
	hash := [32]byte{0xb1}
	for _, tc := range []struct {
		name string
		ads  map[uint64]ledgerAdvertisement
		want uint64
	}{
		{"lagging preferred", map[uint64]ledgerAdvertisement{7: {first: 1, last: 99}, 8: {first: 1, last: 100}}, 8},
		{"pruned preferred", map[uint64]ledgerAdvertisement{7: {first: 101, last: 110}, 8: {first: 1, last: 100}}, 8},
		{"recent hash outside range", map[uint64]ledgerAdvertisement{7: {first: 1, last: 99, hash: hash}, 8: {first: 1, last: 100}}, 7},
		{"unknown preferred", map[uint64]ledgerAdvertisement{8: {first: 1, last: 100}}, 8},
		{"unknown beats lagging", map[uint64]ledgerAdvertisement{7: {first: 1, last: 99}}, 8},
		{"all lagging remain usable", map[uint64]ledgerAdvertisement{7: {first: 1, last: 99}, 8: {first: 1, last: 98}}, 7},
		{"unknown remain usable", nil, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r := f.router
			setSelectLedgerPeers(f.net, 7, 8)
			setPeerAdvertisements(f.net, tc.ads)
			peer, ok := r.catchupReplay.resolveAcquisitionPeer(100, hash, 7)
			require.True(t, ok)
			assert.Equal(t, tc.want, peer)
		})
	}
}

func TestRouter_LaggingAdvertisementsAllowVerifiedRecovery(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	parent := svc.GetClosedLedger()
	link := buildStandardReplayTestChain(t, r, parent, 1)[0]
	trackCatchupPeer(r, 7, parent.Sequence(), parent.Hash())
	setPeerAdvertisements(f.net, map[uint64]ledgerAdvertisement{7: {first: 1, last: parent.Sequence()}})
	trusted, err := a.GetValidatorKey()
	require.NoError(t, err)
	r.catchupReplay.maybeAcquireFromValidation(&consensus.Validation{
		NodeID: trusted, LedgerSeq: link.seq, LedgerID: consensus.LedgerID(link.hash),
	}, 7)
	assert.Empty(t, f.net.calls("RequestReplayDelta"))
	require.NotEmpty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	completeStandardReplayTestLink(t, r, link)
	drainStandardReplayTestPipeline(t, r)
	stored, err := svc.GetLedgerByHash(link.hash)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, link.hash, stored.Hash())
	assert.Zero(t, r.catchupReplay.catchupInFlight())
}

func TestRouter_AvailabilityMissRemembersNewHeadsAndRangeAdvance(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	parent := svc.GetClosedLedger()
	seq, hash := parent.Sequence()+1, [32]byte{0xb2}
	ads := map[uint64]ledgerAdvertisement{}
	setPeerAdvertisements(f.net, ads)
	setSelectLedgerPeers(f.net, 7, 8)
	require.True(t, r.catchupReplay.startLedgerAcquisition(seq, hash, 7))
	sendReplayAvailabilityResponse(t, r, 7, hash, message.ReplyErrorNoLedger)
	require.Equal(t, []netCall{
		{method: "RequestReplayDelta", peer: 7, hash: hash},
		{method: "RequestReplayDelta", peer: 8, hash: hash},
	}, f.net.calls("RequestReplayDelta"))
	for next := seq + 1; next <= seq+5; next++ {
		peer, ok := r.catchupReplay.resolveReplayPeer(next, [32]byte{byte(next)}, 7)
		require.True(t, ok)
		assert.Equal(t, uint64(8), peer, "a new ledger must retain the failed relay's availability penalty")
	}
	ads[7] = ledgerAdvertisement{first: 1, last: seq + 5}
	peer, ok := r.catchupReplay.resolveReplayPeer(seq+5, [32]byte{0xb3}, 7)
	require.True(t, ok)
	assert.Equal(t, uint64(7), peer)
	r.catchupReplay.peersMu.RLock()
	assert.Empty(t, r.catchupReplay.peerAvailabilityMisses)
	r.catchupReplay.peersMu.RUnlock()
}

func TestRouter_AvailabilityMissBounds(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	c := r.catchupReplay
	now := time.Now()
	hash := [32]byte{0xb4}
	for id := uint64(1); id <= peerAvailabilityLimit+10; id++ {
		c.recordPeerAvailabilityMiss(id, 100, hash, message.ReplyErrorNoLedger, now.Add(time.Duration(id)))
	}
	require.Len(t, c.peerAvailabilityMisses, peerAvailabilityLimit)
	assert.NotContains(t, c.peerAvailabilityMisses, uint64(1))
	assert.Equal(t, peerUnavailable, c.acquisitionPeerRank(11, 101, [32]byte{0xb5}, now))
	assert.Equal(t, peerUnknown, c.acquisitionPeerRank(11, 101, [32]byte{0xb5}, now.Add(peerAvailabilityTTL+time.Second)))
	c.recordPeerAvailabilityMiss(12, 100, hash, message.ReplyErrorNoNode, now)
	assert.Equal(t, peerUnknown, c.acquisitionPeerRank(12, 101, [32]byte{0xb5}, now), "a missing node does not imply missing newer ledgers")
	c.handlePeerDisconnect(peermanagement.PeerID(12))
	assert.NotContains(t, c.peerAvailabilityMisses, uint64(12))
	setSelectLedgerPeers(f.net, 13)
	peer, ok := c.resolveAcquisitionPeer(101, [32]byte{0xb5}, 13)
	require.True(t, ok, "availability penalties must not block standard recovery")
	assert.Equal(t, uint64(13), peer)
	_, ok = c.resolveReplayPeer(101, [32]byte{0xb5}, 13)
	assert.False(t, ok, "a recent miss uses standard recovery until availability changes or expires")
}

func TestRouter_AvailabilityMissReconsidersNewHashAdvertisement(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	hash := [32]byte{0xb7}
	ads := map[uint64]ledgerAdvertisement{}
	setPeerAdvertisements(f.net, ads)
	now := time.Now()
	r.catchupReplay.recordPeerAvailabilityMiss(7, 100, hash, message.ReplyErrorNoLedger, now)
	assert.Equal(t, peerUnavailable, r.catchupReplay.acquisitionPeerRank(7, 100, hash, now))
	older := [32]byte{0x90}
	ads[7] = ledgerAdvertisement{hash: older}
	assert.Equal(t, peerAdvertised, r.catchupReplay.acquisitionPeerRank(7, 90, older, now))
	assert.Equal(t, peerUnavailable, r.catchupReplay.acquisitionPeerRank(7, 101, [32]byte{0xb8}, now))
	r.catchupReplay.recordPeerAvailabilityMiss(7, 90, older, message.ReplyErrorNoNode, now)
	assert.Equal(t, peerUnavailable, r.catchupReplay.acquisitionPeerRank(7, 101, [32]byte{0xb8}, now))
	ads[7] = ledgerAdvertisement{hash: hash}
	assert.Equal(t, peerAdvertised, r.catchupReplay.acquisitionPeerRank(7, 100, hash, now))
	r.catchupReplay.recordPeerAvailabilityMiss(7, 100, hash, message.ReplyErrorNoLedger, now)
	assert.Equal(t, peerUnavailable, r.catchupReplay.acquisitionPeerRank(7, 100, hash, now), "unchanged advertisements must not erase a later miss")
}

func TestRouter_AvailabilityFallbackPrefersServingStandardPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	parent := svc.GetClosedLedger()
	seq, hash := parent.Sequence()+1, [32]byte{0xb6}
	setSelectLedgerPeers(f.net, 8, 9)
	setPeerReplaySupport(f.net, map[uint64]bool{8: false, 9: true})
	setPeerAdvertisements(f.net, map[uint64]ledgerAdvertisement{8: {first: 1, last: seq}})
	require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, hash, 7, parent))
	sendReplayAvailabilityResponse(t, r, 7, hash, message.ReplyErrorNoLedger)
	require.Len(t, f.net.calls("RequestReplayDelta"), 1)
	require.NotEmpty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Equal(t, uint64(8), f.net.calls("RequestLedgerBaseFromPeer")[0].peer)
	il := r.catchupReplay.fetchTracker.Find(hash)
	require.NotNil(t, il)
	assert.True(t, il.TransactionOnly())
}

func TestRouter_AvailabilityFallbackAfterLocalAcceptance(t *testing.T) {
	for _, beforeReply := range []bool{false, true} {
		t.Run(map[bool]string{false: "fallback before accept", true: "accept before fallback"}[beforeReply], func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, svc := f.router, f.svc
			parent := svc.GetClosedLedger()
			_, child, hash, seq := buildSuccessorAgainstParent(t, parent)
			require.NoError(t, r.catchupReplay.setAcquisitionMemoryBudget(64<<20, nil))
			require.True(t, r.catchupReplay.startLedgerAcquisition(seq, hash, 7))
			if !beforeReply {
				sendReplayAvailabilityResponse(t, r, 7, hash, message.ReplyErrorNoLedger)
				il := r.catchupReplay.fetchTracker.Find(hash)
				require.NotNil(t, il)
				require.True(t, il.TransactionOnly())
			}
			require.NoError(t, svc.SwitchToPreferredLedger(child))
			r.catchupReplay.onLedgerBuilt(seq, hash)
			requests := len(f.net.calls("RequestLedgerBaseFromPeer"))
			sendReplayAvailabilityResponse(t, r, 7, hash, message.ReplyErrorNoLedger)
			r.catchupReplay.fallbackReplayAvailability(seq, hash, 7, parent, nil)
			assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), requests, "late fallback must not create another acquisition")
			assert.Equal(t, hash, svc.GetClosedLedger().Hash())
			assert.Nil(t, r.catchupReplay.fetchTracker.Find(hash))
			assert.Zero(t, r.catchupReplay.replayer.Count())
			require.True(t, r.catchupReplay.closeAcquisitionMemoryBudget(), "local retirement releases acquisition ownership")
		})
	}
}

func TestRouter_ReplayTimeoutUsesServingStandardPeerPromptly(t *testing.T) {
	for name, servingPeer := range map[string]uint64{"untried standard peer": 8, "tried replay peer": 7} {
		t.Run(name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, svc := f.router, f.svc
			parent := svc.GetClosedLedger()
			seq, hash := parent.Sequence()+1, [32]byte{0xb8}
			clock := inboundtest.NewFakeClock(time.Now())
			r.catchupReplay.replayer.SetClock(clock)
			require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, hash, 7, parent))
			setSelectLedgerPeers(f.net, servingPeer, 9)
			setReplayCapablePeers(f.net, 9)
			setPeerReplaySupport(f.net, map[uint64]bool{7: true, 8: false, 9: true})
			setPeerAdvertisements(f.net, map[uint64]ledgerAdvertisement{servingPeer: {first: 1, last: seq}})
			clock.Advance(300 * time.Millisecond)
			r.maintenanceTick()
			assert.Len(t, f.net.calls("RequestReplayDelta"), 1)
			require.NotEmpty(t, f.net.calls("RequestLedgerBaseFromPeer"))
			assert.Equal(t, servingPeer, f.net.calls("RequestLedgerBaseFromPeer")[0].peer)
			il := r.catchupReplay.fetchTracker.Find(hash)
			require.NotNil(t, il)
			assert.True(t, il.TransactionOnly())
			assert.Zero(t, r.catchupReplay.replayer.Count())
			assert.Equal(t, uint64(1), r.FastSyncMetrics().ReplayDeltaAvailabilityFallbacks)
		})
	}
}

func TestRouter_ReplayTimeoutDoesNotReviveSupersededTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	parent := svc.GetClosedLedger()
	seq, hash := parent.Sequence()+1, [32]byte{0xb9}
	clock := inboundtest.NewFakeClock(time.Now())
	r.catchupReplay.replayer.SetClock(clock)
	require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, hash, 7, parent))
	setSelectLedgerPeers(f.net, 8)
	setPeerReplaySupport(f.net, map[uint64]bool{8: false})
	setPeerAdvertisements(f.net, map[uint64]ledgerAdvertisement{8: {first: 1, last: seq}})
	r.catchupReplay.consensusRecovery.targetHash = [32]byte{0xba}
	clock.Advance(300 * time.Millisecond)
	r.maintenanceTick()
	for _, call := range f.net.calls("RequestLedgerBaseFromPeer") {
		assert.NotEqual(t, hash, call.hash, "superseded replay must pass the existing recovery admission checks")
	}
	assert.Nil(t, r.catchupReplay.fetchTracker.Find(hash))
	assert.Zero(t, r.catchupReplay.replayer.Count())
}
