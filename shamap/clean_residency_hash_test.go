package shamap

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCleanResidencyReusesVerifiedInnerHash(t *testing.T) {
	source := New(TypeState)
	require.NoError(t, source.Put([32]byte{0x12}, bytes.Repeat([]byte{0xA5}, 32)))
	data, err := source.tree.root.SerializeWithPrefix()
	require.NoError(t, err)
	storedHash := source.tree.root.Hash()
	_, body, err := decodeAndVerifyPrefixNodeRecord(data, storedHash)
	require.NoError(t, err)

	cache := NewCleanResidency(1<<20, nil)
	t.Cleanup(cache.Close)
	cache.insert(storedHash, body)

	node, ok := cache.lookup(storedHash)
	require.True(t, ok)
	inner, ok := node.(*innerNode)
	require.True(t, ok)
	require.Equal(t, storedHash, inner.Hash())
	require.Equal(t, uint16(1)<<1, inner.isBranch)
	require.Zero(t, loadedChildCount(inner))
	wantHashes := inner.hashes
	inner.mu.Lock()
	inner.hashes[1][0] ^= 0xff
	inner.mu.Unlock()

	next, ok := cache.lookup(storedHash)
	require.True(t, ok)
	nextInner, ok := next.(*innerNode)
	require.True(t, ok)
	require.NotSame(t, inner, nextInner)
	require.Equal(t, wantHashes, nextInner.hashes)
}

func TestCleanResidencyMalformedInnerRecordStillFailsMaterialization(t *testing.T) {
	entry := &cleanResidencyEntry{
		hash: [32]byte{0xAB},
		body: prefixNodeBody{kind: storedInner, payload: make([]byte, BranchFactor*32-1)},
	}
	_, err := entry.materialize()
	require.Error(t, err)
}

func TestCleanResidencyDoesNotReuseZeroHashForNonEmptyInner(t *testing.T) {
	source := New(TypeState)
	require.NoError(t, source.Put([32]byte{0x12}, bytes.Repeat([]byte{0xA5}, 32)))
	data, err := source.tree.root.SerializeWithPrefix()
	require.NoError(t, err)
	body, err := decodePrefixBody(data)
	require.NoError(t, err)

	node, err := (&cleanResidencyEntry{body: body}).materialize()
	require.NoError(t, err)
	require.Equal(t, source.tree.root.Hash(), node.Hash())
}
