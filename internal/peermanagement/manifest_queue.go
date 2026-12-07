package peermanagement

import "github.com/LeJamon/go-xrpl/internal/peermanagement/resource"

const (
	manifestQueueMaxMessages = 10_000
	manifestQueueMaxBytes    = uint64(1) << 30
	manifestQueueMaxPerPeer  = 100
)

func manifestQueueBytes(msg *InboundMessage) uint64 {
	if msg.ManifestFrame != nil {
		return uint64(msg.ManifestFrame.Header().UncompressedSize)
	}
	return uint64(len(msg.Payload))
}

func (o *Overlay) enqueueManifest(msg *InboundMessage) bool {
	if o == nil || msg == nil || o.manifestMessages == nil {
		return false
	}
	bytes := manifestQueueBytes(msg)

	o.manifestQueueMu.Lock()

	if o.manifestByPeer == nil {
		o.manifestByPeer = make(map[PeerID]int)
	}
	if o.manifestByPeer[msg.PeerID] >= manifestQueueMaxPerPeer {
		o.manifestPerPeerCapHits++
		o.manifestQueueMu.Unlock()
		msg.ChargePeer(resource.FeeHeavyBurdenPeer(), "manifest intake per-peer cap")
		return false
	}
	defer o.manifestQueueMu.Unlock()
	if o.manifestQueued >= manifestQueueMaxMessages ||
		bytes > manifestQueueMaxBytes ||
		o.manifestQueuedBytes > manifestQueueMaxBytes-bytes {
		o.manifestOverflowDrops++
		return false
	}
	select {
	case o.manifestMessages <- msg:
		o.manifestByPeer[msg.PeerID]++
		o.manifestQueuedBytes += bytes
		o.manifestQueued++
		o.manifestQueueHighWater = max(o.manifestQueueHighWater, uint64(o.manifestQueued))
		return true
	default:
		o.manifestOverflowDrops++
		return false
	}
}

// DequeueManifest releases the queue slot and reports whether the sender is still live.
func (o *Overlay) DequeueManifest(msg *InboundMessage) bool {
	o.manifestQueueMu.Lock()
	defer o.manifestQueueMu.Unlock()
	dead := o.manifestDeadPeers[msg.PeerID]
	if dead > 0 {
		if dead == 1 {
			delete(o.manifestDeadPeers, msg.PeerID)
		} else {
			o.manifestDeadPeers[msg.PeerID] = dead - 1
		}
		o.manifestDeadPeerDrops++
	} else if queued := o.manifestByPeer[msg.PeerID]; queued > 0 {
		if queued == 1 {
			delete(o.manifestByPeer, msg.PeerID)
		} else {
			o.manifestByPeer[msg.PeerID] = queued - 1
		}
	} else {
		return true
	}
	o.manifestQueued--
	o.manifestQueuedBytes -= manifestQueueBytes(msg)
	return dead == 0
}

// ReleaseManifestPeer marks queued messages from a disconnected peer so the
// worker can discard them without resurrecting a dead peer's state.
func (o *Overlay) ReleaseManifestPeer(peerID PeerID) {
	o.manifestQueueMu.Lock()
	defer o.manifestQueueMu.Unlock()
	queued := o.manifestByPeer[peerID]
	delete(o.manifestByPeer, peerID)
	if queued == 0 {
		return
	}
	if o.manifestDeadPeers == nil {
		o.manifestDeadPeers = make(map[PeerID]int)
	}
	o.manifestDeadPeers[peerID] += queued
}

// ManifestQueueStats returns the counters exposed by the administrative print
// surface. The returned map is independent of queue state.
func (o *Overlay) ManifestQueueStats() map[string]any {
	if o == nil {
		return nil
	}
	o.manifestQueueMu.Lock()
	defer o.manifestQueueMu.Unlock()
	return map[string]any{
		"manifest_queue_peak_size":   o.manifestQueueHighWater,
		"manifest_overflow_drops":    o.manifestOverflowDrops,
		"manifest_dead_peer_drops":   o.manifestDeadPeerDrops,
		"manifest_per_peer_cap_hits": o.manifestPerPeerCapHits,
	}
}
