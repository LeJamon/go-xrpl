package peermanagement

import (
	"bufio"
	"bytes"
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func readFramesCharge(t *testing.T, frame []byte, setup ...func(*Peer)) (int64, int64) {
	t.Helper()
	identity, err := NewIdentity()
	require.NoError(t, err)
	peer := NewPeer(PeerID(902), Endpoint{Host: "192.0.2.9", Port: 51235}, false, identity, make(chan Event, 4))
	for _, fn := range setup {
		fn(peer)
	}
	manager := resource.NewManager(nil, nil)
	consumer := manager.NewInboundEndpoint(peer.Endpoint().String())
	peer.attachUsage(consumer, func() {})
	peer.bufReader = bufio.NewReader(bytes.NewReader(frame))

	require.Error(t, peer.readLoop(context.Background()))

	reference := manager.NewInboundEndpoint("192.0.2.10:51235")
	reference.Charge(resource.FeeMalformedData(), "reference")
	return consumer.Balance(), reference.Balance()
}

func TestPeerReadLoop_ChargesMalformedFrame(t *testing.T) {
	malformedPing := protowire.AppendTag(nil, 1, protowire.VarintType)
	malformedPing = protowire.AppendVarint(malformedPing, 0)
	malformedPing = append(malformedPing, 0x10, 0x80)
	pingFrame, err := message.BuildWireMessage(message.TypePing, malformedPing)
	require.NoError(t, err)

	badFlags := []byte{0x40, 0x00, 0x00, 0x02, 0x00, byte(message.TypePing), 0x08, 0x00}

	compressed := make([]byte, 10+4)
	compressed[0] = byte(message.AlgorithmLZ4)
	compressed[3] = 4
	compressed[5] = byte(message.TypePing)
	compressed[9] = 8

	spooled := compressedManifestFrame(t, bytes.Repeat([]byte{0xff}, (manifestSpoolThreshold+1)/255+1), manifestSpoolThreshold+1)
	spool := func(peer *Peer) {
		peer.handshakeCfg.EnableCompression = true
		peer.capabilities = NewPeerCapabilities()
		peer.capabilities.Features.Enable(FeatureCompression)
		peer.SetManifestPayloadLimit(manifestSpoolThreshold + 1)
		peer.SetManifestSpoolDir(t.TempDir())
	}

	for name, tc := range map[string]struct {
		frame []byte
		setup []func(*Peer)
	}{
		"unparsable payload":       {frame: pingFrame},
		"invalid header flags":     {frame: badFlags},
		"invalid header marker":    {frame: badFlags[:1]},
		"unnegotiated compression": {frame: compressed},
		"spooled manifests lz4":    {frame: spooled, setup: []func(*Peer){spool}},
	} {
		t.Run(name, func(t *testing.T) {
			got, want := readFramesCharge(t, tc.frame, tc.setup...)
			require.Equal(t, want, got)
		})
	}
}

func TestPeerReadLoop_TruncatedFrameIsNotCharged(t *testing.T) {
	frame, err := message.BuildWireMessage(message.TypePing, []byte{0x08, 0x00})
	require.NoError(t, err)
	got, _ := readFramesCharge(t, frame[:len(frame)-1])
	require.Zero(t, got)
}
