package peermanagement

const (
	manifestQueueMaxMessages = 10_000
	manifestQueueMaxBytes    = uint64(1) << 30
	manifestQueueMaxPerPeer  = 100
)

// enqueueManifest applies the count, byte, and per-peer bounds before putting
// a manifest on the worker-facing channel. It is intentionally non-blocking:
// a peer that outruns verification is charged and its tail is dropped rather
// than holding a read loop or starving unrelated overlay traffic.
func (o *Overlay) enqueueManifest(msg *InboundMessage) bool {
	if o == nil || msg == nil || o.manifestMessages == nil {
		return false
	}
	bytes := msg.WireSize
	if bytes == 0 {
		bytes = uint64(len(msg.Payload))
	}

	o.manifestQueueMu.Lock()
	defer o.manifestQueueMu.Unlock()

	if o.manifestByPeer == nil {
		o.manifestByPeer = make(map[PeerID]int)
	}
	if o.manifestDeadPeers == nil {
		o.manifestDeadPeers = make(map[PeerID]int)
	}
	if o.manifestByPeer[msg.PeerID] >= manifestQueueMaxPerPeer {
		o.manifestPerPeerCapHits++
		return false
	}
	if len(o.manifestMessages) >= manifestQueueMaxMessages ||
		bytes > manifestQueueMaxBytes ||
		o.manifestQueuedBytes > manifestQueueMaxBytes-bytes {
		o.manifestOverflowDrops++
		return false
	}
	select {
	case o.manifestMessages <- msg:
		o.manifestByPeer[msg.PeerID]++
		o.manifestQueuedBytes += bytes
		if depth := uint64(len(o.manifestMessages)); depth > o.manifestQueueHighWater {
			o.manifestQueueHighWater = depth
		}
		return true
	default:
		o.manifestOverflowDrops++
		return false
	}
}

// AcknowledgeManifest releases the queue accounting for a message consumed by
// the manifest worker. It is safe for callers that receive directly from the
// public channel in tests or during shutdown.
func (o *Overlay) AcknowledgeManifest(msg *InboundMessage) {
	if o == nil || msg == nil {
		return
	}
	bytes := msg.WireSize
	if bytes == 0 {
		bytes = uint64(len(msg.Payload))
	}
	o.manifestQueueMu.Lock()
	defer o.manifestQueueMu.Unlock()
	if dead := o.manifestDeadPeers[msg.PeerID]; dead > 0 {
		if dead == 1 {
			delete(o.manifestDeadPeers, msg.PeerID)
		} else {
			o.manifestDeadPeers[msg.PeerID] = dead - 1
		}
	} else if queued := o.manifestByPeer[msg.PeerID]; queued > 0 {
		if queued == 1 {
			delete(o.manifestByPeer, msg.PeerID)
		} else {
			o.manifestByPeer[msg.PeerID] = queued - 1
		}
	}
	if bytes >= o.manifestQueuedBytes {
		o.manifestQueuedBytes = 0
	} else {
		o.manifestQueuedBytes -= bytes
	}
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
	o.manifestDeadPeerDrops += uint64(queued)
}

// ManifestPeerGone reports whether a queued message belongs to a peer that
// disconnected before the message reached the verification worker.
func (o *Overlay) ManifestPeerGone(peerID PeerID) bool {
	o.manifestQueueMu.Lock()
	defer o.manifestQueueMu.Unlock()
	return o.manifestDeadPeers[peerID] > 0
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
