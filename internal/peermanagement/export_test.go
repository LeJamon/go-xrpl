package peermanagement

import "time"

func (p *Peer) SetTracking(t PeerTracking) { p.setTracking(t) }

func NewPublicKeyTokenFromBytes(key []byte) *PublicKeyToken {
	token, err := NewPublicKeyToken(key)
	if err != nil {
		panic(err)
	}
	return token
}

func (p *Peer) setTracking(t PeerTracking) {
	p.tracking.Store(int32(t))
}

func (p *Peer) setProtocolVersion(v string) {
	p.mu.Lock()
	p.protocolVersion = v
	p.mu.Unlock()
}

func (p *Peer) staleInFlightPing(now time.Time, threshold time.Duration) (seq uint32, age time.Duration, ok bool) {
	seq, age, ok, _ = p.pingTimeoutStatus(now, threshold)
	return
}

func (p *Peer) txQueueLen() int {
	p.txQueueMu.Lock()
	defer p.txQueueMu.Unlock()
	return len(p.txQueue)
}

func (b *outboundBudget) snapshot() (retained, general int64) {
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.retainedBytes, b.generalBytes
}

func (g *bootstrapGovernor) activeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.active)
}

func (o *Overlay) releaseMessageSources(suppressionHash [32]byte) []PeerID {
	return o.messageSources(suppressionHash, true)
}

// admitInboundEndpoint reports whether a new inbound connection from addr is
// admitted, releasing the endpoint usage immediately.
func (o *Overlay) admitInboundEndpoint(addr string) bool {
	consumer, admitted := o.acquireInboundUsage(addr)
	if consumer != nil {
		consumer.Release()
	}
	return admitted
}

func admitAll() bool { return true }

func (o *Overlay) addPeer(peer *Peer) error {
	return o.addPeerWithUsage(peer, nil)
}
