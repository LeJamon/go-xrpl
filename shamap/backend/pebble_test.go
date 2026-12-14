package backend

import (
	"math"
	"strconv"
	"testing"

	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/store"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/stretchr/testify/require"
)

func TestOpenPebbleRejectsOverflowingBlockCache(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("overflowing MiB value does not fit in int")
	}
	overflowingMiB := int64(math.MaxInt64/(1<<20) + 1)
	blockCacheMB := int(overflowingMiB)
	if _, err := OpenPebble(t.TempDir(), blockCacheMB, 1); err == nil {
		t.Fatal("OpenPebble succeeded with an overflowing block cache, want error")
	}
}

func TestStoreCompatibility(t *testing.T) {
	db, err := nodestore.NewKVDatabase(memorydb.New(), nodestore.DatabaseConfig{})
	require.NoError(t, err)
	opts := NodeStoreOptions{CleanCacheBytes: 1024}
	injected := New(db, opts)
	for _, family := range []*NodeStore{injected, NewMemory(opts)} {
		t.Cleanup(func() { require.NoError(t, family.Close()) })
		family.SetMinimumLedgerSeq(2)
		err := family.StoreBatch(t.Context(), []shamap.FlushEntry{{LedgerSeq: 1}})
		require.ErrorIs(t, err, ErrStoreBelowMinimum)
		require.ErrorIs(t, err, store.ErrStoreBelowMinimum)
	}
	require.True(t, injected.UsesDatabase(db))
}

func TestOpenPebbleReadOnly(t *testing.T) {
	path := t.TempDir()
	family, err := OpenPebble(path, 8, 2)
	require.NoError(t, err)
	entry := shamap.FlushEntry{Hash: [32]byte{0x91}, Data: []byte("node"), LedgerSeq: 300, MapType: shamap.TypeState}
	require.NoError(t, family.StoreBatch(t.Context(), []shamap.FlushEntry{entry}))
	require.NoError(t, family.Close())

	reader, err := OpenPebbleReadOnly(path, 8, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	got, err := reader.Fetch(t.Context(), entry.Hash)
	require.NoError(t, err)
	require.Equal(t, entry.Data, got)
	require.Error(t, reader.StoreBatch(t.Context(), []shamap.FlushEntry{entry}))
}
