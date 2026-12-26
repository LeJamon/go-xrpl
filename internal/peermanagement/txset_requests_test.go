package peermanagement

import (
	"bufio"
	"bytes"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func TestTxSetRequestsTrackRecipients(t *testing.T) {
	first, second := newTestPeer(t, 1), newTestPeer(t, 2)
	first.setState(PeerStateConnected)
	second.setState(PeerStateConnected)
	o := newTestOverlayWithPeers(map[PeerID]*Peer{1: first, 2: second})
	hash, frame := [32]byte{1}, []byte{0xaa}

	require.NoError(t, o.BroadcastTxSetRequest(hash, map[PeerID]bool{2: true}, frame))
	require.False(t, second.takeTxSetRequest(hash))
	require.False(t, first.takeTxSetRequest([32]byte{2}))
	require.True(t, first.takeTxSetRequest(hash))
	require.False(t, first.takeTxSetRequest(hash))
	require.NoError(t, o.BroadcastTxSetRequest(hash, map[PeerID]bool{1: true, 2: true}, frame))
	require.True(t, first.takeTxSetRequest(hash))
	require.True(t, second.takeTxSetRequest(hash))

	second.closed.Store(true)
	require.ErrorIs(t, o.BroadcastTxSetRequest(hash, nil, frame), ErrConnectionClosed)
	require.True(t, first.takeTxSetRequest(hash))
	require.False(t, second.takeTxSetRequest(hash))
	require.ErrorIs(t, o.SendTxSetRequest(3, hash, frame), ErrPeerNotFound)
}

func TestTxSetReplyMatchedBeforeDispatch(t *testing.T) {
	events := make(chan Event, 6)
	p := newIntakeTestPeer(t, peerIntake{acquisitionEvents: events})
	hash := [32]byte{1}
	var wire bytes.Buffer
	write := func(reply message.LedgerData) {
		t.Helper()
		frame, err := message.EncodeFrame(&reply)
		require.NoError(t, err)
		wire.Write(frame)
	}
	reply := message.LedgerData{
		InfoType: message.LedgerInfoTsCandidate, LedgerHash: hash[:],
		Nodes: []message.LedgerNode{{NodeData: []byte{1}}},
	}
	cookie := reply
	cookie.RequestCookieSet = true
	write(cookie)
	write(message.LedgerData{InfoType: reply.InfoType, LedgerHash: hash[:]})
	other := reply
	other.InfoType = message.LedgerInfoAsNode
	write(other)
	invalid := reply
	invalid.LedgerSeq = 1
	write(invalid)
	write(reply)
	write(reply)

	require.NoError(t, p.sendTxSetRequest(hash, []byte{1}))
	p.bufReader = bufio.NewReader(&wire)
	require.ErrorIs(t, p.readLoop(t.Context()), io.EOF)
	require.Len(t, events, 6)
	// A later request cannot turn an already queued duplicate into a reply.
	require.NoError(t, p.sendTxSetRequest(hash, []byte{1}))
	for _, requested := range []bool{false, false, false, false, true, false} {
		evt := <-events
		msg := evt.inboundMessage()
		require.Equal(t, requested, msg.TxSetRequested)
		require.NoError(t, msg.Close())
	}
	require.True(t, p.takeTxSetRequest(hash))
}

func TestTxSetRequestsExpireAndRenew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTestPeer(t, 1)
		o := newTestOverlayWithPeers(map[PeerID]*Peer{1: p})
		hash := [32]byte{1}
		ask := func() { require.NoError(t, o.SendTxSetRequest(1, hash, []byte{1})) }
		take := func() bool { return p.takeTxSetRequest(hash) }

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
		require.False(t, p.takeTxSetRequest([32]byte{2}))
		require.Empty(t, p.txSetRequests.pending)
		ask()
		require.True(t, take())
		require.False(t, take())
	})
}
