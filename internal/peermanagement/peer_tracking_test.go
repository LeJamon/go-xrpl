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
		{"zero_peer_seq_no_op", 0, 1000, PeerTrackingUnknown, PeerTrackingUnknown},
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

func TestOverlay_handleStatusChange_ZeroLedgerSeqSkipsTracking(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: peer})
	o.validLedgerProvider = func() (uint32, time.Duration, bool) {
		return 5000, 30 * time.Second, true
	}

	// LedgerSeq=0 — peer reported no ledger info; tracking must not flip.
	sc := &message.StatusChange{
		LedgerSeq:  0,
		LedgerHash: make([]byte, 32),
	}
	encoded, err := message.Encode(sc)
	require.NoError(t, err)

	o.handleStatusChange(Event{PeerID: 1, Payload: encoded})
	assert.Equal(t, PeerTrackingUnknown, peer.Tracking())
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
