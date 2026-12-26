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
	c.storeLocked(address, hops, now)
}

// markSent suppresses a handout if the peer already knows an equally short or shorter route.
func (c *livecache) markSent(address string, hops uint32, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if known, exists := c.entries[address]; exists && !known.expired(now) && known.hops <= hops {
		return false
	}
	c.storeLocked(address, hops, now)
	return true
}

func (c *livecache) storeLocked(address string, hops uint32, now time.Time) {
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

func (c *livecache) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for address, e := range c.entries {
		if e.expired(now) {
			delete(c.entries, address)
		}
	}
}
