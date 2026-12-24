package peermanagement

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newHandoutOverlay(t *testing.T, now *time.Time, opts ...Option) *Overlay {
	t.Helper()
	opts = append([]Option{
		WithListenAddr(""),
		WithVerifyEndpoints(false),
		func(c *Config) { c.Clock = func() time.Time { return *now } },
	}, opts...)
	o, err := New(opts...)
	require.NoError(t, err)
	require.NoError(t, o.discovery.Start(t.Context()))
	t.Cleanup(o.discovery.Stop)
	return o
}

func addHandoutPeer(t *testing.T, o *Overlay, id PeerID, host string) *Peer {
	t.Helper()
	peer := NewPeer(id, Endpoint{Host: host, Port: 51235}, false, o.identity, o.events)
	peer.conn = fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP(host), Port: 51235}}
	peer.setState(PeerStateConnected)
	peer.setTracking(PeerTrackingConverged)
	o.peers[id] = peer
	return peer
}

func announceEndpoints(t *testing.T, o *Overlay, from *Peer, endpoints ...message.Endpointv2) {
	t.Helper()
	o.onMessageReceived(Event{
		PeerID:      from.ID(),
		MessageType: message.TypeEndpoints,
		Payload:     encodeEndpoints(t, 2, endpoints),
	})
}

func queuedEndpoints(t *testing.T, recipient *Peer) map[string]uint32 {
	t.Helper()
	sent := make(map[string]uint32)
	if recipient.SendQueueLen() == 0 {
		return sent
	}
	_, payload, err := readTestFrame(bytes.NewReader(requireOutboundFrame(t, recipient)))
	require.NoError(t, err)
	decoded, err := message.Decode(message.TypeEndpoints, payload)
	require.NoError(t, err)
	for _, e := range decoded.(*message.Endpoints).EndpointsV2 {
		sent[e.Endpoint] = e.Hops
	}
	return sent
}

func TestEndpointHandoutsOnlyCarryAnnouncedAddresses(t *testing.T) {
	const (
		privateFixed = "198.51.100.1:51235"
		publicFixed  = "198.51.100.2:51235"
		bootstrap    = "198.51.100.3:51235"
		dialled      = "198.51.100.4:51235"
		redirected   = "198.51.100.5:51235"
		announced    = "198.51.100.6:51235"
	)
	now := time.Unix(10_000, 0)
	o := newHandoutOverlay(t, &now, WithFixedPeers(privateFixed, publicFixed), WithBootstrapPeers(bootstrap))
	o.discovery.MarkConnected(dialled, PeerID(9))
	o.ingestRedirectEndpoints([]string{redirected}, PeerID(9))
	fixedPeer := addHandoutPeer(t, o, 1, "198.51.100.2")
	recipient := addHandoutPeer(t, o, 2, "203.0.113.1")

	o.sendEndpoints()
	assert.Empty(t, queuedEndpoints(t, recipient))
	assert.Empty(t, o.collectRedirectEndpoints(net.ParseIP("203.0.113.2")))

	announceEndpoints(t, o, fixedPeer,
		message.Endpointv2{Endpoint: "[::]:51235", Hops: 0},
		message.Endpointv2{Endpoint: announced, Hops: 1},
	)

	o.sendEndpoints()
	assert.Equal(t, map[string]uint32{publicFixed: 1, announced: 2}, queuedEndpoints(t, recipient))
	assert.ElementsMatch(t, []string{publicFixed, announced},
		o.collectRedirectEndpoints(net.ParseIP("203.0.113.2")))
}

func TestEndpointHandoutsExpire(t *testing.T) {
	const address = "198.51.100.6:51235"
	type mention struct {
		at   time.Duration
		hops uint32
	}
	for _, tc := range []struct {
		name     string
		mentions []mention
		at       time.Duration
		want     map[string]uint32
	}{
		{"just heard", []mention{{0, 2}}, 29 * time.Second, map[string]uint32{address: 3}},
		{"not heard again", []mention{{0, 2}}, 30 * time.Second, map[string]uint32{}},
		{"refreshed at the same distance", []mention{{0, 2}, {20 * time.Second, 2}}, 49 * time.Second, map[string]uint32{address: 3}},
		{"refreshed from closer", []mention{{0, 2}, {20 * time.Second, 1}}, 49 * time.Second, map[string]uint32{address: 2}},
		{"not refreshed from farther", []mention{{0, 2}, {20 * time.Second, 3}}, 30 * time.Second, map[string]uint32{}},
		{"heard from farther after expiry", []mention{{0, 2}, {30 * time.Second, 3}}, 59 * time.Second, map[string]uint32{address: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(10_000, 0)
			now := start
			o := newHandoutOverlay(t, &now)
			recipient := addHandoutPeer(t, o, 1, "203.0.113.1")
			for i, m := range tc.mentions {
				now = start.Add(m.at)
				from := addHandoutPeer(t, o, PeerID(10+i), "203.0.113.2")
				announceEndpoints(t, o, from, message.Endpointv2{Endpoint: address, Hops: m.hops})
			}
			now = start.Add(tc.at)

			o.sendEndpoints()
			assert.Equal(t, tc.want, queuedEndpoints(t, recipient))
			assert.Len(t, o.collectRedirectEndpoints(nil), len(tc.want))
			assert.Equal(t, []string{address}, o.discovery.SelectPeersToConnect(1))
		})
	}
}

func TestSendEndpointsSkipsWhatTheRecipientKnows(t *testing.T) {
	const address = "198.51.100.6:51235"
	now := time.Unix(10_000, 0)
	o := newHandoutOverlay(t, &now)
	sender := addHandoutPeer(t, o, 1, "203.0.113.1")
	farther := addHandoutPeer(t, o, 2, "203.0.113.2")
	owner := NewPeer(3, Endpoint{Host: "::ffff:198.51.100.6", Port: 40000}, true, o.identity, o.events)
	owner.setState(PeerStateConnected)
	o.peers[owner.ID()] = owner
	other := addHandoutPeer(t, o, 4, "203.0.113.4")

	announceEndpoints(t, o, farther, message.Endpointv2{Endpoint: address, Hops: 2})
	now = now.Add(10 * time.Second)
	announceEndpoints(t, o, sender, message.Endpointv2{Endpoint: address, Hops: 1})

	o.sendEndpoints()
	assert.Empty(t, queuedEndpoints(t, sender), "sent back to its source")
	assert.Empty(t, queuedEndpoints(t, owner), "sent to its owner on another port")
	assert.Equal(t, map[string]uint32{address: 2}, queuedEndpoints(t, farther))
	assert.Equal(t, map[string]uint32{address: 2}, queuedEndpoints(t, other))
}

func TestSendEndpointsCarriesOneAddressPerHost(t *testing.T) {
	now := time.Unix(10_000, 0)
	o := newHandoutOverlay(t, &now)
	sender := addHandoutPeer(t, o, 1, "203.0.113.1")
	recipient := addHandoutPeer(t, o, 2, "203.0.113.2")
	announceEndpoints(t, o, sender,
		message.Endpointv2{Endpoint: "198.51.100.6:51235", Hops: 1},
		message.Endpointv2{Endpoint: "198.51.100.6:51236", Hops: 1},
		message.Endpointv2{Endpoint: "198.51.100.7:51235", Hops: 1},
	)

	o.sendEndpoints()
	assert.Len(t, queuedEndpoints(t, recipient), 2)
}
