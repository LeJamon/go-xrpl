package peermanagement

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func newManifestQueueTestOverlay() *Overlay {
	return &Overlay{
		manifestMessages:  make(chan *InboundMessage, manifestQueueMaxMessages),
		manifestByPeer:    make(map[PeerID]int),
		manifestDeadPeers: make(map[PeerID]int),
	}
}

func TestManifestQueueBoundsAndAccounting(t *testing.T) {
	o := newManifestQueueTestOverlay()
	msg := &InboundMessage{PeerID: 7, WireSize: 17, Payload: make([]byte, 51)}
	require.True(t, o.enqueueManifest(msg))
	require.Equal(t, 1, len(o.manifestMessages))
	stats := o.ManifestQueueStats()
	require.Equal(t, uint64(1), stats["manifest_queue_peak_size"])

	require.Equal(t, uint64(51), o.manifestQueuedBytes)
	require.True(t, o.DequeueManifest(<-o.manifestMessages))
	require.Equal(t, uint64(0), o.manifestQueuedBytes)
	require.Equal(t, 0, o.manifestByPeer[7])

	o.manifestByPeer[7] = manifestQueueMaxPerPeer
	require.False(t, o.enqueueManifest(&InboundMessage{PeerID: 7, WireSize: 1}))
	require.Equal(t, uint64(1), o.ManifestQueueStats()["manifest_per_peer_cap_hits"])
}

func TestManifestQueueDropsQueuedMessagesFromDisconnectedPeer(t *testing.T) {
	o := newManifestQueueTestOverlay()
	msg := &InboundMessage{PeerID: 11, Payload: make([]byte, 23)}
	require.True(t, o.enqueueManifest(msg))
	o.ReleaseManifestPeer(11)
	require.Zero(t, o.ManifestQueueStats()["manifest_dead_peer_drops"])
	require.False(t, o.DequeueManifest(<-o.manifestMessages))
	require.Equal(t, uint64(1), o.ManifestQueueStats()["manifest_dead_peer_drops"])
	require.Empty(t, o.manifestDeadPeers)
	require.Equal(t, uint64(0), o.manifestQueuedBytes)
}

func TestManifestIntakeCharges(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count       int
		atPeerLimit bool
		wantCost    int
	}{
		{"global limit", 1, false, resource.FeeTrivialPeer().Cost()},
		{"large list at global limit", 101, false, resource.FeeModerateBurdenPeer().Cost()},
		{"peer limit", 1, true, resource.FeeHeavyBurdenPeer().Cost() + resource.FeeTrivialPeer().Cost()},
		{"empty list", 0, true, resource.FeeUselessData().Cost()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newManifestQueueTestOverlay()
			_, peer, consumer := newTransactionAccountingOverlay(t, 0, false)
			peer.SetManifestEnqueue(o.enqueueManifest)
			o.manifestQueuedBytes = manifestQueueMaxBytes
			if tc.atPeerLimit {
				o.manifestByPeer[peer.ID()] = manifestQueueMaxPerPeer
			}
			list := make([]message.Manifest, tc.count)
			for i := range list {
				list[i].STObject = make([]byte, 53)
			}
			payload, err := message.Encode(&message.Manifests{List: list})
			require.NoError(t, err)
			count, err := message.ManifestCount(payload)
			require.NoError(t, err)
			require.Equal(t, tc.count, count)
			for range resource.DecayWindowSeconds {
				handled := peer.dispatchEvent(Event{Type: EventMessageReceived, PeerID: peer.ID(),
					MessageType: message.TypeManifests, Payload: payload, manifestCount: count})
				require.Equal(t, count == 0, handled)
			}
			require.Equal(t, int64(tc.wantCost), consumer.Balance())
			require.Empty(t, o.manifestMessages)
		})
	}
}
