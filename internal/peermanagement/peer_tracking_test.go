package peermanagement

import (
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTrackingPeer(t *testing.T) *Peer {
	t.Helper()
	id, err := NewIdentity()
	require.NoError(t, err)
	return NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
}

func TestPeerTracking_DefaultUnknown(t *testing.T) {
	p := newTrackingPeer(t)
	assert.Equal(t, PeerTrackingUnknown, p.Tracking())
	assert.Equal(t, PeerTrackingUnknown, p.Info().Tracking)
}

// CheckTracking mirrors PeerImp::checkTracking (PeerImp.cpp:1986-2005).
func TestPeerTracking_CheckTracking(t *testing.T) {
	cases := []struct {
		name     string
		peerSeq  uint32
		validSeq uint32
		initial  PeerTracking
		want     PeerTracking
	}{
		{"converged_within_limit", 1000, 1000, PeerTrackingUnknown, PeerTrackingConverged},
		{"converged_at_boundary_minus_one", 1000, 1023, PeerTrackingUnknown, PeerTrackingConverged},
		{"converged_boundary_unchanged", 1000, 1024, PeerTrackingUnknown, PeerTrackingUnknown},
		{"diverged_boundary_unchanged", 1000, 1128, PeerTrackingUnknown, PeerTrackingUnknown},
		{"diverged_above_limit", 1000, 1200, PeerTrackingUnknown, PeerTrackingDiverged},
		{"between_limits_no_change", 1000, 1050, PeerTrackingUnknown, PeerTrackingUnknown},
		{"converged_overrides_previous_unknown", 5000, 5005, PeerTrackingUnknown, PeerTrackingConverged},
		{"diverged_sticky_no_reflip_within_window", 1000, 1100, PeerTrackingDiverged, PeerTrackingDiverged},
		{"converged_can_overwrite_diverged", 1000, 1010, PeerTrackingDiverged, PeerTrackingConverged},
		{"zero_peer_seq_is_diverged", 0, 1000, PeerTrackingUnknown, PeerTrackingDiverged},
		{"zero_valid_seq_no_op", 1000, 0, PeerTrackingUnknown, PeerTrackingUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTrackingPeer(t)
			p.SetTracking(tc.initial)
			p.CheckTracking(tc.peerSeq, tc.validSeq)
			assert.Equal(t, tc.want, p.Tracking())
		})
	}
}

func TestOverlay_CheckTrackingUsesAdvertisedLastSequence(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	near := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	far := NewPeer(PeerID(2), Endpoint{Host: "127.0.0.1", Port: 2}, false, id, nil)
	unknown := NewPeer(PeerID(3), Endpoint{Host: "127.0.0.1", Port: 3}, false, id, nil)
	near.mu.Lock()
	near.lastLedgerSeq = 9_990
	near.mu.Unlock()
	far.mu.Lock()
	far.lastLedgerSeq = 9_800
	far.mu.Unlock()

	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: near, 2: far, 3: unknown})
	o.CheckTracking(10_000)

	assert.Equal(t, PeerTrackingConverged, near.Tracking())
	assert.Equal(t, PeerTrackingDiverged, far.Tracking())
	assert.Equal(t, PeerTrackingUnknown, unknown.Tracking())
}

func TestTransactionTrackingFollowsWireOrder(t *testing.T) {
	p := newTrackingPeer(t)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{p.ID(): p})
	o.cfg.EnableTxReduceRelay = true
	o.events = make(chan Event, 4)
	o.consensusControlEvents = make(chan Event, 2)
	o.txMessages = make(chan *InboundMessage, 4)
	o.validLedgerProvider = func() (uint32, time.Duration, bool) { return 5000, time.Second, true }
	p.peerIntake = o.peerIntake()
	p.capabilities = NewPeerCapabilities()
	p.capabilities.Features.Enable(FeatureTxReduceRelay)
	var published []string
	o.SetPeerStatusPublisher(func(u PeerStatusUpdate) { published = append(published, u.LedgerHash) })

	send := func(m message.Message) {
		t.Helper()
		payload, err := message.Encode(m)
		require.NoError(t, err)
		require.True(t, p.dispatchEvent(Event{
			Type: EventMessageReceived, PeerID: p.ID(), MessageType: m.Type(), Payload: payload,
		}))
	}
	tx := message.Transaction{RawTransaction: []byte{1}, Status: message.TxStatusCurrent}
	for i, seq := range []uint32{4500, 5000} {
		hash := make([]byte, 32)
		hash[0] = byte(i + 1)
		send(&message.StatusChange{LedgerSeq: seq, LedgerHash: hash})
		send(&tx)
		send(&message.Transactions{Transactions: []message.Transaction{tx}})
	}

	// Drain transactions before either status reaches the control worker.
	require.Len(t, o.consensusControlEvents, 2)
	require.Len(t, o.events, 4)
	for range 4 {
		o.onMessageReceived(<-o.events)
	}
	require.Len(t, o.txMessages, 4)
	for _, diverged := range []bool{true, true, false, false} {
		msg := <-o.txMessages
		assert.Equal(t, diverged, msg.PeerDiverged)
		require.NoError(t, msg.Close())
	}
	for range 2 {
		o.handleStatusChange(<-o.consensusControlEvents)
		assert.Equal(t, PeerTrackingConverged, p.Tracking())
	}
	assert.Equal(t, []string{"01" + strings.Repeat("0", 62), "02" + strings.Repeat("0", 62)}, published)
}

func TestOverlay_handleStatusChange_UpdatesTracking(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	peer := NewPeer(PeerID(7), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{7: peer})
	o.validLedgerProvider = func() (uint32, time.Duration, bool) {
		return 5000, 30 * time.Second, true
	}

	sc := &message.StatusChange{
		LedgerSeq:  4995,
		LedgerHash: make([]byte, 32),
	}
	encoded, err := message.Encode(sc)
	require.NoError(t, err)

	o.handleStatusChange(Event{PeerID: 7, Payload: encoded})
	assert.Equal(t, PeerTrackingConverged, peer.Tracking())

	sc2 := &message.StatusChange{
		LedgerSeq:  4500,
		LedgerHash: make([]byte, 32),
	}
	encoded2, err := message.Encode(sc2)
	require.NoError(t, err)

	o.handleStatusChange(Event{PeerID: 7, Payload: encoded2})
	assert.Equal(t, PeerTrackingDiverged, peer.Tracking())
}

func TestOverlay_handleStatusChange_StaleValidLedgerSkipsTracking(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: peer})
	// Validated ledger is older than rippled's 2-min freshness gate.
	o.validLedgerProvider = func() (uint32, time.Duration, bool) {
		return 5000, 5 * time.Minute, true
	}

	sc := &message.StatusChange{
		LedgerSeq:  5000,
		LedgerHash: make([]byte, 32),
	}
	encoded, err := message.Encode(sc)
	require.NoError(t, err)

	o.handleStatusChange(Event{PeerID: 1, Payload: encoded})
	assert.Equal(t, PeerTrackingUnknown, peer.Tracking())
}

func TestOverlay_handleStatusChange_NoProviderLeavesUnknown(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: peer})

	sc := &message.StatusChange{
		LedgerSeq:  5000,
		LedgerHash: make([]byte, 32),
	}
	encoded, err := message.Encode(sc)
	require.NoError(t, err)

	o.handleStatusChange(Event{PeerID: 1, Payload: encoded})
	assert.Equal(t, PeerTrackingUnknown, peer.Tracking())
}

func TestOverlay_handleStatusChange_ExplicitZeroLedgerSeqDiffersFromOmitted(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	peer.SetTracking(PeerTrackingConverged)
	omitted := NewPeer(PeerID(2), Endpoint{Host: "127.0.0.1", Port: 2}, false, id, nil)
	omitted.SetTracking(PeerTrackingConverged)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: peer, 2: omitted})
	o.validLedgerProvider = func() (uint32, time.Duration, bool) {
		return 5000, 30 * time.Second, true
	}

	explicitZero := &message.StatusChange{
		LedgerSeq:    0,
		LedgerSeqSet: true,
		LedgerHash:   make([]byte, 32),
	}
	encoded, err := message.Encode(explicitZero)
	require.NoError(t, err)
	o.handleStatusChange(Event{PeerID: 1, Payload: encoded})
	assert.Equal(t, PeerTrackingDiverged, peer.Tracking())

	omittedField, err := message.Encode(&message.StatusChange{LedgerHash: make([]byte, 32)})
	require.NoError(t, err)
	o.handleStatusChange(Event{PeerID: 2, Payload: omittedField})
	assert.Equal(t, PeerTrackingConverged, omitted.Tracking())
}

// PeersJSON's track field mirrors PeerImp::json (PeerImp.cpp:437-450):
// "diverged" / "unknown" emit; "converged" omits.
func TestOverlay_PeersJSON_TrackField(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	mk := func(state PeerTracking) *Peer {
		p := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
		p.SetTracking(state)
		return p
	}

	cases := []struct {
		name      string
		state     PeerTracking
		wantKey   bool
		wantValue string
	}{
		{"unknown_emits_unknown", PeerTrackingUnknown, true, "unknown"},
		{"diverged_emits_diverged", PeerTrackingDiverged, true, "diverged"},
		{"converged_omits_field", PeerTrackingConverged, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := newTestOverlayWithPeers(map[PeerID]*Peer{1: mk(tc.state)})
			out := o.PeersJSON()
			require.Len(t, out, 1)
			v, hasKey := out[0]["track"]
			assert.Equal(t, tc.wantKey, hasKey)
			if tc.wantKey {
				assert.Equal(t, tc.wantValue, v)
			}
		})
	}
}

func TestOutboundPeerOffTheNetworkIsDropped(t *testing.T) {
	diverge := func(p *Peer) { p.CheckTracking(1_000, 2_000) }
	converge := func(p *Peer) { p.CheckTracking(2_000, 2_000) }
	backdate := func(age time.Duration) func(*Peer) {
		return func(p *Peer) { p.trackingSince = p.trackingSince.Add(-age) }
	}
	for _, tc := range []struct {
		name    string
		inbound bool
		steps   []func(*Peer)
		after   time.Duration
		dropped bool
	}{
		{name: "unknown within the limit", after: 599 * time.Second},
		{name: "unknown too long", after: 601 * time.Second, dropped: true},
		{name: "diverged within the limit", steps: []func(*Peer){diverge}, after: 299 * time.Second},
		{name: "diverged too long", steps: []func(*Peer){diverge}, after: 301 * time.Second, dropped: true},
		{name: "still diverged", steps: []func(*Peer){diverge, backdate(200 * time.Second), diverge}, after: 101 * time.Second, dropped: true},
		{name: "diverged after a long unknown", steps: []func(*Peer){backdate(500 * time.Second), diverge}, after: 299 * time.Second},
		{name: "diverged again", steps: []func(*Peer){diverge, backdate(200 * time.Second), converge, diverge}, after: 101 * time.Second},
		{name: "converged", steps: []func(*Peer){converge}, after: time.Hour},
		{name: "inbound unknown", inbound: true, after: time.Hour},
		{name: "inbound diverged", inbound: true, steps: []func(*Peer){diverge}, after: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, tc.inbound, nil, nil)
			for _, step := range tc.steps {
				step(p)
			}
			err := p.runPingTick(time.Now().Add(tc.after))
			if tc.dropped {
				require.ErrorIs(t, err, ErrPeerNotUseful)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestOutboundPeerTrackingStartsWhenConnected(t *testing.T) {
	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, nil, nil)
	peer.maxUnknownTime = 301 * time.Second
	peer.trackingSince = time.Now().Add(-5 * time.Second)

	transitionStarted := time.Now()
	peer.setState(PeerStateConnected)
	transitionFinished := time.Now()

	connectedAt := peer.trackingSince
	require.False(t, connectedAt.Before(transitionStarted))
	require.False(t, connectedAt.After(transitionFinished))

	assert.False(t, peer.notUseful(connectedAt.Add(300*time.Second)))
	assert.False(t, peer.notUseful(connectedAt.Add(peer.maxUnknownTime)))
	assert.True(t, peer.notUseful(connectedAt.Add(peer.maxUnknownTime+time.Nanosecond)))
}

func TestPeerProbeFailurePriority(t *testing.T) {
	now := time.Unix(10_000, 0)
	prepareExpiredProbe := func(p *Peer, trackingExpired bool) {
		p.lastPingProbe = now.Add(-pingTimeout)
		p.recordPingSent(1, now.Add(-pingTimeout))
		if trackingExpired {
			p.trackingSince = now.Add(-p.maxUnknownTime - time.Nanosecond)
		}
	}

	t.Run("large send queue", func(t *testing.T) {
		peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, nil, nil)
		for range targetSendQueue {
			require.NoError(t, peer.Send([]byte{0}))
		}
		peer.largeSendQ.Store(sendqIntervals)
		prepareExpiredProbe(peer, true)
		require.ErrorIs(t, peer.runPingTick(now), ErrLargeSendQueue)
	})

	t.Run("not useful", func(t *testing.T) {
		peer := NewPeer(PeerID(2), Endpoint{Host: "127.0.0.1", Port: 2}, false, nil, nil)
		prepareExpiredProbe(peer, true)
		require.ErrorIs(t, peer.runPingTick(now), ErrPeerNotUseful)
	})

	t.Run("stale ping", func(t *testing.T) {
		peer := NewPeer(PeerID(3), Endpoint{Host: "127.0.0.1", Port: 3}, false, nil, nil)
		prepareExpiredProbe(peer, false)
		require.ErrorIs(t, peer.runPingTick(now), ErrPingTimeout)
	})

	t.Run("stale ping on subinterval", func(t *testing.T) {
		peer := NewPeer(PeerID(4), Endpoint{Host: "127.0.0.1", Port: 4}, false, nil, nil)
		prepareExpiredProbe(peer, true)
		peer.lastPingProbe = now.Add(-pingProbeInterval)
		require.ErrorIs(t, peer.runPingTick(now), ErrPingTimeout)
	})
}

func TestDroppedUselessPeerIsMarkedFailed(t *testing.T) {
	requirePeerTLSSupported(t)
	remote := startBootstrapTestOverlay(t)
	o := newLifecycleTestOverlay(t, WithTrackingTimeouts(time.Minute, 3*time.Minute))
	o.ctx = t.Context()
	address := remote.ListenAddr()
	require.NoError(t, o.Connect(address))
	require.Len(t, o.peers, 1)
	var peer *Peer
	for _, connected := range o.peers {
		peer = connected
	}

	now := time.Now()
	require.ErrorIs(t, peer.runPingTick(now.Add(2*time.Minute)), ErrPeerNotUseful)
	peer.CheckTracking(1_000, 2_000)
	err := peer.runPingTick(now.Add(4 * time.Minute))
	require.ErrorIs(t, err, ErrPeerNotUseful)

	peer.outbound.fatal <- err
	o.peerWG.Wait()

	entries := o.discovery.bootCache.Endpoints(0)
	require.Len(t, entries, 1)
	assert.Equal(t, address, entries[0].Address)
	assert.Equal(t, 1, entries[0].FailCount)
}
