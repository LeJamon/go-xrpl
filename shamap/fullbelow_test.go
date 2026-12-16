package shamap

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func (n *innerNode) isFullBelow(generation uint32) bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.fullBelowGen == generation
}

func TestFullBelowCacheDeferredUntilUnbackedScan(t *testing.T) {
	sm := New(TypeState)
	if err := sm.Put([32]byte{1}, make([]byte, 12)); err != nil {
		t.Fatal(err)
	}
	fork, err := sm.MutableFork()
	if err != nil {
		t.Fatal(err)
	}
	if sm.backing.fullBelow != nil || fork.backing.fullBelow != nil {
		t.Fatal("unscanned maps allocated completeness caches")
	}
	for range 2 {
		result, err := fork.ScanMissingNodesContext(t.Context(), 16, nil)
		if err != nil || result.Status != MissingNodesComplete {
			t.Fatalf("resident scan returned %v, %v", result.Status, err)
		}
	}
	if fork.backing.fullBelow == nil {
		t.Fatal("scan did not initialize completeness cache")
	}
	family := newMemoryFamily()
	fork.SetFamily(family)
	if fork.backing.fullBelow != family.FullBelowCache() {
		t.Fatal("family cache did not replace local completeness cache")
	}
}

func newFullBelowCacheWithClock(targetSize int, targetAge time.Duration, now func() time.Time) *FullBelowCache {
	return newFullBelowCacheWithClockAndBudget(targetSize, targetAge, now, nil)
}

// countingFamily wraps a Family and counts Fetch calls so a test can prove
// that a full-below walk prunes subtrees instead of re-descending (and
// re-fetching) them.
type countingFamily struct {
	inner   Family
	fetches atomic.Int64
}

type concurrentFetchFamily struct {
	Family
	active atomic.Int64
	peak   atomic.Int64
}

type pendingDurableFamily struct {
	base           Family
	pending        map[[32]byte][]byte
	cache          *FullBelowCache
	durableFetches atomic.Int64
}

func (f *pendingDurableFamily) Fetch(ctx context.Context, hash [32]byte) ([]byte, error) {
	if data, ok := f.pending[hash]; ok {
		return append([]byte(nil), data...), nil
	}
	return f.base.Fetch(ctx, hash)
}

func (f *pendingDurableFamily) FetchDurable(ctx context.Context, hash [32]byte) ([]byte, error) {
	f.durableFetches.Add(1)
	return f.base.Fetch(ctx, hash)
}

func (f *pendingDurableFamily) StoreBatch(ctx context.Context, entries []FlushEntry) error {
	return f.base.StoreBatch(ctx, entries)
}

func (f *pendingDurableFamily) FullBelowCache() *FullBelowCache {
	return f.cache
}

func (f *concurrentFetchFamily) Fetch(ctx context.Context, hash [32]byte) ([]byte, error) {
	active := f.active.Add(1)
	defer f.active.Add(-1)
	for peak := f.peak.Load(); active > peak && !f.peak.CompareAndSwap(peak, active); peak = f.peak.Load() {
	}
	time.Sleep(time.Millisecond)
	return f.Family.Fetch(ctx, hash)
}

func newCountingFamily() *countingFamily {
	return &countingFamily{inner: newMemoryFamily()}
}

func (c *countingFamily) Fetch(ctx context.Context, hash [32]byte) ([]byte, error) {
	c.fetches.Add(1)
	return c.inner.Fetch(ctx, hash)
}

func (c *countingFamily) StoreBatch(ctx context.Context, entries []FlushEntry) error {
	return c.inner.StoreBatch(ctx, entries)
}

func (c *countingFamily) FullBelowCache() *FullBelowCache {
	return c.inner.(fullBelowCacheProvider).FullBelowCache()
}

func (c *countingFamily) count() int64 { return c.fetches.Load() }
func (c *countingFamily) reset()       { c.fetches.Store(0) }

func TestWalkMapParallel_BoundsFanoutAtRootBranches(t *testing.T) {
	source := buildRandomState(t, 4096)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	rootData, err := source.SerializeRoot()
	if err != nil {
		t.Fatalf("SerializeRoot: %v", err)
	}
	batch, err := collectDirtyForTest(source)
	if err != nil {
		t.Fatalf("StoreDirty: %v", err)
	}

	base := newMemoryFamily()
	if err := base.StoreBatch(context.Background(), batch); err != nil {
		t.Fatalf("StoreBatch: %v", err)
	}
	family := &concurrentFetchFamily{Family: base}
	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatalf("NewBacked: %v", err)
	}
	if err := dest.StartSync(); err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	if err := dest.AddRootNode(rootHash, rootData); err != nil {
		t.Fatalf("AddRootNode: %v", err)
	}

	if missing := dest.GetMissingNodes(1, nil); len(missing) != 0 {
		t.Fatalf("complete backed map reported %d missing nodes", len(missing))
	}
	if peak := family.peak.Load(); peak != 1 {
		t.Fatalf("peak concurrent store reads = %d, want one bounded scanner read", peak)
	}
}

func TestWalkMapParallel_ReleasesCompleteStoredSubtrees(t *testing.T) {
	source := buildRandomState(t, 4096)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	rootData, err := source.SerializeRoot()
	if err != nil {
		t.Fatalf("SerializeRoot: %v", err)
	}
	batch, err := collectDirtyForTest(source)
	if err != nil {
		t.Fatalf("StoreDirty: %v", err)
	}

	family := newCountingFamily()
	entries := make([]FlushEntry, 0, len(batch)-1)
	for _, entry := range batch {
		if entry.Hash != rootHash {
			entries = append(entries, entry)
		}
	}
	if err := family.StoreBatch(context.Background(), entries); err != nil {
		t.Fatalf("StoreBatch: %v", err)
	}
	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatalf("NewBacked: %v", err)
	}
	if err := dest.StartSync(); err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	if err := dest.AddRootNode(rootHash, rootData); err != nil {
		t.Fatalf("AddRootNode: %v", err)
	}

	if missing := dest.GetMissingNodes(1, nil); len(missing) != 0 {
		t.Fatalf("complete backed map reported %d missing nodes", len(missing))
	}
	if err := dest.AcknowledgePersistedContext(t.Context()); err != nil {
		t.Fatalf("AcknowledgePersistedContext: %v", err)
	}
	for branch := range BranchFactor {
		child, _, isSet := dest.tree.root.LoadChild(branch)
		if isSet && child != nil {
			t.Fatalf("stored root branch %d remained materialized", branch)
		}
	}

	family.reset()
	if missing := dest.GetMissingNodes(1, nil); len(missing) != 0 {
		t.Fatalf("cached backed map reported %d missing nodes", len(missing))
	}
	if got := family.count(); got != 0 {
		t.Fatalf("second walk performed %d store reads, want the acknowledged cache hit", got)
	}
}

func TestFinishSync_ReleasesColdDurableTree(t *testing.T) {
	source := New(TypeState)
	for i := range 2048 {
		var seed [8]byte
		binary.BigEndian.PutUint64(seed[:], uint64(i))
		key := sha256.Sum256(seed[:])
		if err := source.Put(key, make([]byte, 12)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	rootData, err := source.SerializeRoot()
	if err != nil {
		t.Fatalf("SerializeRoot: %v", err)
	}
	batch, err := collectDirtyForTest(source)
	if err != nil {
		t.Fatalf("StoreDirty: %v", err)
	}

	family := newCountingFamily()
	if err := family.StoreBatch(context.Background(), batch); err != nil {
		t.Fatalf("StoreBatch: %v", err)
	}
	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatalf("NewBacked: %v", err)
	}
	if err := dest.AddRootNode(rootHash, rootData); err != nil {
		t.Fatalf("AddRootNode: %v", err)
	}
	if err := dest.AcknowledgePersistedContext(t.Context()); err != nil {
		t.Fatalf("AcknowledgePersistedContext: %v", err)
	}

	if err := dest.FinishSync(); err != nil {
		t.Fatalf("FinishSync: %v", err)
	}
	if got := family.count(); got <= BranchFactor {
		t.Fatalf("cold completeness walk fetched %d nodes, want more than one root fan-out", got)
	}
	for branch := range BranchFactor {
		child, _, isSet := dest.tree.root.LoadChild(branch)
		if isSet && child != nil {
			t.Fatalf("durable root branch %d remained materialized after FinishSync", branch)
		}
	}
}

func TestWalkMapParallel_RetainsIncompleteFrontier(t *testing.T) {
	source := buildRandomState(t, 512)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	rootData, err := source.SerializeRoot()
	if err != nil {
		t.Fatalf("SerializeRoot: %v", err)
	}
	wire, err := source.WalkWireNodes()
	if err != nil {
		t.Fatalf("WalkWireNodes: %v", err)
	}
	var withheld WireNode
	var withheldID NodeID
	for _, candidate := range wire {
		nodeID, err := ParseNodeID(candidate.NodeID)
		if err != nil {
			t.Fatalf("ParseNodeID: %v", err)
		}
		if !nodeID.IsRoot() && nodeID.Depth() > withheldID.Depth() {
			withheld = candidate
			withheldID = nodeID
		}
	}
	withheldNode, err := deserializeNodeFromWire(withheld.Data)
	if err != nil {
		t.Fatalf("deserialize withheld node: %v", err)
	}
	withheldHash := withheldNode.Hash()

	batch, err := collectDirtyForTest(source)
	if err != nil {
		t.Fatalf("StoreDirty: %v", err)
	}
	entries := make([]FlushEntry, 0, len(batch)-1)
	for _, entry := range batch {
		if entry.Hash != withheldHash {
			entries = append(entries, entry)
		}
	}
	family := newMemoryFamily()
	if err := family.StoreBatch(context.Background(), entries); err != nil {
		t.Fatalf("StoreBatch: %v", err)
	}
	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatalf("NewBacked: %v", err)
	}
	if err := dest.StartSync(); err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	if err := dest.AddRootNode(rootHash, rootData); err != nil {
		t.Fatalf("AddRootNode: %v", err)
	}

	missing := dest.GetMissingNodes(1, nil)
	if len(missing) != 1 || missing[0].Hash != withheldHash {
		t.Fatalf("missing = %v, want withheld node %x", missing, withheldHash[:8])
	}
	result, err := dest.AddKnownNodeByID(withheldID, withheld.Data)
	if err != nil {
		t.Fatalf("AddKnownNodeByID: %v", err)
	}
	if result != NodeUseful {
		t.Fatalf("AddKnownNodeByID result = %v, want NodeUseful", result)
	}
	if err := dest.AcknowledgePersistedContext(t.Context()); err != nil {
		t.Fatalf("AcknowledgePersistedContext: %v", err)
	}
	finished := false
	for attempt := 0; attempt < 4; attempt++ {
		err := dest.FinishSync()
		if err == nil {
			finished = true
			break
		}
		if !strings.Contains(err.Error(), "sync incomplete") {
			t.Fatalf("FinishSync: %v", err)
		}
		if ackErr := dest.AcknowledgePersistedContext(t.Context()); ackErr != nil {
			t.Fatalf("AcknowledgePersistedContext after FinishSync: %v", ackErr)
		}
	}
	if !finished {
		t.Fatal("FinishSync did not converge after the withheld node was attached")
	}
}

// buildRandomState builds a state SHAMap of n random-keyed leaves and
// returns it. Random keys spread the tree across every branch and drive it
// several levels deep, so a walk that fails to prune has real work to skip.
func buildRandomState(t testing.TB, n int) *SHAMap {
	t.Helper()
	sm := New(TypeState)
	for range n {
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			t.Fatalf("rand: %v", err)
		}
		if err := sm.Put(key, make([]byte, 12)); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	return sm
}

// syncInto delivers every non-root node of source into dest in WalkWireNodes
// order (parents before children, so AddKnownNodeByID can always hook the
// node), skipping any NodeID for which skip returns true. Returns the count
// delivered.
func syncInto(t testing.TB, dest, source *SHAMap, skip func(id []byte) bool) int {
	t.Helper()
	nodes, err := source.WalkWireNodes()
	if err != nil {
		t.Fatalf("WalkWireNodes: %v", err)
	}
	delivered := 0
	for _, w := range nodes {
		nid, err := ParseNodeID(w.NodeID)
		if err != nil {
			t.Fatalf("ParseNodeID: %v", err)
		}
		if nid.IsRoot() {
			continue
		}
		if skip != nil && skip(w.NodeID) {
			continue
		}
		if _, err := dest.AddKnownNodeByID(nid, w.Data); err != nil {
			t.Fatalf("AddKnownNodeByID depth=%d: %v", nid.Depth(), err)
		}
		delivered++
	}
	return delivered
}

func TestFullBelow_SharedCacheDoesNotPublishUnstoredSubtree(t *testing.T) {
	family := newMemoryFamily()
	source := buildRandomState(t, 100)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatal(err)
	}
	rootWire, err := source.tree.root.SerializeForWire()
	if err != nil {
		t.Fatal(err)
	}
	source.backing.fullBelow = family.FullBelowCache()
	if missing := source.walkMapParallel(0, nil); len(missing) != 0 {
		t.Fatalf("materialized source missing %d nodes", len(missing))
	}

	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	if err := dest.AddRootNode(rootHash, rootWire); err != nil {
		t.Fatal(err)
	}
	if missing := dest.GetMissingNodes(0, nil); len(missing) == 0 {
		t.Fatal("shared cache hid an unstored subtree")
	}
}

func TestWalkMapParallel_DoesNotReleaseUnstoredResidentSubtrees(t *testing.T) {
	family := newMemoryFamily()
	source := buildRandomState(t, 256)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatal(err)
	}
	rootWire, err := source.SerializeRoot()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	if err := dest.AddRootNode(rootHash, rootWire); err != nil {
		t.Fatal(err)
	}
	syncInto(t, dest, source, nil)

	if missing := dest.GetMissingNodes(1, nil); len(missing) != 0 {
		t.Fatalf("resident complete map reported %d missing nodes", len(missing))
	}
	resident := 0
	for branch := range BranchFactor {
		child, _, isSet := dest.tree.root.LoadChild(branch)
		if isSet && child != nil {
			resident++
		}
	}
	if resident == 0 {
		t.Fatal("unstored resident root subtrees were released")
	}
	if family.FullBelowCache().Has(family.FullBelowCache().Generation(), rootHash) {
		t.Fatal("unstored resident root was published as recoverable")
	}
}

func TestWalkMapParallel_DoesNotReleasePendingNodesBeforeDurability(t *testing.T) {
	source := buildRandomState(t, 256)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatal(err)
	}
	rootWire, err := source.SerializeRoot()
	if err != nil {
		t.Fatal(err)
	}
	batch, err := collectDirtyForTest(source)
	if err != nil {
		t.Fatal(err)
	}
	base := newMemoryFamily()
	family := &pendingDurableFamily{
		base:    base,
		pending: make(map[[32]byte][]byte, len(batch)),
		cache:   base.FullBelowCache(),
	}
	for _, entry := range batch {
		family.pending[entry.Hash] = entry.Data
	}
	dest, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	if err := dest.AddRootNode(rootHash, rootWire); err != nil {
		t.Fatal(err)
	}
	if missing := dest.GetMissingNodes(1, nil); len(missing) != 0 {
		t.Fatalf("pending complete map reported %d missing nodes", len(missing))
	}
	resident := 0
	for branch := range BranchFactor {
		child, _, isSet := dest.tree.root.LoadChild(branch)
		if isSet && child != nil {
			resident++
		}
	}
	if resident != 0 {
		t.Fatalf("structural traversal materialized %d pending root subtrees", resident)
	}
	if family.cache.Has(family.cache.Generation(), rootHash) {
		t.Fatal("pending root was published as durable")
	}

	if err := base.StoreBatch(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	family.durableFetches.Store(0)
	if missing := dest.GetMissingNodes(1, nil); len(missing) != 0 {
		t.Fatalf("durable complete map reported %d missing nodes", len(missing))
	}
	if reads := family.durableFetches.Load(); reads != 0 {
		t.Fatalf("logically complete frontier poll performed %d durable reads", reads)
	}
	if family.cache.Has(family.cache.Generation(), rootHash) {
		t.Fatal("frontier poll published the root before persistence acknowledgement")
	}
	if err := dest.AcknowledgePersistedContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !family.cache.Has(family.cache.Generation(), rootHash) {
		t.Fatal("persistence acknowledgement did not publish the complete root")
	}
}

func TestStoreDirty_DoesNotPublishPartialSubtree(t *testing.T) {
	family := newMemoryFamily()
	source := buildRandomState(t, 256)
	rootHash, err := source.Hash()
	if err != nil {
		t.Fatal(err)
	}
	rootWire, err := source.SerializeRoot()
	if err != nil {
		t.Fatal(err)
	}
	wire, err := source.WalkWireNodes()
	if err != nil {
		t.Fatal(err)
	}

	partial, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	if err := partial.AddRootNode(rootHash, rootWire); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range wire {
		nodeID, err := ParseNodeID(candidate.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		if nodeID.IsRoot() {
			continue
		}
		result, err := partial.AddKnownNodeByID(nodeID, candidate.Data)
		if err != nil {
			t.Fatal(err)
		}
		if result == NodeUseful {
			break
		}
	}
	if err := partial.StoreDirty(func(entries []FlushEntry) error {
		return family.StoreBatch(context.Background(), entries)
	}); err != nil {
		t.Fatal(err)
	}

	gen := family.FullBelowCache().Generation()
	if family.FullBelowCache().Has(gen, rootHash) {
		t.Fatal("StoreDirty published a partial root as full-below")
	}
	probe, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	if err := probe.AddRootNode(rootHash, rootWire); err != nil {
		t.Fatal(err)
	}
	if missing := probe.GetMissingNodes(1, nil); len(missing) == 0 {
		t.Fatal("partial StoreDirty cache state hid missing descendants")
	}
}

func TestStoreDirty_DoesNotHoldFullBelowLease(t *testing.T) {
	family := newMemoryFamily()
	sm, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.Put([32]byte{1}, make([]byte, 12)); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	stored := make(chan error, 1)
	go func() {
		stored <- sm.StoreDirty(func([]FlushEntry) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	pruned := make(chan struct{})
	go func() {
		unlock := family.BeginPrune()
		unlock()
		close(pruned)
	}()
	select {
	case <-pruned:
	case <-time.After(time.Second):
		t.Fatal("prune waited for StoreDirty even though it publishes no cache entries")
	}
	close(release)
	if err := <-stored; err != nil {
		t.Fatal(err)
	}
	if size := family.FullBelowCache().Size(); size != 0 {
		t.Fatalf("cache size after prune = %d, want 0", size)
	}
}

// TestFullBelowCache_GenerationAndBump covers the cache's generation
// semantics: it starts at 1, Bump advances it and drops recorded hashes,
// and a per-node mark only counts at the live generation.
func TestFullBelowCache_GenerationAndBump(t *testing.T) {
	c := NewFullBelowCache()
	if c.Generation() != 1 {
		t.Fatalf("fresh cache generation = %d, want 1", c.Generation())
	}

	var h [32]byte
	h[0] = 0xAB
	gen := c.Generation()
	c.Insert(gen, h)
	if !c.Has(gen, h) {
		t.Error("Has should report an inserted hash")
	}
	if c.Size() != 1 {
		t.Errorf("Size = %d, want 1", c.Size())
	}

	// A node marked at the current generation is full-below; after Bump it
	// is not, and the hash is gone.
	n := newInnerNode()
	n.setFullBelowGen(c.Generation())
	if !n.isFullBelow(c.Generation()) {
		t.Error("node should be full-below at its marked generation")
	}
	c.Bump()
	if c.Generation() != 2 {
		t.Errorf("generation after Bump = %d, want 2", c.Generation())
	}
	if n.isFullBelow(c.Generation()) {
		t.Error("node mark must not survive a generation bump")
	}
	if c.Has(c.Generation(), h) {
		t.Error("Bump should drop recorded hashes")
	}
	if c.Size() != 0 {
		t.Errorf("Size after Bump = %d, want 0", c.Size())
	}
}

func TestFullBelowCacheBeginMutationInvalidatesAndBlocksWalks(t *testing.T) {
	cache := NewFullBelowCache()
	generation := cache.Generation()
	hash := [32]byte{0xA5}
	cache.Insert(generation, hash)

	endMutation := cache.BeginMutation()
	if got := cache.Generation(); got == generation {
		t.Fatalf("generation remained %d during backing mutation", got)
	}
	if got := cache.Size(); got != 0 {
		t.Fatalf("cache size during backing mutation = %d, want 0", got)
	}

	walkStarted := make(chan struct{})
	walkDone := make(chan struct{})
	go func() {
		close(walkStarted)
		_, endWalk := cache.Begin()
		endWalk()
		close(walkDone)
	}()
	<-walkStarted
	select {
	case <-walkDone:
		t.Fatal("walk started before backing mutation completed")
	default:
	}

	endMutation()
	<-walkDone
}

func TestFullBelowCacheEnsureDurableFingerprintClearsUnboundMarks(t *testing.T) {
	cache := NewFullBelowCache()
	oldGeneration := cache.Generation()
	marked := [32]byte{0xA6}
	cache.Insert(oldGeneration, marked)
	fingerprint := [32]byte{0xB7}

	newGeneration := cache.EnsureDurableFingerprint(fingerprint)
	if newGeneration == oldGeneration {
		t.Fatalf("EnsureDurableFingerprint kept generation %d", oldGeneration)
	}
	if cache.Has(newGeneration, marked) {
		t.Fatal("unbound mark survived durable fingerprint binding")
	}
	gotFingerprint, bound := cache.DurableFingerprint(newGeneration)
	if !bound || gotFingerprint != fingerprint {
		t.Fatalf("durable fingerprint = %x, bound=%v; want %x", gotFingerprint, bound, fingerprint)
	}

	cache.Insert(newGeneration, marked)
	if next := cache.EnsureDurableFingerprint(fingerprint); next != newGeneration {
		t.Fatalf("same durable fingerprint advanced generation from %d to %d", newGeneration, next)
	}
	if !cache.Has(newGeneration, marked) {
		t.Fatal("same durable fingerprint discarded a valid mark")
	}
}

func TestFullBelowCache_RejectsStaleGenerationInsert(t *testing.T) {
	c := NewFullBelowCache()
	stale := c.Generation()
	c.Bump()
	h := [32]byte{0x7A}
	c.Insert(stale, h)
	if c.Has(c.Generation(), h) {
		t.Fatal("stale generation insert survived reset")
	}
}

func TestFullBelowCache_SharedByFamily(t *testing.T) {
	family := newMemoryFamily()
	first, err := NewBacked(TypeState, family)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewBacked(TypeTransaction, family)
	if err != nil {
		t.Fatal(err)
	}
	if first.fullBelowCache() != second.fullBelowCache() {
		t.Fatal("maps backed by one family must share completeness marks")
	}
}

// TestFullBelowCache_ZeroGenNeverMatches guards the core invariant: a fresh
// or deserialized node (generation 0) is never mistaken for full-below.
func TestFullBelowCache_ZeroGenNeverMatches(t *testing.T) {
	c := NewFullBelowCache()
	n := newInnerNode() // fullBelowGen defaults to 0
	if n.isFullBelow(c.Generation()) {
		t.Error("an unmarked node (gen 0) must never read as full-below")
	}
	// Even after many bumps, gen never returns to 0, so the invariant holds.
	for range 5 {
		c.Bump()
	}
	if n.isFullBelow(c.Generation()) {
		t.Error("unmarked node still must not be full-below after bumps")
	}
	if c.Generation() == 0 {
		t.Error("generation must never be 0")
	}
}

func TestFullBelowCache_StrictTargetBoundsAcquisitionBurst(t *testing.T) {
	const target = 64
	now := time.Unix(1_000, 0)
	c := newFullBelowCacheWithClock(target, 10*time.Minute, func() time.Time { return now })
	gen := c.Generation()
	n := target + target/2
	var first [32]byte
	var last [32]byte
	for i := range n {
		var h [32]byte
		h[0] = byte(i)
		h[1] = byte(i >> 8)
		h[2] = byte(i >> 16)
		c.Insert(gen, h)
		if i == 0 {
			first = h
		}
		last = h
	}
	if sz := c.Size(); sz != target {
		t.Fatalf("Size = %d, want hard target %d", sz, target)
	}
	if c.Has(gen, first) {
		t.Fatal("least-recently-used entry survived capacity pressure")
	}

	now = now.Add(6 * time.Minute)
	if !c.Has(gen, last) {
		t.Fatal("entry missing before sweep")
	}
	now = now.Add(5 * time.Minute)
	c.Sweep()
	if sz := c.Size(); sz != 1 {
		t.Fatalf("Size after age sweep = %d, want refreshed entry only", sz)
	}
	stats := c.Stats()
	if stats.Evictions != uint64(n-target)+uint64(target-1) {
		t.Fatalf("Evictions = %d, want %d", stats.Evictions, n-target+target-1)
	}
}

func TestFullBelowCache_ConcurrentPressureStaysBounded(t *testing.T) {
	const target = 512
	c := newFullBelowCacheWithClock(target, time.Hour, time.Now)
	gen := c.Generation()
	var exceeded atomic.Bool
	var wg sync.WaitGroup
	for worker := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var key [8]byte
			for i := range 20_000 {
				binary.BigEndian.PutUint32(key[:4], uint32(worker))
				binary.BigEndian.PutUint32(key[4:], uint32(i))
				hash := sha256.Sum256(key[:])
				c.Insert(gen, hash)
				if i%257 == 0 {
					c.Has(gen, hash)
					if c.Size() > target {
						exceeded.Store(true)
					}
				}
			}
		}()
	}
	for range 8 {
		c.Sweep()
	}
	wg.Wait()
	if exceeded.Load() || c.Size() > target {
		t.Fatalf("cache exceeded hard target: size=%d target=%d", c.Size(), target)
	}
}

func TestFullBelowCache_SkewedShardRemainsBounded(t *testing.T) {
	const target = 64
	c := newFullBelowCacheWithClock(target, time.Hour, time.Now)
	gen := c.Generation()
	for i := range 10_000 {
		var hash [32]byte
		binary.BigEndian.PutUint64(hash[8:], uint64(i))
		c.Insert(gen, hash)
	}
	if got := c.Size(); got > target/fullBelowCacheShards {
		t.Fatalf("skewed shard size = %d, want at most %d", got, target/fullBelowCacheShards)
	}
}

func TestFullBelowCache_HitRefreshesAge(t *testing.T) {
	const target = 64
	now := time.Unix(2_000, 0)
	c := newFullBelowCacheWithClock(target, 10*time.Minute, func() time.Time { return now })
	gen := c.Generation()
	hash := func(n byte) [32]byte { return [32]byte{0, n} }

	for i := byte(1); i <= 3; i++ {
		c.Insert(gen, hash(i))
	}
	hot := hash(1)
	cold := hash(2)
	if !c.Has(gen, hot) {
		t.Fatal("hot entry missing before capacity rotation")
	}
	for i := byte(4); i <= 5; i++ {
		c.Insert(gen, hash(i))
	}
	c.Sweep()
	if c.Has(gen, cold) {
		t.Fatal("old untouched entry survived capacity pressure")
	}
	if !c.Has(gen, hot) {
		t.Fatal("recently touched entry did not survive sweep")
	}
}

func TestFullBelowCache_InsertRefreshesAge(t *testing.T) {
	now := time.Unix(3_000, 0)
	c := newFullBelowCacheWithClock(64, 10*time.Minute, func() time.Time { return now })
	gen := c.Generation()
	first := [32]byte{0, 1}
	second := [32]byte{0, 2}
	c.Insert(gen, first)
	c.Insert(gen, second)
	c.Insert(gen, [32]byte{0, 3})
	now = now.Add(8 * time.Minute)
	c.Insert(gen, first)
	for i := byte(4); i <= 5; i++ {
		c.Insert(gen, [32]byte{0, i})
	}
	c.Sweep()

	if !c.Has(gen, first) {
		t.Fatal("reinserted entry was not refreshed")
	}
	if c.Has(gen, second) {
		t.Fatal("older entry survived capacity pressure")
	}
	stats := c.Stats()
	if stats.TargetSize != 64 || stats.Evictions == 0 || stats.Sweeps != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

// buildStateWireNodes builds a random state tree of n leaves and returns its
// root hash, root wire bytes, and every non-root node in deliverable order.
func buildStateWireNodes(t testing.TB, n int) (rootHash [32]byte, rootData []byte, ordered []WireNode) {
	t.Helper()
	source := buildRandomState(t, n)
	rh, err := source.Hash()
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	rd, err := source.SerializeRoot()
	if err != nil {
		t.Fatalf("SerializeRoot: %v", err)
	}
	nodes, err := source.WalkWireNodes()
	if err != nil {
		t.Fatalf("WalkWireNodes: %v", err)
	}
	return rh, rd, nodes
}

// benchmarkIncrementalSync replays an inbound acquisition: it delivers the
// tree in fixed-size batches and, after each batch, runs the missing-node
// walk the router runs per reply. bumpEachWalk defeats the full-below cache
// (the pre-fix O(tree)-per-walk behaviour) so the two variants bracket the
// quadratic->linear improvement.
func benchmarkIncrementalSync(b *testing.B, leaves, batch int, bumpEachWalk bool) {
	rootHash, rootData, nodes := buildStateWireNodes(b, leaves)

	b.ResetTimer()
	for range b.N {
		dest := New(TypeState)
		if err := dest.AddRootNode(rootHash, rootData); err != nil {
			b.Fatalf("AddRootNode: %v", err)
		}
		pending := make([]WireNode, 0, batch)
		flush := func() {
			for _, w := range pending {
				nid, err := ParseNodeID(w.NodeID)
				if err != nil || nid.IsRoot() {
					continue
				}
				_, _ = dest.AddKnownNodeByID(nid, w.Data)
			}
			pending = pending[:0]
			if bumpEachWalk {
				dest.fullBelowCache().Bump()
			}
			// The per-reply missing-node walk (rippled trigger()).
			_ = dest.GetMissingNodes(256, nil)
		}
		for _, w := range nodes {
			pending = append(pending, w)
			if len(pending) >= batch {
				flush()
			}
		}
		flush()
	}
}

func BenchmarkIncrementalSync_WithFullBelow(b *testing.B) {
	benchmarkIncrementalSync(b, 20000, 256, false)
}

func BenchmarkIncrementalSync_WithoutFullBelow(b *testing.B) {
	benchmarkIncrementalSync(b, 20000, 256, true)
}

// benchmarkMissingWalk isolates the per-reply missing-node walk on a large
// tree that is complete except for a few deep leaves — the audit's
// quadratic scenario, where late in a sync the frontier is deep and every
// walk without a full-below cache re-scans the whole fetched tree to reach
// it. bumpEachWalk defeats the cache to reproduce that O(tree)-per-walk cost.
func benchmarkMissingWalk(b *testing.B, leaves int, bumpEachWalk bool) {
	source := buildRandomState(b, leaves)
	rootHash, err := source.Hash()
	if err != nil {
		b.Fatalf("Hash: %v", err)
	}
	rootData, err := source.SerializeRoot()
	if err != nil {
		b.Fatalf("SerializeRoot: %v", err)
	}
	nodes, err := source.WalkWireNodes()
	if err != nil {
		b.Fatalf("WalkWireNodes: %v", err)
	}

	dest := New(TypeState)
	if err := dest.AddRootNode(rootHash, rootData); err != nil {
		b.Fatalf("AddRootNode: %v", err)
	}
	// Deliver everything but the last few deep leaves, leaving a sparse,
	// deep frontier over an otherwise-complete tree.
	const withhold = 4
	leafSeen := 0
	for i := len(nodes) - 1; i >= 0 && leafSeen < withhold; i-- {
		if node, derr := deserializeNodeFromWire(nodes[i].Data); derr == nil {
			if _, isLeaf := node.(mapLeaf); isLeaf {
				nodes[i], nodes[len(nodes)-1-leafSeen] = nodes[len(nodes)-1-leafSeen], nodes[i]
				leafSeen++
			}
		}
	}
	deliver := nodes[:len(nodes)-withhold]
	for _, w := range deliver {
		nid, err := ParseNodeID(w.NodeID)
		if err != nil || nid.IsRoot() {
			continue
		}
		_, _ = dest.AddKnownNodeByID(nid, w.Data)
	}

	b.ResetTimer()
	for range b.N {
		if bumpEachWalk {
			dest.fullBelowCache().Bump()
		}
		_ = dest.GetMissingNodes(256, nil)
	}
}

func BenchmarkMissingWalk_WithFullBelow(b *testing.B) {
	benchmarkMissingWalk(b, 90000, false)
}

func BenchmarkMissingWalk_WithoutFullBelow(b *testing.B) {
	benchmarkMissingWalk(b, 90000, true)
}
