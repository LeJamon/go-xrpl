package peermanagement

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func TestPeerRelayedLedgerRequestRoomAndReplyAccounting(t *testing.T) {
	peer := NewPeer(PeerID(9), Endpoint{Host: "127.0.0.1", Port: 51235}, true, nil, nil)
	fee := resource.FeeTrivialPeer().Times(25)
	for i := 0; i < maxRelayedRepliesPerRequester; i++ {
		hash := [32]byte{byte(i + 1)}
		require.True(t, peer.AddRelayedRequest(PeerID(4), hash, message.LedgerInfoBase, fee))
	}
	require.False(t, peer.hasRelayedRequestRoom(PeerID(4)))
	require.Equal(t,
		RelayedRequestAwaited,
		peer.TakeRelayedRequest(PeerID(4), [32]byte{1}, message.LedgerInfoBase, 1<<20+1),
	)
	require.True(t, peer.hasRelayedRequestRoom(PeerID(4)))
}

func TestPeerServedRelayedBalanceGatesRequests(t *testing.T) {
	peer := NewPeer(PeerID(9), Endpoint{Host: "127.0.0.1", Port: 51235}, true, nil, nil)
	replyFee := resource.ReplyBytesFee(softMaxRelayedReplyBytes)
	for i := 0; i < 45; i++ {
		peer.RecordServedRelayedReply(replyFee)
	}
	require.False(t, peer.HasRelayedAllowance())
	require.False(t, peer.AdmitRelayedRequest(resource.FeeTrivialPeer()))
}
