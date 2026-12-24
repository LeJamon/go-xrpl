package peermanagement

import (
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// livecacheTTL is how long an announced address may be passed on.
const livecacheTTL = 30 * time.Second

type liveEndpoint struct {
	hops  uint32
	heard time.Time
}

func (e liveEndpoint) expired(now time.Time) bool {
	return now.Sub(e.heard) >= livecacheTTL
}

// livecache holds recently announced addresses; its zero value is ready to use.
type livecache struct {
	mu      sync.Mutex
	entries map[string]liveEndpoint
}

// insert records address; a mention from farther away does not extend its life.
func (c *livecache) insert(address string, hops uint32, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if known, exists := c.entries[address]; exists && !known.expired(now) && hops > known.hops {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]liveEndpoint)
	}
	c.entries[address] = liveEndpoint{hops: hops, heard: now}
}

func (c *livecache) endpoints(now time.Time) []message.Endpointv2 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]message.Endpointv2, 0, len(c.entries))
	for address, e := range c.entries {
		if !e.expired(now) {
			out = append(out, message.Endpointv2{Endpoint: address, Hops: e.hops})
		}
	}
	return out
}

// heard reports whether address is known at hops or closer.
func (c *livecache) heard(address string, hops uint32, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, exists := c.entries[address]
	return exists && !e.expired(now) && e.hops <= hops
}

func (c *livecache) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for address, e := range c.entries {
		if e.expired(now) {
			delete(c.entries, address)
		}
	}
}
