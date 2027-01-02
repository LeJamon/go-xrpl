package shamap

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/protocol"
)

func TestCleanResidencyWireLeafHitMatchesLeafSerialization(t *testing.T) {
	payload := bytes.Repeat([]byte{0xA7}, 32)
	key := [32]byte{0x55}
	for _, tc := range []struct {
		kind leafKind
		tag  protocol.WireType
	}{
		{leafAccountState, protocol.WireTypeAccountState},
		{leafTransaction, protocol.WireTypeTransaction},
		{leafTransactionWithMeta, protocol.WireTypeTransactionWithMeta},
	} {
		t.Run(leafKinds[tc.kind].label, func(t *testing.T) {
			source, err := newLeafNode(tc.kind, NewItem(key, payload))
			require.NoError(t, err)
			hash := source.Hash()
			prefix, err := source.SerializeWithPrefix()
			require.NoError(t, err)
			regular, body, err := decodeAndVerifyPrefixNodeRecord(prefix, hash)
			require.NoError(t, err)

			want := bytes.Clone(payload)
			if tc.kind != leafTransaction {
				want = append(want, key[:]...)
			}
			want = append(want, byte(tc.tag))
			encoded, err := regular.SerializeForWire()
			require.NoError(t, err)
			require.Equal(t, want, encoded)

			cache := NewCleanResidency(1<<20, nil)
			t.Cleanup(cache.Close)
			cache.insertForPolicy(cache.beginRead(), hash, body, ReadPeer)
			limit := wireNodeIDSize + len(want)
			node, hit, tooLarge := cache.lookupForPolicyBounded(hash, ReadPeer, limit-1)
			require.Nil(t, node)
			require.False(t, hit)
			require.True(t, tooLarge)
			require.Zero(t, cache.Stats().Peer.Hits)

			for range 2 {
				node, hit, tooLarge := cache.lookupForPolicyBounded(hash, ReadPeer, limit)
				require.True(t, hit)
				require.False(t, tooLarge)
				leaf := node.(*wireLeaf)
				require.Equal(t, hash, leaf.Hash())
				require.Equal(t, regular.(mapLeaf).Item().Key(), leaf.Item().Key())
				size, err := wireNodeSize(leaf)
				require.NoError(t, err)
				require.Equal(t, limit, size)
				gotPrefix, err := leaf.SerializeWithPrefix()
				require.NoError(t, err)
				require.Equal(t, prefix, gotPrefix)
				wire, err := leaf.SerializeForWire()
				require.NoError(t, err)
				require.Equal(t, want, wire)
				wire[0] ^= 0xff
				wire[len(wire)-1] ^= 0xff
			}
		})
	}
}

func TestCleanResidencyWireLeafRejectsShortPayload(t *testing.T) {
	cache := NewCleanResidency(1<<20, nil)
	t.Cleanup(cache.Close)
	body := prefixNodeBody{
		kind:    storedAccountState,
		payload: bytes.Repeat([]byte{0xA7}, 11),
		key:     [32]byte{0x55},
	}
	hash := [32]byte{0x66}
	cache.insertForPolicy(cache.beginRead(), hash, body, ReadPeer)
	wireBytes, err := wireSizeForPrefixBody(body)
	require.NoError(t, err)

	node, hit, tooLarge := cache.lookupForPolicyBounded(hash, ReadPeer, wireNodeIDSize+wireBytes)
	require.Nil(t, node)
	require.False(t, hit)
	require.False(t, tooLarge)
	require.Zero(t, cache.Stats().Peer.Hits)
}
