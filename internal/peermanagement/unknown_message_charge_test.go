package peermanagement

import (
	"bufio"
	"bytes"
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func TestPeerReadLoop_ChargesUnknownMessageType(t *testing.T) {
	identity, err := NewIdentity()
	require.NoError(t, err)
	peer := NewPeer(PeerID(901), Endpoint{Host: "192.0.2.9", Port: 51235}, false, identity, make(chan Event, 4))
	manager := resource.NewManager(nil, nil)
	consumer := manager.NewInboundEndpoint(peer.Endpoint().String())
	peer.attachUsage(consumer, func() {})

	payload := []byte{0x08, 0x01}
	frame := make([]byte, 6+len(payload))
	frame[3] = byte(len(payload))
	frame[5] = 99
	copy(frame[6:], payload)
	peer.bufReader = bufio.NewReader(bytes.NewReader(frame))

	_ = peer.readLoop(context.Background())

	reference := manager.NewInboundEndpoint("192.0.2.10:51235")
	reference.Charge(resource.FeeUselessData(), "reference")
	require.Positive(t, consumer.Balance())
	require.Equal(t, reference.Balance(), consumer.Balance())
}
