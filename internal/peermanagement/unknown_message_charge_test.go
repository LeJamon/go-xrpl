package peermanagement

import (
	"bufio"
	"bytes"
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func TestPeerReadLoop_ChargesUnknownMessageType(t *testing.T) {
	for _, size := range []int{message.HeaderSizeUncompressed, message.HeaderSizeUncompressed + 2} {
		frame, err := message.BuildWireMessage(message.MessageType(99), []byte{0x08, 0x01})
		require.NoError(t, err)
		peer := NewPeer(PeerID(901), Endpoint{Host: "192.0.2.9", Port: 51235}, false, nil, make(chan Event, 4))
		charges := recordPeerCharges(peer)
		peer.bufReader = bufio.NewReader(bytes.NewReader(frame[:size]))
		require.Error(t, peer.readLoop(context.Background()))
		require.Equal(t, "["+resource.FeeUselessData().String()+"(unknown type)]", charges.String())
	}
}
