package peermanagement

import (
	"context"
	"maps"
	"net"
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPeerWithRemoteKey(t *testing.T, o *Overlay, id PeerID, endpoint Endpoint, key *Identity) *Peer {
	t.Helper()
	peer := NewPeer(id, endpoint, false, o.identity, o.events)
	peer.remotePubKey = NewPublicKeyTokenFromBytes(key.PublicKey())
	peer.setState(PeerStateConnected)
	return peer
}

func TestOverlayRejectsDuplicateRemotePublicKey(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()))
	require.NoError(t, err)
	remote, err := GenerateIdentity()
	require.NoError(t, err)

	first := newPeerWithRemoteKey(t, o, 1, Endpoint{Host: "192.0.2.30", Port: 51235}, remote)
	duplicate := newPeerWithRemoteKey(t, o, 2, Endpoint{Host: "198.51.100.30", Port: 51235}, remote)
	require.NoError(t, o.addPeer(first))
	assert.ErrorIs(t, o.addPeer(duplicate), ErrAlreadyConnected)
	assert.Len(t, o.Peers(), 1)

	o.removePeer(first.ID())
	require.NoError(t, o.addPeer(duplicate))
	o.removePeer(duplicate.ID())
}

func TestOverlayRemotePublicKeyReservationIsAtomic(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()))
	require.NoError(t, err)
	remote, err := GenerateIdentity()
	require.NoError(t, err)
	peers := []*Peer{
		newPeerWithRemoteKey(t, o, 1, Endpoint{Host: "192.0.2.31", Port: 51235}, remote),
		newPeerWithRemoteKey(t, o, 2, Endpoint{Host: "198.51.100.31", Port: 51235}, remote),
	}
	results := make([]error, len(peers))
	var wg sync.WaitGroup
	for i, peer := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = o.reservePeerKey(peer, false)
		}()
	}
	wg.Wait()

	winner := -1
	for i, err := range results {
		if err == nil {
			require.Equal(t, -1, winner)
			winner = i
		} else {
			assert.ErrorIs(t, err, ErrAlreadyConnected)
		}
	}
	require.NotEqual(t, -1, winner)
	for _, peer := range peers {
		o.releasePeerKey(peer)
	}
}

func TestOverlayAllowsDistinctKeysOnSameIP(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()))
	require.NoError(t, err)
	firstKey, err := GenerateIdentity()
	require.NoError(t, err)
	secondKey, err := GenerateIdentity()
	require.NoError(t, err)

	first := newPeerWithRemoteKey(t, o, 1, Endpoint{Host: "192.0.2.32", Port: 51235}, firstKey)
	second := newPeerWithRemoteKey(t, o, 2, Endpoint{Host: "192.0.2.32", Port: 51236}, secondKey)
	require.NoError(t, o.addPeer(first))
	require.NoError(t, o.addPeer(second))
	assert.True(t, o.isConnectedTo(first.Endpoint()))
	assert.True(t, o.isConnectedTo(second.Endpoint()))
	assert.False(t, o.isConnectedTo(Endpoint{Host: "192.0.2.32", Port: 51237}))
	o.removePeer(first.ID())
	o.removePeer(second.ID())
}

func TestOverlayRejectsDuplicateResolvedEndpoint(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()))
	require.NoError(t, err)
	firstKey, err := GenerateIdentity()
	require.NoError(t, err)
	secondKey, err := GenerateIdentity()
	require.NoError(t, err)
	first := newPeerWithRemoteKey(t, o, 1, Endpoint{Host: "alias-a.example", Port: 51235}, firstKey)
	first.conn = fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.34"), Port: 51235}}
	second := newPeerWithRemoteKey(t, o, 2, Endpoint{Host: "alias-b.example", Port: 51235}, secondKey)
	second.conn = fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.34"), Port: 51235}}

	require.NoError(t, o.addPeer(first))
	assert.ErrorIs(t, o.addPeer(second), ErrAlreadyConnected)
	o.removePeer(first.ID())
}

func TestAddPeerCarriesOutboundResourceHandle(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()))
	require.NoError(t, err)
	remote, err := GenerateIdentity()
	require.NoError(t, err)
	endpoint := Endpoint{Host: "192.0.2.35", Port: 51235}
	peer := newPeerWithRemoteKey(t, o, 9, endpoint, remote)
	usage := o.resourceManager.NewOutboundEndpoint(endpoint.String())
	require.NotNil(t, usage)
	usage.Charge(resource.NewCharge(resource.DecayWindowSeconds*100, "pre-dial"), "")

	require.NoError(t, o.addPeerWithUsage(peer, usage))
	entries := o.resourceManager.Snapshot(0)
	require.Len(t, entries, 1)
	assert.Equal(t, "outbound", entries[0].Type)
	assert.Equal(t,
		"IP Address: 192.0.2.35:51235, Public Key: "+remote.EncodedPublicKey(),
		entries[0].Address,
	)
	assert.Positive(t, entries[0].Local)

	o.removePeer(peer.ID())
	assert.Equal(t, 1, o.resourceManager.Stats().Retained)
	reacquired := o.resourceManager.NewOutboundEndpoint(endpoint.String())
	require.NotNil(t, reacquired)
	assert.Positive(t, reacquired.Balance())
	reacquired.Release()
}

func TestOverlayInboundIPLimit(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()), WithIPLimit(2))
	require.NoError(t, err)
	assert.True(t, o.reserveInboundIP("55.104.0.2"))
	assert.True(t, o.reserveInboundIP("55.104.0.2"))
	assert.False(t, o.reserveInboundIP("55.104.0.2"))
	o.releaseConnectedIP("55.104.0.2")
	assert.True(t, o.reserveInboundIP("55.104.0.2"))
}

func TestOverlayReleasesInboundIPAfterPeerClose(t *testing.T) {
	o, err := New(WithDataDir(t.TempDir()), WithIPLimit(1))
	require.NoError(t, err)
	remote, err := GenerateIdentity()
	require.NoError(t, err)
	peer := NewPeer(1, Endpoint{Host: "55.104.0.3", Port: 51235}, true, o.identity, o.events)
	peer.remotePubKey = NewPublicKeyTokenFromBytes(remote.PublicKey())

	require.True(t, o.reserveInboundIP(peer.Endpoint().Host))
	require.NoError(t, o.addPeer(peer))
	require.NoError(t, peer.Close())
	o.removePeer(peer.ID())
	assert.True(t, o.reserveInboundIP(peer.Endpoint().Host))
}

func connectedIPCounts(o *Overlay) map[string]int {
	o.peersMu.RLock()
	defer o.peersMu.RUnlock()
	return maps.Clone(o.connectedIPs)
}

func TestOverlayIPLimitCountsOutboundDials(t *testing.T) {
	const host = "55.104.0.4"
	o := newLifecycleTestOverlay(t, WithMaxPeers(20), WithMaxInbound(10), WithMaxOutbound(10), WithIPLimit(2))
	o.addConnectedIP(host)
	require.True(t, o.reserveInboundIP(host))
	require.False(t, o.reserveInboundIP(host))
	o.addConnectedIP(host)
	o.releaseConnectedIP(host)
	require.False(t, o.reserveInboundIP(host))
	o.releaseConnectedIP(host)
	require.True(t, o.reserveInboundIP(host))

	for range 3 {
		require.True(t, o.reserveInboundIP("10.0.0.4"))
	}
}

func TestOverlayCountsOutboundIPUntilClosed(t *testing.T) {
	requirePeerTLSSupported(t)
	counted := map[string]int{"127.0.0.1": 1}
	newDialer := func(t *testing.T) *Overlay {
		o := newLifecycleTestOverlay(t)
		o.ctx = t.Context()
		return o
	}

	t.Run("dial in progress", func(t *testing.T) {
		silent, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer silent.Close()
		o := newDialer(t)
		ctx, cancel := context.WithCancel(t.Context())
		dialed := make(chan error, 1)
		go func() { dialed <- o.ConnectContext(ctx, silent.Addr().String()) }()
		conn, err := silent.Accept()
		require.NoError(t, err)
		defer conn.Close()
		assert.Equal(t, counted, connectedIPCounts(o))

		cancel()
		require.Error(t, <-dialed)
		assert.Empty(t, connectedIPCounts(o))
	})

	t.Run("duplicate node key", func(t *testing.T) {
		remote := startBootstrapTestOverlay(t)
		o := newDialer(t)
		o.peerKeys[string(remote.identity.PublicKey())] = 99
		require.ErrorIs(t, o.Connect(remote.ListenAddr()), ErrAlreadyConnected)
		assert.Empty(t, connectedIPCounts(o))
	})

	t.Run("established", func(t *testing.T) {
		remote := startBootstrapTestOverlay(t)
		o := newDialer(t)
		require.NoError(t, o.Connect(remote.ListenAddr()))
		assert.Equal(t, counted, connectedIPCounts(o))
		require.ErrorIs(t, o.Connect(remote.ListenAddr()), ErrAlreadyConnected)
		assert.Equal(t, counted, connectedIPCounts(o))

		for _, peer := range o.connectedPeers() {
			require.NoError(t, peer.peer.Close())
		}
		o.peerWG.Wait()
		assert.Empty(t, connectedIPCounts(o))
	})
}
