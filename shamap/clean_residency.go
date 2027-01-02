package shamap

import (
	"container/list"
	"sync"
	"unsafe"
)

// CleanResidencyStats describes the retained, decoded records owned by a
// CleanResidency. Materialized nodes returned to a walk are operation-owned
// and are not included in UsedBytes or Nodes.
type CleanResidencyStats struct {
	Foreground       CleanResidencyClassStats
	Peer             CleanResidencyClassStats
	Limit            uint64
	UsedBytes        uint64
	Nodes            uint64
	Hits             uint64
	Misses           uint64
	Evictions        uint64
	AdmissionDenials uint64
}

// CleanResidencyClassStats reports one bounded access class. ReservationDenials
// counts failed budget attempts, including attempts recovered by eviction.
type CleanResidencyClassStats struct {
	Limit, UsedBytes, Nodes                        uint64
	Lookups, Hits, Admissions, Bypasses, Evictions uint64
	AdmissionDenials, ReservationDenials           uint64
}

type cleanResidencyCounters struct {
	lookups, hits, admissions, bypasses, evictions uint64
	admissionDenials, reservationDenials           uint64
}

type cleanResidencySegment struct {
	limit, used     uint64
	pinnedBytes     uint64
	items           map[[32]byte]*list.Element
	order           list.List
	structuralSlots uint64
	counters        cleanResidencyCounters
}

type cleanResidencyEntry struct {
	hash         [32]byte
	body         prefixNodeBody
	payloadBytes uint64
	segment      *cleanResidencySegment
	pins         uint32
}

// The charge includes the entry, its list element, and a conservative amount
// for map/list bookkeeping. It remains reserved while the cache retains any
// entries: Go maps and lists retain bucket/high-water capacity after
// individual entries are evicted, so releasing it per eviction would
// under-account memory. An empty cache discards those structures.
const cleanResidencyFixedBytes = uint64(unsafe.Sizeof(cleanResidencyEntry{})) +
	uint64(unsafe.Sizeof(list.Element{})) + 128

// Large leaf payloads are copied outside the cache mutex. Inner records are
// fixed-size and remain cheap to materialize while the mutex is held.
const cleanResidencyCopyOutsideLockThreshold = 64 << 10

// CleanResidency bounds immutable records decoded from a Family. Records are
// keyed by their content hash and never contain child pointers, so evicting a
// record cannot invalidate a node currently used by a SHAMap walk. A cache
// admission failure only disables reuse for that node; it never blocks or
// changes map correctness.
type CleanResidency struct {
	generationGate sync.RWMutex
	generation     uint64
	mu             sync.Mutex
	limit          uint64
	budget         CacheMemoryBudget
	segments       [2]cleanResidencySegment
	closed         bool
}

// lookupStateItem follows a fully resident account-state path without
// materializing intermediate nodes. A cold or peer record falls back to
// the normal walker, which handles store reads and promotion.
// A successful lookup may return nil when a branch is empty or the leaf
// belongs to a different key.
func (c *CleanResidency) lookupStateItem(hash, key [32]byte) (*Item, bool) {
	c.generationGate.RLock()
	defer c.generationGate.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	segment := &c.segments[ReadForeground]
	var path [maxDepth]*list.Element
	var match bool
	for i := range path {
		depth := i + 1
		element := segment.items[hash]
		if element == nil {
			return nil, false
		}
		path[i] = element
		entry := element.Value.(*cleanResidencyEntry)
		body := entry.body
		switch body.kind {
		case storedInner:
			if depth == maxDepth || len(body.payload) != BranchFactor*32 {
				return nil, false
			}
			offset := 32 * getBranchAtDepth(key, depth)
			hash = [32]byte(body.payload[offset : offset+32])
			if !isZeroHash(hash) {
				continue
			}
		case storedAccountState:
			match = body.key == key
		default:
			return nil, false
		}
		// A partial path is retried by the walker. Only count and touch it once.
		for _, p := range path[:depth] {
			segment.order.MoveToFront(p)
		}
		segment.counters.lookups += uint64(depth)
		segment.counters.hits += uint64(depth)
		if !match {
			return nil, true
		}
		if cleanResidencyLargeLeaf(body) {
			c.borrowLocked(entry)
			c.mu.Unlock()
			item := NewItem(body.key, body.payload)
			c.mu.Lock()
			c.releaseBorrowLocked(entry)
			return item, true
		}
		return NewItem(body.key, body.payload), true
	}
	return nil, false
}

// NewCleanResidency creates a bounded clean-node record cache. A zero limit
// creates a disabled cache, which is useful when a Family exposes the optional
// provider but has no cache allowance. The optional budget is charged only for
// retained records and conservative cache structure, and is never waited on.
// One eighth of the limit is reserved for peer records; peer activity never
// evicts or changes the recency of foreground records.
func NewCleanResidency(limit uint64, budget CacheMemoryBudget) *CleanResidency {
	c := &CleanResidency{generation: 1, limit: limit, budget: budget}
	peerLimit := limit / 8
	if peerLimit < cleanResidencyFixedBytes {
		peerLimit = 0
	}
	c.segments[ReadForeground].limit = limit - peerLimit
	c.segments[ReadPeer].limit = peerLimit
	for i := range c.segments {
		c.segments[i].items = make(map[[32]byte]*list.Element)
	}
	return c
}

// BeginMutation invalidates all retained records and blocks cache operations
// until the returned function is called. A read that is already fetching from
// the Family may finish, but its earlier generation cannot reinsert a retired
// record after the mutation starts.
func (c *CleanResidency) BeginMutation() func() {
	if c == nil {
		return func() {}
	}
	c.generationGate.Lock()
	c.mu.Lock()
	if !c.closed {
		c.clearAllLocked(true)
		c.generation++
		if c.generation == 0 {
			c.generation = 1
		}
	}
	c.mu.Unlock()
	return c.generationGate.Unlock
}

func (c *CleanResidency) beginRead() uint64 {
	if c == nil {
		return 0
	}
	c.generationGate.RLock()
	generation := c.generation
	c.generationGate.RUnlock()
	return generation
}

func cleanResidencyPayloadBytes(body prefixNodeBody) (uint64, bool) {
	payload := uint64(len(body.payload))
	if payload > ^uint64(0)-cleanResidencyFixedBytes {
		return 0, false
	}
	return payload, true
}

func cleanResidencyExceeds(limit, used, additional uint64) bool {
	return additional > limit || used > limit-additional
}

func cleanResidencyLargeLeaf(body prefixNodeBody) bool {
	return body.kind != storedInner && len(body.payload) >= cleanResidencyCopyOutsideLockThreshold
}

func (c *CleanResidency) borrowLocked(entry *cleanResidencyEntry) {
	if entry.pins == 0 {
		entry.segment.pinnedBytes += entry.payloadBytes
	}
	entry.pins++
}

func (c *CleanResidency) releaseBorrowLocked(entry *cleanResidencyEntry) {
	if entry.pins == 0 {
		panic("shamap: clean residency borrow underflow")
	}
	entry.pins--
	if entry.pins == 0 {
		segment := entry.segment
		segment.pinnedBytes -= entry.payloadBytes
		if element, ok := segment.items[entry.hash]; !ok || element.Value.(*cleanResidencyEntry) != entry {
			c.releaseEntryPayloadLocked(entry)
		}
	}
}

func (c *CleanResidency) lookupForPolicy(hash [32]byte, policy ReadPolicy) (mapNode, bool) {
	node, hit, _ := c.lookupForPolicyBounded(hash, policy, -1)
	return node, hit
}

// lookupForPolicyBounded materializes a retained record only after proving
// that its wire payload fits the caller's remaining node-byte allowance. The
// third result distinguishes a cache miss from a matching record that cannot
// be admitted to the reply. A negative limit preserves unbounded local reads.
func (c *CleanResidency) lookupForPolicyBounded(hash [32]byte, policy ReadPolicy, maxWireBytes int) (mapNode, bool, bool) {
	if c == nil {
		return nil, false, false
	}
	c.generationGate.RLock()
	defer c.generationGate.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := &c.segments[policy].counters
	stats.lookups++
	if c.closed {
		return nil, false, false
	}
	for _, class := range []ReadPolicy{ReadForeground, ReadPeer} {
		segment := &c.segments[class]
		element, ok := segment.items[hash]
		if !ok {
			continue
		}
		entry := element.Value.(*cleanResidencyEntry)
		if maxWireBytes >= 0 {
			wireBytes, err := wireSizeForPrefixBody(entry.body)
			if err != nil {
				return nil, false, false
			}
			if maxWireBytes < wireNodeIDSize || wireBytes > maxWireBytes-wireNodeIDSize {
				return nil, false, true
			}
		}
		large := cleanResidencyLargeLeaf(entry.body)
		if large {
			c.borrowLocked(entry)
			c.mu.Unlock()
		}
		var node mapNode
		var err error
		if maxWireBytes >= 0 && policy == ReadPeer && entry.body.kind != storedInner && !isZeroHash(entry.hash) {
			node, err = entry.materializeWireLeaf()
		} else {
			node, err = entry.materialize()
		}
		if large {
			c.mu.Lock()
			c.releaseBorrowLocked(entry)
		}
		if err != nil {
			return nil, false, false
		}
		stats.hits++
		if large && segment.items[hash] != element {
			return node, true, false
		}
		if class == policy {
			segment.order.MoveToFront(element)
		} else if policy == ReadForeground {
			if c.insertLocked(&c.segments[ReadForeground], hash, entry.body, false) {
				c.removeLocked(segment, element, false)
			}
		}
		return node, true, false
	}
	return nil, false, false
}

func (entry *cleanResidencyEntry) materialize() (mapNode, error) {
	return materializePrefixNodeWithHash(entry.body, &entry.hash)
}

func (entry *cleanResidencyEntry) materializeWireLeaf() (*wireLeaf, error) {
	kind, key, err := entry.body.leafIdentity(&entry.hash)
	if err != nil {
		return nil, err
	}
	size := len(entry.body.payload)
	if size < 12 {
		return nil, errItemTooSmall
	}
	if size > MaxItemBytes {
		return nil, errItemTooLarge
	}
	wire := encodeWireLeaf(kind, key, entry.body.payload)
	return &wireLeaf{
		leafNode: leafNode{
			baseNode: baseNode{hash: entry.hash},
			kind:     kind,
			item:     &Item{key: key, data: wire[:size:size]},
		},
		wire: wire,
	}, nil
}

func (c *CleanResidency) insertForPolicy(generation uint64, hash [32]byte, body prefixNodeBody, policy ReadPolicy) {
	if c == nil {
		return
	}
	c.generationGate.RLock()
	defer c.generationGate.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	segment := &c.segments[policy]
	if c.closed || generation != 0 && generation != c.generation {
		segment.counters.admissionDenials++
		return
	}
	// A concurrent foreground admission already provides peer reuse.
	if policy == ReadPeer {
		if _, exists := c.segments[ReadForeground].items[hash]; exists {
			segment.counters.bypasses++
			return
		}
	}
	if c.insertLocked(segment, hash, body, true) && policy == ReadForeground {
		peer := &c.segments[ReadPeer]
		if element, exists := peer.items[hash]; exists {
			c.removeLocked(peer, element, false)
		}
	}
}

func (c *CleanResidency) insertLocked(segment *cleanResidencySegment, hash [32]byte, body prefixNodeBody, evict bool) bool {
	if _, exists := segment.items[hash]; exists {
		return true
	}
	payload, ok := cleanResidencyPayloadBytes(body)
	if !ok || segment.limit == 0 || payload > segment.limit || cleanResidencyFixedBytes > segment.limit-payload {
		segment.counters.bypasses++
		return false
	}
	// Evicting other records cannot reclaim a payload still in use.
	if segment.pinnedBytes > segment.limit-payload-cleanResidencyFixedBytes {
		segment.counters.admissionDenials++
		return false
	}
	for {
		structural := uint64(0)
		if uint64(len(segment.items)) >= segment.structuralSlots {
			structural = cleanResidencyFixedBytes
		}
		additional := payload + structural
		if cleanResidencyExceeds(segment.limit, segment.used, additional) {
			if evict && c.evictOldestLocked(segment) {
				continue
			}
			segment.counters.admissionDenials++
			return false
		}
		if c.budget != nil && !c.budget.TryReserve(additional) {
			segment.counters.reservationDenials++
			if evict && c.evictOldestLocked(segment) {
				continue
			}
			segment.counters.admissionDenials++
			return false
		}
		// A non-evicting insertion is cache-internal promotion and can share
		// the immutable retained payload.
		storedPayload := body.payload
		if evict {
			storedPayload = make([]byte, len(body.payload))
			copy(storedPayload, body.payload)
		}
		entry := &cleanResidencyEntry{
			hash:         hash,
			body:         prefixNodeBody{kind: body.kind, payload: storedPayload, key: body.key},
			payloadBytes: payload,
			segment:      segment,
		}
		segment.items[hash] = segment.order.PushFront(entry)
		if structural != 0 {
			segment.structuralSlots++
		}
		segment.used += additional
		segment.counters.admissions++
		return true
	}
}

func (c *CleanResidency) evictOldestLocked(segment *cleanResidencySegment) bool {
	oldest := segment.order.Back()
	if oldest == nil {
		return false
	}
	c.removeLocked(segment, oldest, true)
	return true
}

func (c *CleanResidency) removeLocked(segment *cleanResidencySegment, element *list.Element, eviction bool) {
	entry := element.Value.(*cleanResidencyEntry)
	delete(segment.items, entry.hash)
	segment.order.Remove(element)
	if entry.pins == 0 {
		c.releaseEntryPayloadLocked(entry)
	}
	if eviction {
		segment.counters.evictions++
	}
	if len(segment.items) == 0 {
		c.clearLocked(segment, true)
	}
}

func (c *CleanResidency) releaseEntryPayloadLocked(entry *cleanResidencyEntry) {
	if entry.pins != 0 {
		panic("shamap: releasing borrowed clean residency payload")
	}
	segment := entry.segment
	segment.used -= entry.payloadBytes
	if c.budget != nil && entry.payloadBytes != 0 {
		c.budget.Release(entry.payloadBytes)
	}
}

func (c *CleanResidency) clearLocked(segment *cleanResidencySegment, reopen bool) {
	releasable := segment.used - segment.pinnedBytes
	segment.used = segment.pinnedBytes
	if c.budget != nil && releasable != 0 {
		c.budget.Release(releasable)
	}
	segment.structuralSlots = 0
	segment.order.Init()
	if reopen {
		segment.items = make(map[[32]byte]*list.Element)
	} else {
		segment.items = nil
	}
}

func (c *CleanResidency) clearAllLocked(reopen bool) {
	for i := range c.segments {
		c.clearLocked(&c.segments[i], reopen)
	}
}

// Stats returns retained bytes and cumulative activity by access class.
func (c *CleanResidency) Stats() CleanResidencyStats {
	if c == nil {
		return CleanResidencyStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := CleanResidencyStats{Limit: c.limit}
	classes := []*CleanResidencyClassStats{&stats.Foreground, &stats.Peer}
	for i, class := range classes {
		segment := &c.segments[i]
		counters := &segment.counters
		*class = CleanResidencyClassStats{
			Limit: segment.limit, UsedBytes: segment.used, Nodes: uint64(len(segment.items)),
			Lookups: counters.lookups, Hits: counters.hits,
			Admissions: counters.admissions, Bypasses: counters.bypasses,
			Evictions: counters.evictions, AdmissionDenials: counters.admissionDenials,
			ReservationDenials: counters.reservationDenials,
		}
		stats.UsedBytes += class.UsedBytes
		stats.Nodes += class.Nodes
		stats.Hits += class.Hits
		stats.Misses += class.Lookups - class.Hits
		stats.Evictions += class.Evictions
		stats.AdmissionDenials += class.AdmissionDenials
	}
	return stats
}

// Close retires all records. A copy in progress releases its payload charge
// when the last reader finishes.
func (c *CleanResidency) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.clearAllLocked(false)
	c.closed = true
}
