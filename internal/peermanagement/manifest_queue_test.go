package peermanagement

import (
	"testing"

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
	msg := &InboundMessage{PeerID: 7, WireSize: 17}
	require.True(t, o.enqueueManifest(msg))
	require.Equal(t, 1, len(o.manifestMessages))
	stats := o.ManifestQueueStats()
	require.Equal(t, uint64(1), stats["manifest_queue_peak_size"])

	o.AcknowledgeManifest(<-o.manifestMessages)
	require.Equal(t, uint64(0), o.manifestQueuedBytes)
	require.Equal(t, 0, o.manifestByPeer[7])

	o.manifestByPeer[7] = manifestQueueMaxPerPeer
	require.False(t, o.enqueueManifest(&InboundMessage{PeerID: 7, WireSize: 1}))
	require.Equal(t, uint64(1), o.ManifestQueueStats()["manifest_per_peer_cap_hits"])
}

func TestManifestQueueDropsQueuedMessagesFromDisconnectedPeer(t *testing.T) {
	o := newManifestQueueTestOverlay()
	msg := &InboundMessage{PeerID: 11, WireSize: 23}
	require.True(t, o.enqueueManifest(msg))
	o.ReleaseManifestPeer(11)
	require.True(t, o.ManifestPeerGone(11))
	require.Equal(t, uint64(1), o.ManifestQueueStats()["manifest_dead_peer_drops"])

	o.AcknowledgeManifest(<-o.manifestMessages)
	require.False(t, o.ManifestPeerGone(11))
	require.Equal(t, uint64(0), o.manifestQueuedBytes)
}
