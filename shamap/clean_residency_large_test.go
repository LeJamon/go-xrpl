package shamap

import (
	"bytes"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func cleanResidencyLargeLeafBody(size int) prefixNodeBody {
	return prefixNodeBody{
		kind:    storedAccountState,
		payload: bytes.Repeat([]byte{0xA7}, size),
		key:     [32]byte{0x42},
	}
}

func cleanResidencyEntryForTest(t *testing.T, cache *CleanResidency, hash [32]byte, policy ReadPolicy) *cleanResidencyEntry {
	t.Helper()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	element, ok := cache.segments[policy].items[hash]
	require.True(t, ok)
	return element.Value.(*cleanResidencyEntry)
}

func TestCleanResidencyLargeBorrowDefersPayloadCharge(t *testing.T) {
	const payloadSize = cleanResidencyCopyOutsideLockThreshold + 1
	budget := &cacheTestBudget{limit: 2 << 20}
	cache := NewCleanResidency(2<<20, budget)
	t.Cleanup(cache.Close)
	hash := [32]byte{1}
	cache.insert(hash, cleanResidencyLargeLeafBody(payloadSize))

	entry := cleanResidencyEntryForTest(t, cache, hash, ReadForeground)
	cache.mu.Lock()
	cache.borrowLocked(entry)
	element := cache.segments[ReadForeground].items[hash]
	cache.removeLocked(&cache.segments[ReadForeground], element, true)
	cache.mu.Unlock()

	require.Zero(t, cache.Stats().Nodes)
	require.Equal(t, uint64(payloadSize), cache.Stats().UsedBytes)
	require.Equal(t, uint64(payloadSize), budget.used)

	cache.mu.Lock()
	cache.releaseBorrowLocked(entry)
	cache.mu.Unlock()
	require.Zero(t, cache.Stats().UsedBytes)
	require.Zero(t, budget.used)
}

func TestCleanResidencyPinnedAdmissionPreservesOtherRecords(t *testing.T) {
	const size = cleanResidencyCopyOutsideLockThreshold
	cache := NewCleanResidency(2*size, nil)
	t.Cleanup(cache.Close)
	small, large, other := [32]byte{1}, [32]byte{2}, [32]byte{3}
	cache.insert(small, cleanResidencyLargeLeafBody(256))
	cache.insert(large, cleanResidencyLargeLeafBody(size))
	entry := cleanResidencyEntryForTest(t, cache, large, ReadForeground)
	cache.mu.Lock()
	cache.borrowLocked(entry)
	cache.borrowLocked(entry)
	cache.releaseBorrowLocked(entry)
	cache.mu.Unlock()

	cache.insert(other, cleanResidencyLargeLeafBody(size))
	stats := cache.Stats()
	require.Equal(t, uint64(1), stats.AdmissionDenials)
	require.Zero(t, stats.Evictions)
	require.Equal(t, uint64(2), stats.Nodes)
	cache.mu.Lock()
	cache.releaseBorrowLocked(entry)
	cache.mu.Unlock()
	cache.insert(other, cleanResidencyLargeLeafBody(size))
	_, ok := cache.lookupStateItem(other, entry.body.key)
	require.True(t, ok)
}

func TestCleanResidencyLargeConcurrentReads(t *testing.T) {
	budget := &cacheTestBudget{limit: 2 << 20}
	cache := NewCleanResidency(budget.limit, budget)
	body := cleanResidencyLargeLeafBody(cleanResidencyCopyOutsideLockThreshold)
	hash := [32]byte{1}
	cache.insertForPolicy(cache.beginRead(), hash, body, ReadPeer)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 64 {
				if item, hit := cache.lookupStateItem(hash, body.key); hit {
					if item == nil || !bytes.Equal(item.data, body.payload) {
						t.Error("resident state changed during copy")
						return
					}
					item.data[0]++
				}
				if node, hit := cache.lookupForPolicy(hash, ReadPeer); hit {
					item := node.(*leafNode).Item()
					if !bytes.Equal(item.data, body.payload) {
						t.Error("peer state changed during copy")
						return
					}
					item.data[0]++
				}
			}
		})
	}
	for range 16 {
		finish := cache.BeginMutation()
		finish()
		cache.insertForPolicy(cache.beginRead(), hash, body, ReadPeer)
		cache.lookupForPolicy(hash, ReadForeground)
	}
	cache.Close()
	wg.Wait()
	require.Zero(t, cache.Stats().UsedBytes)
	require.Zero(t, budget.used)
}

func TestCleanResidencyLargeBorrowSurvivesMutationAndClose(t *testing.T) {
	for _, closeCache := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutation", true: "close"}[closeCache], func(t *testing.T) {
			const payloadSize = cleanResidencyCopyOutsideLockThreshold + 1
			budget := &cacheTestBudget{limit: 2 << 20}
			cache := NewCleanResidency(2<<20, budget)
			hash := [32]byte{2}
			cache.insert(hash, cleanResidencyLargeLeafBody(payloadSize))
			entry := cleanResidencyEntryForTest(t, cache, hash, ReadForeground)
			cache.mu.Lock()
			cache.borrowLocked(entry)
			cache.mu.Unlock()

			if closeCache {
				cache.Close()
			} else {
				finishMutation := cache.BeginMutation()
				finishMutation()
			}
			require.Zero(t, cache.Stats().Nodes)
			require.Equal(t, uint64(payloadSize), cache.Stats().UsedBytes)
			require.Equal(t, uint64(payloadSize), budget.used)

			cache.mu.Lock()
			cache.releaseBorrowLocked(entry)
			cache.mu.Unlock()
			require.Zero(t, cache.Stats().UsedBytes)
			require.Zero(t, budget.used)
		})
	}
}

func TestCleanResidencyBoundedLargeLeafValidatesWireBeforeCopy(t *testing.T) {
	const payloadSize = cleanResidencyCopyOutsideLockThreshold + 1
	cache := NewCleanResidency(2<<20, nil)
	t.Cleanup(cache.Close)
	hash := [32]byte{3}
	body := cleanResidencyLargeLeafBody(payloadSize)
	cache.insertForPolicy(cache.beginRead(), hash, body, ReadPeer)
	wireBytes, err := wireSizeForPrefixBody(body)
	require.NoError(t, err)

	_, hit, tooLarge := cache.lookupForPolicyBounded(hash, ReadPeer, wireNodeIDSize+wireBytes-1)
	require.False(t, hit)
	require.True(t, tooLarge)
	require.Equal(t, uint64(1), cache.Stats().Peer.Nodes)
	require.Zero(t, cache.Stats().Peer.Hits)

	node, hit, tooLarge := cache.lookupForPolicyBounded(hash, ReadPeer, wireNodeIDSize+wireBytes)
	require.True(t, hit)
	require.False(t, tooLarge)
	leaf, ok := node.(*leafNode)
	require.True(t, ok)
	require.Equal(t, payloadSize, leaf.Item().DataSize())
	leaf.Item().data[0] ^= 0xff

	next, hit, tooLarge := cache.lookupForPolicyBounded(hash, ReadPeer, wireNodeIDSize+wireBytes)
	require.True(t, hit)
	require.False(t, tooLarge)
	require.Equal(t, byte(0xA7), next.(*leafNode).Item().data[0])
}

func TestCleanResidencyLargePromotionSharesPayload(t *testing.T) {
	const payloadSize = cleanResidencyCopyOutsideLockThreshold + 1
	cache := NewCleanResidency(2<<20, nil)
	t.Cleanup(cache.Close)
	hash := [32]byte{4}
	cache.insertForPolicy(cache.beginRead(), hash, cleanResidencyLargeLeafBody(payloadSize), ReadPeer)
	peer := cleanResidencyEntryForTest(t, cache, hash, ReadPeer)
	cache.mu.Lock()
	cache.borrowLocked(peer)
	cache.mu.Unlock()

	node, hit := cache.lookupForPolicy(hash, ReadForeground)
	require.True(t, hit)
	require.NotNil(t, node)

	foreground := cleanResidencyEntryForTest(t, cache, hash, ReadForeground)
	require.Same(t, &peer.body.payload[0], &foreground.body.payload[0])
	require.Zero(t, cache.Stats().Peer.Nodes)
	require.Equal(t, uint64(payloadSize), cache.Stats().Peer.UsedBytes)
	require.Equal(t, uint64(1), cache.Stats().Foreground.Nodes)
	cache.mu.Lock()
	cache.releaseBorrowLocked(peer)
	cache.mu.Unlock()
	require.Zero(t, cache.Stats().Peer.UsedBytes)
	item, hit := cache.lookupStateItem(hash, peer.body.key)
	require.True(t, hit)
	require.Equal(t, peer.body.payload, item.data)
}

func BenchmarkCleanResidencyLargeLeafHit(b *testing.B) {
	const payloadSize = cleanResidencyCopyOutsideLockThreshold + 1
	cache := NewCleanResidency(2<<20, nil)
	b.Cleanup(cache.Close)
	hash := [32]byte{5}
	cache.insert(hash, cleanResidencyLargeLeafBody(payloadSize))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if node, ok := cache.lookup(hash); !ok || node == nil {
			b.Fatal("unexpected cache miss")
		}
	}
}
