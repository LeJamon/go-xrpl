package service

import (
	"sync"
	"time"
)

const (
	processedTxTarget = 65_536
	processedTxMaxAge = 30 * time.Minute
)

type processedTransaction struct {
	blob      []byte
	lastUse   time.Time
	validated bool
}

// A validated entry stays without its blob: a resubmission must not revive it.
type processedTransactions struct {
	mu      sync.Mutex
	entries map[[32]byte]processedTransaction
}

func (p *processedTransactions) add(hash [32]byte, blob []byte, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = make(map[[32]byte]processedTransaction)
	}
	entry := p.entries[hash]
	entry.lastUse = now
	if !entry.validated {
		entry.blob = blob
	}
	p.entries[hash] = entry
}

func (p *processedTransactions) get(hash [32]byte, now time.Time) ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[hash]
	if !ok {
		return nil, false
	}
	entry.lastUse = now
	p.entries[hash] = entry
	return entry.blob, !entry.validated
}

func (p *processedTransactions) markValidated(hash [32]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.entries[hash]; ok {
		p.entries[hash] = processedTransaction{lastUse: entry.lastUse, validated: true}
	}
}

// The age limit shrinks with the excess over the target size.
func (p *processedTransactions) sweep(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maxAge := processedTxMaxAge
	if size := len(p.entries); size > processedTxTarget {
		maxAge = max(maxAge*processedTxTarget/time.Duration(size), time.Second)
	}
	for hash, entry := range p.entries {
		if now.Sub(entry.lastUse) >= maxAge {
			delete(p.entries, hash)
		}
	}
}
