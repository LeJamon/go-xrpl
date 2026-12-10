package peermanagement

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func repeatedHashes(count int) []byte {
	field := protowire.AppendTag(nil, 1, protowire.BytesType)
	field = protowire.AppendBytes(field, make([]byte, 32))
	return bytes.Repeat(field, count)
}

func TestPeerReadLoop_TooManyEntriesChargesInvalidData(t *testing.T) {
	for _, test := range []struct {
		name    string
		msgType message.MessageType
		payload []byte
		txrr    bool
	}{
		{"transactions unnegotiated", message.TypeTransactions, peerRepeatedTransactionField(10_001), false},
		{"transactions negotiated", message.TypeTransactions, peerRepeatedTransactionField(10_001), true},
		{"have transactions unnegotiated", message.TypeHaveTransactions, repeatedHashes(10_001), false},
		{"have transactions negotiated", message.TypeHaveTransactions, repeatedHashes(10_001), true},
		{"validator list blobs", message.TypeValidatorListCollection, peerValidatorListCollectionPayload(2, 6), false},
		{"cap before malformed bytes", message.TypeTransactions, append(peerRepeatedTransactionField(10_001), 0x15, 1, 2, 3), true},
		{"cap before missing version", message.TypeEndpoints, peerEndpointEntries(1_024), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			frame, err := message.BuildWireMessage(test.msgType, test.payload)
			require.NoError(t, err)
			identity, err := NewIdentity()
			require.NoError(t, err)
			events := make(chan Event, 1)
			peer := NewPeer(PeerID(903), Endpoint{Host: "192.0.2.9", Port: 51235}, false, identity, events)
			manager := resource.NewManager(nil, nil)
			consumer := manager.NewInboundEndpoint(peer.Endpoint().String())
			peer.attachUsage(consumer, func() {})
			if test.txrr {
				peer.handshakeCfg.EnableTxReduceRelay = true
				peer.capabilities = NewPeerCapabilities()
				peer.capabilities.Features.Enable(FeatureTxReduceRelay)
			}
			peer.bufReader = bufio.NewReader(bytes.NewReader(frame))

			require.ErrorIs(t, peer.readLoop(context.Background()), io.EOF)
			require.Empty(t, events)
			reference := manager.NewInboundEndpoint("192.0.2.10:51235")
			reference.Charge(resource.FeeInvalidData(), "reference")
			require.Equal(t, reference.Balance(), consumer.Balance())
		})
	}
}
