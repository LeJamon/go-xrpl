package peermanagement

import (
	"sync"
	"time"
)

const (
	txSetRequestTimeout = 30 * time.Second
	maxTxSetReplies     = 4
)

type txSetRequests struct {
	mu      sync.Mutex
	pending map[[32]byte]txSetReplies
}

type txSetReplies struct {
	count   int
	expires time.Time
}

func (p *Peer) sendTxSetRequest(hash [32]byte, frame []byte) error {
	r := &p.txSetRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := p.SendPriority(frame); err != nil {
		return err
	}
	now := time.Now()
	if r.pending == nil {
		r.pending = make(map[[32]byte]txSetReplies)
	}
	// A new request also renews replies up to one timeout late.
	for h, replies := range r.pending {
		if now.Sub(replies.expires) > txSetRequestTimeout {
			delete(r.pending, h)
		}
	}
	r.pending[hash] = txSetReplies{
		count:   min(r.pending[hash].count+1, maxTxSetReplies),
		expires: now.Add(txSetRequestTimeout),
	}
	return nil
}

// BroadcastTxSetRequest records a reply only for peers that accepted the request.
func (o *Overlay) BroadcastTxSetRequest(hash [32]byte, excluded map[PeerID]bool, frame []byte) error {
	return o.sendExceptSet(excluded, func(peer *Peer) error {
		return peer.sendTxSetRequest(hash, frame)
	})
}

// SendTxSetRequest asks one peer for missing nodes of a transaction set.
func (o *Overlay) SendTxSetRequest(peerID PeerID, hash [32]byte, frame []byte) error {
	peer, ok := o.getPeer(peerID)
	if !ok {
		return ErrPeerNotFound
	}
	return peer.sendTxSetRequest(hash, frame)
}

// TakeTxSetRequest consumes one reply and reports whether it arrived on time.
func (o *Overlay) TakeTxSetRequest(peerID PeerID, hash [32]byte) bool {
	peer, ok := o.getPeer(peerID)
	if !ok {
		return false
	}
	r := &peer.txSetRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	replies, ok := r.pending[hash]
	if !ok {
		return false
	}
	replies.count--
	if replies.count == 0 {
		delete(r.pending, hash)
	} else {
		r.pending[hash] = replies
	}
	return !time.Now().After(replies.expires)
}
