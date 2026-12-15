package shamap

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkCleanResidencyHit(b *testing.B) {
	cache := NewCleanResidency(1<<20, nil)
	b.Cleanup(cache.Close)
	var hashes [32][32]byte
	for i := range hashes {
		leaf, err := newAccountStateLeafNode(NewItem([32]byte{byte(i + 1)}, bytes.Repeat([]byte{0xA7}, 256)))
		require.NoError(b, err)
		data, err := leaf.SerializeWithPrefix()
		require.NoError(b, err)
		hashes[i] = leaf.Hash()
		_, body, err := decodeAndVerifyPrefixNodeRecord(data, hashes[i])
		require.NoError(b, err)
		cache.insert(hashes[i], body)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, ok := cache.lookup(hashes[i]); !ok {
				b.Error("unexpected cache miss")
				return
			}
			i = (i + 1) % len(hashes)
		}
	})
}
