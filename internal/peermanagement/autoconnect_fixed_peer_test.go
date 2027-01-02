package peermanagement

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoconnectDialsFixedPeerWhenOrdinarySlotsAreFull(t *testing.T) {
	requirePeerTLSSupported(t)
	for _, tc := range []struct {
		name  string
		ready bool
	}{
		{"warm", true},
		{"cold", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			dialled := make(chan struct{}, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				dialled <- struct{}{}
				_ = conn.Close()
			}()

			o := newLifecycleTestOverlay(t, WithFixedPeers(listener.Addr().String()))
			o.bootstrap.ready.Store(tc.ready)
			o.ctx = t.Context()
			require.NoError(t, o.discovery.Start(t.Context()))
			t.Cleanup(o.discovery.Stop)
			ordinary := NewPeer(1, Endpoint{Host: "203.0.113.9", Port: 51235}, false, o.identity, o.events)
			o.peers[ordinary.ID()] = ordinary
			require.Equal(t, o.cfg.MaxOutbound, o.ordinaryOutboundCount())

			o.autoconnect(t.Context())
			o.peerStartWG.Wait()

			assert.Len(t, dialled, 1)
			assert.Zero(t, o.bootstrap.activeCount())
		})
	}
}

func TestDroppedFixedPeerWaitsBeforeRedialWhenOrdinarySlotsAreFull(t *testing.T) {
	const fixed = "192.0.2.40:51235"
	now := time.Unix(10_000, 0)
	d := NewDiscovery(&Config{
		FixedPeers: []string{fixed},
		Clock:      func() time.Time { return now },
	}, make(chan Event, 1))
	d.MarkConnected(fixed, PeerID(1))
	require.Empty(t, d.SelectPeersToConnect(0))

	d.MarkDisconnected(PeerID(1))
	assert.Empty(t, d.SelectPeersToConnect(0))
	now = now.Add(recentConnectAttempt)
	assert.Equal(t, []string{fixed}, d.SelectPeersToConnect(0))
}

func TestColdInboundCoveredFixedPeerWaitsBeforeRedial(t *testing.T) {
	const fixed = "192.0.2.40:51235"
	now := time.Unix(11_000, 0)
	d := NewDiscovery(&Config{
		FixedPeers: []string{fixed},
		Clock:      func() time.Time { return now },
	}, make(chan Event, 1))
	d.AddPeer(fixed, 0, 0)
	d.SyncConnectedHosts(map[string]struct{}{"192.0.2.40": {}})

	now = now.Add(2 * recentConnectAttempt)
	require.Empty(t, d.selectPeersToConnect(0, true))
	d.SyncConnectedState(nil)

	assert.Empty(t, d.selectPeersToConnect(0, true))
	now = now.Add(recentConnectAttempt - time.Nanosecond)
	assert.Empty(t, d.selectPeersToConnect(0, true))
	now = now.Add(time.Nanosecond)
	assert.Equal(t, []string{fixed}, d.selectPeersToConnect(0, true))
}

func TestColdLongLivedFixedPeerWaitsBeforeRedial(t *testing.T) {
	const fixed = "192.0.2.41:51235"
	now := time.Unix(12_000, 0)
	d := NewDiscovery(&Config{
		FixedPeers: []string{fixed},
		Clock:      func() time.Time { return now },
	}, make(chan Event, 1))
	d.MarkConnected(fixed, PeerID(1))

	now = now.Add(2 * recentConnectAttempt)
	require.Empty(t, d.selectPeersToConnect(0, true))
	d.MarkDisconnected(PeerID(1))

	assert.Empty(t, d.selectPeersToConnect(0, true))
	now = now.Add(recentConnectAttempt - time.Nanosecond)
	assert.Empty(t, d.selectPeersToConnect(0, true))
	now = now.Add(time.Nanosecond)
	assert.Equal(t, []string{fixed}, d.selectPeersToConnect(0, true))
}
