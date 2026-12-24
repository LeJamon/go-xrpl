package peermanagement

import "github.com/LeJamon/go-xrpl/internal/peermanagement/message"

// addTxQueue reports whether hash was queued; when it was not, the caller must
// send the full transaction.
func (p *Peer) addTxQueue(hash [32]byte) bool {
	if hash == ([32]byte{}) {
		return false
	}
	p.txQueueMu.Lock()
	defer p.txQueueMu.Unlock()
	if _, exists := p.txQueue[hash]; exists {
		return true
	}
	if len(p.txQueue) >= MaxTxQueueSize {
		if err := p.sendTxQueueLocked(); err != nil {
			return false
		}
	}
	if p.txQueue == nil {
		p.txQueue = make(map[[32]byte]struct{})
	}
	p.txQueue[hash] = struct{}{}
	return true
}

func (p *Peer) removeTxQueue(hash [32]byte) {
	p.txQueueMu.Lock()
	delete(p.txQueue, hash)
	p.txQueueMu.Unlock()
}

func (p *Peer) hasTxQueue() bool {
	p.txQueueMu.Lock()
	defer p.txQueueMu.Unlock()
	return len(p.txQueue) > 0
}

// sendTxQueue announces every queued hash in one frame and keeps them when the
// frame is refused.
func (p *Peer) sendTxQueue() error {
	p.txQueueMu.Lock()
	defer p.txQueueMu.Unlock()
	return p.sendTxQueueLocked()
}

func (p *Peer) sendTxQueueLocked() error {
	if len(p.txQueue) == 0 {
		return nil
	}
	hashes := make([][]byte, 0, len(p.txQueue))
	for hash := range p.txQueue {
		hashes = append(hashes, hash[:])
	}
	frame, err := message.EncodeFrame(&message.HaveTransactions{Hashes: hashes})
	if err != nil {
		return err
	}
	if err := p.Send(frame); err != nil {
		return err
	}
	p.txQueue = nil
	return nil
}
