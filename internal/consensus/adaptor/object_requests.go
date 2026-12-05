package adaptor

import (
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

type objectRequest struct {
	kind message.ObjectType
	hash [32]byte
}
type pendingObjectReply struct {
	count           uint32
	expires, forget time.Time
}
type peerObjectRequests struct {
	mu        sync.Mutex
	peers     map[uint64]map[objectRequest]pendingObjectReply
	nextSweep time.Time
}
type objectAnswer uint8

const (
	objectUnrequested objectAnswer = iota
	objectAwaited
	objectLate
)

func (r *peerObjectRequests) send(peer uint64, kind message.ObjectType, hashes [][32]byte, send func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := send(); err != nil {
		return err
	}
	r.record(peer, kind, hashes, time.Now())
	return nil
}

// record runs under mu after the request enters the outbound queue.
func (r *peerObjectRequests) record(peer uint64, kind message.ObjectType, hashes [][32]byte, now time.Time) {
	if !now.Before(r.nextSweep) {
		for id, entries := range r.peers {
			for key, req := range entries {
				if now.After(req.forget) {
					delete(entries, key)
				}
			}
			if len(entries) == 0 {
				delete(r.peers, id)
			}
		}
		r.nextSweep = now.Add(30 * time.Second)
	}
	if r.peers == nil {
		r.peers = make(map[uint64]map[objectRequest]pendingObjectReply)
	}
	entries := r.peers[peer]
	if entries == nil {
		entries = make(map[objectRequest]pendingObjectReply)
		r.peers[peer] = entries
	}
	timeout := 30 * time.Second
	if kind == message.ObjectTypeFetchPack {
		timeout = time.Minute
	}
	for _, hash := range hashes {
		key := objectRequest{kind, hash}
		req := entries[key]
		if now.After(req.forget) {
			req.count = 0
		}
		req.count++
		req.expires = now.Add(timeout)
		req.forget = req.expires.Add(timeout)
		entries[key] = req
	}
}
func (r *peerObjectRequests) take(peer uint64, kind message.ObjectType, hash []byte, now time.Time) objectAnswer {
	if len(hash) != 32 {
		return objectUnrequested
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := r.peers[peer]
	key := objectRequest{kind, [32]byte(hash)}
	req, ok := entries[key]
	if !ok {
		return objectUnrequested
	}
	if req.count == 1 || now.After(req.forget) {
		delete(entries, key)
	} else {
		req.count--
		entries[key] = req
	}
	if len(entries) == 0 {
		delete(r.peers, peer)
	}
	if now.After(req.forget) {
		return objectUnrequested
	}
	if now.After(req.expires) {
		return objectLate
	}
	return objectAwaited
}
func (r *peerObjectRequests) disconnect(peer uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.peers, peer)
}
