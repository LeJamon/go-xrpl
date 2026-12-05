package adaptor

import (
	"bytes"
	"fmt"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
)

const (
	// fetchPackCacheTargetSize is the soft target for the fetch-pack node
	// cache.
	fetchPackCacheTargetSize = 65536
	fetchPackCacheMaxBytes   = int64(message.MaxMessageSize)
	fetchPackCacheMaxNode    = 2 << 20
	maxByHashReplyObjects    = 16
	// fetchPackCacheTTL bounds how long an inbound fetch-pack node lingers
	// while the cache is within its target size.
	fetchPackCacheTTL = 45 * time.Second
)

// fetchPackCache holds inbound fetch-pack SHAMap nodes keyed by node hash,
// briefly, so a stalled acquisition can complete locally via
// inbound.Ledger.CheckLocal. New nodes are always stored; the router sweeps on
// its maintenance tick, ageing entries out at the full TTL while the cache is
// within targetSize and proportionally faster once it grows past it, so a flood
// of cheap nodes shrinks the eviction window rather than locking newcomers out.
type fetchPackCache struct {
	mu         sync.Mutex
	nodes      map[[32]byte]fetchPackEntry
	targetSize int
	maxEntries int
	bytes      int64
	maxBytes   int64
	maxNode    int
	ttl        time.Duration
	sequence   uint64
	order      []fetchPackOrderEntry
	orderHead  int
}

type fetchPackEntry struct {
	data     []byte
	at       time.Time
	sequence uint64
}

type fetchPackOrderEntry struct {
	hash     [32]byte
	sequence uint64
}

func newFetchPackCache() *fetchPackCache {
	return &fetchPackCache{
		nodes:      make(map[[32]byte]fetchPackEntry),
		targetSize: fetchPackCacheTargetSize,
		maxEntries: fetchPackCacheTargetSize,
		maxBytes:   fetchPackCacheMaxBytes,
		maxNode:    fetchPackCacheMaxNode,
		ttl:        fetchPackCacheTTL,
	}
}

// add stores a node blob keyed by its hash, evicting the oldest entries when
// necessary to keep the cache within its byte budget.
func (c *fetchPackCache) add(hash [32]byte, data []byte, now time.Time) bool {
	if c == nil || c.maxEntries <= 0 || len(data) == 0 || len(data) > c.maxNode || int64(len(data)) > c.maxBytes {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if previous, ok := c.nodes[hash]; ok {
		delete(c.nodes, hash)
		c.bytes -= int64(len(previous.data))
	}
	for len(c.nodes) >= c.maxEntries || c.bytes+int64(len(data)) > c.maxBytes {
		if !c.evictOldestLocked() {
			return false
		}
	}
	c.sequence++
	c.nodes[hash] = fetchPackEntry{data: append([]byte(nil), data...), at: now, sequence: c.sequence}
	c.order = append(c.order, fetchPackOrderEntry{hash: hash, sequence: c.sequence})
	c.bytes += int64(len(data))
	c.compactOrderLocked()
	return true
}

func (c *fetchPackCache) evictOldestLocked() bool {
	for c.orderHead < len(c.order) {
		candidate := c.order[c.orderHead]
		c.orderHead++
		entry, ok := c.nodes[candidate.hash]
		if !ok || entry.sequence != candidate.sequence {
			continue
		}
		delete(c.nodes, candidate.hash)
		c.bytes -= int64(len(entry.data))
		c.compactOrderLocked()
		return true
	}
	c.compactOrderLocked()
	return false
}

func (c *fetchPackCache) compactOrderLocked() {
	if c.orderHead < len(c.order)/2 && len(c.order) <= 2*c.maxEntries {
		return
	}
	kept := c.order[:0]
	for i := c.orderHead; i < len(c.order); i++ {
		candidate := c.order[i]
		entry, ok := c.nodes[candidate.hash]
		if ok && entry.sequence == candidate.sequence {
			kept = append(kept, candidate)
		}
	}
	clear(c.order[len(kept):])
	c.order = kept
	c.orderHead = 0
}

// get returns the cached blob for hash when present and unexpired, consuming the
// entry on retrieval: a fetch-pack node is single-use, so it is removed once
// handed to an acquisition, mirroring rippled's getFetchPack (retrieve + del).
func (c *fetchPackCache) get(hash [32]byte, now time.Time) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.nodes[hash]
	if !ok {
		return nil, false
	}
	delete(c.nodes, hash)
	c.bytes -= int64(len(e.data))
	c.compactOrderLocked()
	if now.Sub(e.at) >= c.ttl {
		return nil, false
	}
	return e.data, true
}

// Size returns the number of cached fetch-pack nodes.
func (c *fetchPackCache) Size() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.nodes)
}

func (c *fetchPackCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

// FetchPackCacheSize returns the current inbound fetch-pack cache size.
func (r *Router) FetchPackCacheSize() uint32 {
	if r == nil {
		return 0
	}
	if r.catchupReplay == nil {
		return 0
	}
	return r.catchupReplay.fetchPackCacheSize()
}

func (c *catchupReplayCoordinator) fetchPackCacheSize() uint32 {
	if c == nil || c.fetchPacks == nil {
		return 0
	}
	return uint32(c.fetchPacks.Size())
}

// sweep drops entries at least as old as the effective max age for the current
// size: the full TTL while within the target, and a proportionally shorter
// window once over it. The age is computed once against the pre-sweep size so a
// single pass bounds an oversized cache.
func (c *fetchPackCache) sweep(now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	maxAge := c.effectiveMaxAge(len(c.nodes))
	for h, e := range c.nodes {
		if now.Sub(e.at) >= maxAge {
			c.bytes -= int64(len(e.data))
			delete(c.nodes, h)
		}
	}
	c.compactOrderLocked()
}

// effectiveMaxAge is how long an entry may linger before the next sweep drops
// it: the full TTL while size is within targetSize, otherwise the TTL scaled by
// targetSize/size and floored at one second. The further the cache grows past
// its target, the faster entries age out, mirroring rippled's TaggedCache sweep.
func (c *fetchPackCache) effectiveMaxAge(size int) time.Duration {
	if c.targetSize <= 0 || size <= c.targetSize {
		return c.ttl
	}
	age := time.Duration(int64(c.ttl) * int64(c.targetSize) / int64(size))
	return max(age, time.Second)
}

func (c *catchupReplayCoordinator) handleFetchPackReply(msg *peermanagement.InboundMessage) {
	if c.stoppedForShutdown() {
		return
	}
	if c.fetchPacks == nil {
		return
	}
	decoded, err := message.Decode(message.TypeGetObjects, msg.Payload)
	if err != nil {
		c.acquisition.IncPeerBadData(uint64(msg.PeerID), "fetch-pack-decode")
		return
	}
	gob, ok := decoded.(*message.GetObjectByHash)
	if !ok || gob.Query {
		return
	}
	switch gob.ObjType {
	case message.ObjectTypeFetchPack, message.ObjectTypeStateNode, message.ObjectTypeTransactionNode:
	default:
		return
	}

	peer := uint64(msg.PeerID)
	now := time.Now()
	pack := gob.ObjType == message.ObjectTypeFetchPack
	limit := maxByHashReplyObjects
	if pack {
		limit = fetchPackMaxObjects + fetchPackStateMaxNodes + fetchPackTxMaxNodes
	}
	replyBytes := int(msg.WireSize)
	if replyBytes == 0 {
		replyBytes = len(msg.Payload)
	}
	replyBytes += message.HeaderSizeUncompressed
	usedBytes := 0
	defer func() {
		if excess := replyBytes - usedBytes - (1 << 20); excess > 0 {
			msg.SelectPeerCharge(resource.NewCharge((excess+4095)/4096, "reply size"), "unused get object bytes")
		}
	}()
	if len(gob.Objects) > limit {
		sizeFee := peermanagement.GetObjectByHashFee(limit, limit)
		msg.SelectPeerCharge(resource.NewCharge(sizeFee.Cost()+resource.FeeInvalidData().Cost(), "oversized get object"), "get object reply count")
		return
	}
	answer := objectAwaited
	if pack {
		answer = c.objectRequests.take(peer, gob.ObjType, gob.LedgerHash, now)
		if answer != objectAwaited {
			chargeObjectReply(msg, answer, len(gob.Objects))
		}
		if answer == objectUnrequested {
			return
		}
	}
	stored, unrequested := 0, 0
	late := false
	var seq uint32
	storeLedger := false
	for _, obj := range gob.Objects {
		if len(obj.Hash) != 32 {
			if !pack {
				unrequested++
			}
			continue
		}
		if pack && obj.LedgerSeq != 0 && obj.LedgerSeq != seq {
			seq = obj.LedgerSeq
			storeLedger = answer == objectAwaited && !c.haveLedgerSeq(seq)
		}
		if len(obj.Data) > fetchPackCacheMaxNode {
			continue
		}
		if pack {
			if seq == 0 {
				continue
			}
			usedBytes += len(obj.Data)
			if !storeLedger {
				continue
			}
		} else {
			status := c.objectRequests.take(peer, gob.ObjType, obj.Hash, now)
			if status == objectUnrequested {
				unrequested++
				continue
			}
			usedBytes += len(obj.Data)
			if status == objectLate {
				late = true
				continue
			}
		}
		hash := [32]byte(obj.Hash)
		if isLedgerHeaderObject(obj.Data) || !shamap.VerifyFetchPackNode(hash, obj.Data) {
			continue
		}
		if c.fetchPacks.add(hash, obj.Data, now) {
			stored++
		}
	}
	if pack && seq == 0 {
		msg.SelectPeerCharge(resource.FeeUselessData(), "fetch pack without ledger")
	}
	if late {
		chargeObjectReply(msg, objectLate, 0)
	} else if unrequested > 0 {
		chargeObjectReply(msg, objectUnrequested, unrequested)
	}
	if stored > 0 {
		c.tryCompleteFromFetchPack(c.fetchTracker.Active(), now)
	}
}

func chargeObjectReply(msg *peermanagement.InboundMessage, status objectAnswer, objects int) {
	fee := resource.FeeUselessData()
	if status == objectLate {
		msg.SelectPeerCharge(fee, "late get object reply")
		return
	}
	if dynamic := peermanagement.GetObjectByHashFee(objects, objects); dynamic.Cost() > fee.Cost() {
		fee = dynamic
	}
	msg.SelectPeerCharge(fee, "unrequested get object reply")
}

func (r *Router) handleFetchPackReply(msg *peermanagement.InboundMessage) {
	if r.catchupReplay != nil {
		r.catchupReplay.handleFetchPackReply(msg)
	}
}

// isLedgerHeaderObject reports whether a fetch-pack object is the pack's leading
// ledger-header object rather than a SHAMap tree node. The header carries the
// ledgerMaster hash prefix, not a SHAMap node prefix, so it never verifies as a
// node and is dropped without being charged as poison.
func isLedgerHeaderObject(data []byte) bool {
	prefix := protocol.HashPrefixLedgerMaster().Bytes()
	return len(data) >= len(prefix) && bytes.Equal(data[:len(prefix)], prefix)
}

// haveLedgerSeq reports whether a ledger at seq is already in our store, so a
// late fetch-pack for an already-acquired ledger is not cached.
func (c *catchupReplayCoordinator) haveLedgerSeq(seq uint32) bool {
	if seq == 0 {
		return false
	}
	svc := c.adaptor.LedgerService()
	if svc == nil {
		return false
	}
	return svc.HasCompleteLedger(seq)
}

// tryCompleteFromFetchPack runs CheckLocal against the fetch-pack cache for
// each given in-flight acquisition, finalizing any that complete. The caller
// passes the active snapshot it already holds so the set is consistent with the
// pack just cached.
func (c *catchupReplayCoordinator) tryCompleteFromFetchPack(active []*inbound.Ledger, now time.Time) {
	if c.fetchPacks == nil {
		return
	}
	fetch := func(hash [32]byte) ([]byte, bool) { return c.fetchPacks.get(hash, time.Now()) }
	workLane := c.currentAcquisitionWork()
	for _, il := range active {
		if workLane != nil {
			if !c.submitAcquisitionWork(il, acquisitionWorkEvent{kind: acquisitionWorkLocal, fetch: fetch}) {
				c.logger.Warn("fetch-pack completion deferred: acquisition worker saturated", "seq", il.Seq())
			}
			continue
		}
		if il.CheckLocal(fetch) && il.IsComplete() {
			c.completeInboundLedger(il)
		}
	}
}

// tryFetchPackEscalation attempts, at most once per acquisition, to recover a
// stalled legacy acquisition via a fetch-pack instead of reaping it. The
// requester must name a ledger it HAS whose PARENT is the ledger it wants, so
// we locate the child of the stalled ledger (the ledger at il.Seq()+1 whose
// ParentHash links back to it) and send its hash.
//
// Returns true when a request was sent and the acquisition's deadline was
// extended for the reply, so the caller leaves it in flight; false when no
// fetch-pack is possible — the common case for a forward tip acquisition whose
// child does not exist yet — or one was already tried, so the caller reaps it.
func (c *catchupReplayCoordinator) tryFetchPackEscalation(il *inbound.Ledger) bool {
	if c.fetchPacks == nil || il.FetchPackRequested() {
		return false
	}
	peerID := il.PeerID()
	if peerID == 0 {
		return false
	}
	svc := c.adaptor.LedgerService()
	if svc == nil {
		return false
	}

	wantHash := il.Hash()
	child, err := svc.GetLedgerBySequence(il.Seq() + 1)
	if err != nil || child == nil || child.Header().ParentHash != wantHash {
		// No known child to key the pack on: nothing to request.
		return false
	}
	childHash := child.Hash()

	req := &message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: childHash[:],
	}
	frame, err := message.EncodeFrame(req)
	if err != nil {
		return false
	}
	if err := c.objectRequests.send(peerID, req.ObjType, [][32]byte{childHash}, func() error { return c.acquisition.SendPriorityToPeer(peerID, frame) }); err != nil {
		c.logger.Debug("fetch-pack request send failed",
			"seq", il.Seq(), "err", err)
		return false
	}

	il.MarkFetchPackRequested()
	c.logger.Info("requested fetch-pack for stalled acquisition",
		"seq", il.Seq(),
		"hash", fmt.Sprintf("%x", wantHash[:4]),
		"child", fmt.Sprintf("%x", childHash[:4]),
		"peer", peerID,
	)
	return true
}
