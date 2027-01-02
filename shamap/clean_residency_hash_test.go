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

func TestCleanResidencyLeafHits(t *testing.T) {
	payload := bytes.Repeat([]byte{0xA7}, 64)
	for _, kind := range []leafKind{leafAccountState, leafTransaction, leafTransactionWithMeta} {
		t.Run(leafKinds[kind].label, func(t *testing.T) {
			leaf, err := newLeafNode(kind, NewItem([32]byte{0x42}, payload))
			require.NoError(t, err)
			data, err := leaf.SerializeWithPrefix()
			require.NoError(t, err)
			hash := leaf.Hash()
			verified, body, err := decodeAndVerifyPrefixNodeRecord(data, hash)
			require.NoError(t, err)
			wire, err := verified.SerializeForWire()
			require.NoError(t, err)

			cache := NewCleanResidency(1<<20, nil)
			t.Cleanup(cache.Close)
			cache.insert(hash, body)
			for range 2 {
				node, ok := cache.lookup(hash)
				require.True(t, ok)
				got := node.(*leafNode)
				require.False(t, got.IsDirty())
				require.Equal(t, hash, got.Hash())
				require.Equal(t, verified.(*leafNode).Item().Key(), got.Item().Key())
				encoded, err := got.SerializeForWire()
				require.NoError(t, err)
				require.Equal(t, wire, encoded)
				got.item.data[0] ^= 0xff
			}

			data[4] ^= 0xff
			_, _, err = decodeAndVerifyPrefixNodeRecord(data, hash)
			require.ErrorIs(t, err, ErrInvalidNodeData)
		})
	}
}
