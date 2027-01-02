package shamap

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func backedIteratorTree(t testing.TB, cache *CleanResidency) (*SHAMap, *cleanResidencyFamily, [][32]byte) {
	t.Helper()
	family := &cleanResidencyFamily{memoryFamily: newMemoryFamily(), cache: cache}
	source := New(TypeState)
	var keys [][32]byte
	for _, prefix := range []byte{0x10, 0x32, 0xdd} {
		for i := 1; i < 256; i += 2 {
			key := [32]byte{prefix, 31: byte(i)}
			require.NoError(t, source.Put(key, key[:]))
			keys = append(keys, key)
		}
	}
	hash, err := source.Hash()
	require.NoError(t, err)
	require.NoError(t, flushToFamily(source, family.memoryFamily))
	sm, err := NewFromRootHash(TypeState, hash, family)
	require.NoError(t, err)
	require.NoError(t, sm.SetImmutable())
	return sm, family, keys
}

func TestBoundIteratorVisitsEachBackedNodeOnce(t *testing.T) {
	sm, family, keys := backedIteratorTree(t, NewCleanResidency(2<<20, nil))
	require.Equal(t, keys, ibDrain(t, sm.UpperBound([32]byte{})))
	require.Equal(t, uint64(family.Len()), family.fetches.Load())
	require.Zero(t, family.cache.Stats().Hits, "cold scan revisited a node")
	require.Zero(t, loadedChildCount(sm.tree.root))

	before := family.fetches.Load()
	for _, probe := range [][32]byte{{}, keys[0], {0x10, 31: 2}, keys[127], {0x12}, keys[129], keys[len(keys)-1], {0xff}} {
		pos, found := slices.BinarySearchFunc(keys, probe, compareKeys)
		lower := sm.LowerBound(probe)
		if pos == 0 {
			require.False(t, lower.Valid())
			require.NoError(t, lower.Err())
		} else {
			require.Equal(t, keys[pos-1:], ibDrain(t, lower))
		}
		if found {
			pos++
		}
		got := ibDrain(t, sm.UpperBound(probe))
		require.True(t, slices.Equal(keys[pos:], got), "upper bound %x", probe)
	}
	require.Equal(t, before, family.fetches.Load())
	require.Zero(t, loadedChildCount(sm.tree.root))
}

func TestBoundIteratorCollapsedPath(t *testing.T) {
	sm := New(TypeState)
	first := [32]byte{0x10, 31: 1}
	second := [32]byte{0x10, 31: 2}
	require.Empty(t, ibDrain(t, sm.UpperBound([32]byte{})))
	require.Empty(t, ibDrain(t, sm.LowerBound(second)))
	require.NoError(t, sm.Put(first, first[:]))
	require.NoError(t, sm.Put(second, second[:]))
	require.NoError(t, sm.Delete(second))
	require.NoError(t, sm.SetImmutable())

	require.Equal(t, [][32]byte{first}, ibDrain(t, sm.UpperBound([32]byte{0x10})))
	require.Equal(t, [][32]byte{first}, ibDrain(t, sm.LowerBound(second)))
	require.Empty(t, ibDrain(t, sm.LowerBound(first)))
	require.Empty(t, ibDrain(t, sm.UpperBound(first)))
}

func TestBoundIteratorResumesAfterMutation(t *testing.T) {
	sm, keys := ibTree(t)
	it := sm.UpperBound(keys[0])
	require.Equal(t, keys[1], it.Item().Key())
	require.NoError(t, sm.Delete(keys[1]))
	inserted := keys[1]
	inserted[31]++
	require.NoError(t, sm.Put(inserted, inserted[:]))
	require.True(t, it.Next())
	require.Equal(t, inserted, it.Item().Key())
	require.NoError(t, sm.SetImmutable())
	require.True(t, it.Next())
	require.Equal(t, keys[2], it.Item().Key())
}

func TestBoundIteratorStopsOnError(t *testing.T) {
	sm, family, keys := backedIteratorTree(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	it := sm.UpperBoundContext(ctx, keys[0])
	require.Equal(t, keys[1], it.Item().Key())
	reads := family.fetches.Load()
	cancel()
	require.False(t, it.Next())
	require.Nil(t, it.Item())
	require.ErrorIs(t, it.Err(), context.Canceled)
	require.Equal(t, reads, family.fetches.Load())

	it = sm.UpperBound(keys[0])
	require.Equal(t, keys[1], it.Item().Key())
	sm.SetFamily(newMemoryFamily())
	require.False(t, it.Next())
	require.ErrorIs(t, it.Err(), ErrNodeNotInStore)
	var missing *MissingNodeError
	require.ErrorAs(t, it.Err(), &missing)
	_, hash, _ := sm.tree.root.LoadChild(1)
	require.Equal(t, hash, missing.Hash)
	require.Nil(t, it.Item())
	require.False(t, it.Next())
}

func TestBoundIteratorMissingSibling(t *testing.T) {
	sm, family, keys := backedIteratorTree(t, nil)
	it := sm.UpperBound(keys[126])
	require.Equal(t, keys[127], it.Item().Key())
	_, hash, _ := sm.tree.root.LoadChild(3)
	delete(family.store, hash)
	require.False(t, it.Next())
	var missing *MissingNodeError
	require.ErrorAs(t, it.Err(), &missing)
	require.Equal(t, hash, missing.Hash)
	require.Nil(t, it.Item())
}

func TestBoundIteratorRejectsInnerAtLeafDepth(t *testing.T) {
	sm := New(TypeState)
	node := sm.tree.root
	for range maxDepth {
		child := newInnerNode()
		require.NoError(t, node.SetChild(1, child))
		node = child
	}
	var probe [32]byte
	require.ErrorIs(t, sm.UpperBound(probe).Err(), errMaxDepthExceeded)
	for i := range probe {
		probe[i] = 0x11
	}
	require.ErrorIs(t, sm.LowerBound(probe).Err(), errMaxDepthExceeded)
}

func BenchmarkBackedUpperBound(b *testing.B) {
	for _, tc := range []struct {
		name  string
		cache *CleanResidency
	}{
		{"uncached", nil},
		{"warm", NewCleanResidency(2<<20, nil)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			sm, _, keys := backedIteratorTree(b, tc.cache)
			start := keys[127]
			scan := func() {
				it := sm.UpperBound(start)
				n := 0
				for it.Valid() {
					n++
					it.Next()
				}
				if it.Err() != nil || n != 256 {
					b.Fatalf("scan returned %d items, err %v", n, it.Err())
				}
			}
			scan()
			b.ReportAllocs()
			for b.Loop() {
				scan()
			}
		})
	}
}
