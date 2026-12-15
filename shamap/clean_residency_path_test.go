package shamap

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResidentStatePath(t *testing.T) {
	cache := NewCleanResidency(2<<20, nil)
	t.Cleanup(cache.Close)
	sm, family, keys := backedIteratorTree(t, cache)
	key := keys[0]
	first, found, err := sm.Get(key)
	require.NoError(t, err)
	require.True(t, found)
	fetches := family.fetches.Load()
	before := cache.Stats()

	item, found, err := sm.Get(key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, first, item)
	item.data[0] ^= 0xff
	require.Equal(t, key[:], first.Data())
	after := cache.Stats()
	require.Equal(t, uint64(maxDepth), after.Hits-before.Hits)
	require.Equal(t, before.Misses, after.Misses)
	require.Equal(t, before.UsedBytes, after.UsedBytes)

	missing := key
	missing[31] = 0
	found, err = sm.Has(missing)
	require.NoError(t, err)
	require.False(t, found)
	again, found, err := sm.Get(key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, key[:], again.Data())
	require.Equal(t, fetches, family.fetches.Load())
	require.Zero(t, loadedChildCount(sm.tree.root))

	cache.BeginMutation()()
	_, found, err = sm.Get(key)
	require.NoError(t, err)
	require.True(t, found)
	require.Greater(t, family.fetches.Load(), fetches)
}

func TestResidentStatePathPartialHit(t *testing.T) {
	cache := NewCleanResidency(2<<20, nil)
	t.Cleanup(cache.Close)
	sm, family, keys := backedIteratorTree(t, cache)
	_, found, err := sm.Get(keys[0])
	require.NoError(t, err)
	require.True(t, found)
	before := cache.Stats()
	fetches := family.fetches.Load()

	item, found, err := sm.Get(keys[1])
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, keys[1][:], item.Data())
	after := cache.Stats()
	require.Equal(t, uint64(maxDepth-1), after.Hits-before.Hits)
	require.Equal(t, before.Misses+1, after.Misses)
	require.Equal(t, fetches+1, family.fetches.Load())
}

func BenchmarkResidentStateGet(b *testing.B) {
	cache := NewCleanResidency(2<<20, nil)
	b.Cleanup(cache.Close)
	sm, _, keys := backedIteratorTree(b, cache)
	for _, key := range keys {
		_, found, err := sm.Get(key)
		require.NoError(b, err)
		require.True(b, found)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, ok, err := sm.Get(keys[i]); !ok || err != nil {
				b.Errorf("Get failed for %x: %v", keys[i], err)
				return
			}
			i = (i + 1) % len(keys)
		}
	})
}
