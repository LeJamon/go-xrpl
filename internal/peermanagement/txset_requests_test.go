package peermanagement

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTxSetRequestsTrackRecipients(t *testing.T) {
	first, second := newTestPeer(t, 1), newTestPeer(t, 2)
	first.setState(PeerStateConnected)
	second.setState(PeerStateConnected)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: first, 2: second})
	hash, frame := [32]byte{1}, []byte{0xaa}

	require.NoError(t, o.BroadcastTxSetRequest(hash, map[PeerID]bool{2: true}, frame))
	require.False(t, o.TakeTxSetRequest(2, hash))
	require.False(t, o.TakeTxSetRequest(1, [32]byte{2}))
	require.True(t, o.TakeTxSetRequest(1, hash))
	require.False(t, o.TakeTxSetRequest(1, hash))
	require.NoError(t, o.BroadcastTxSetRequest(hash, map[PeerID]bool{1: true, 2: true}, frame))
	require.True(t, o.TakeTxSetRequest(1, hash))
	require.True(t, o.TakeTxSetRequest(2, hash))

	second.closed.Store(true)
	require.ErrorIs(t, o.BroadcastTxSetRequest(hash, nil, frame), ErrConnectionClosed)
	require.True(t, o.TakeTxSetRequest(1, hash))
	require.False(t, o.TakeTxSetRequest(2, hash))
	require.ErrorIs(t, o.SendTxSetRequest(3, hash, frame), ErrPeerNotFound)
	require.False(t, o.TakeTxSetRequest(3, hash))
}

func TestTxSetRequestsExpireAndRenew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTestPeer(t, 1)
		o := newTestOverlayWithPeers(map[PeerID]*Peer{1: p})
		hash := [32]byte{1}
		ask := func() { require.NoError(t, o.SendTxSetRequest(1, hash, []byte{1})) }
		take := func() bool { return o.TakeTxSetRequest(1, hash) }

		for range 5 {
			ask()
		}
		time.Sleep(30 * time.Second)
		for range 4 {
			require.True(t, take())
		}
		require.False(t, take())

		ask()
		ask()
		time.Sleep(30*time.Second + time.Nanosecond)
		require.False(t, take())
		ask()
		require.True(t, take())
		require.True(t, take())
		require.False(t, take())

		ask()
		time.Sleep(time.Minute + time.Nanosecond)
		ask()
		require.True(t, take())
		require.False(t, take())
	})
}
