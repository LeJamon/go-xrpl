package shamap

import (
	"bytes"
	"runtime"
	"sync/atomic"
	"testing"
)

type cleanResidencyHitBenchmarkCase struct {
	hash [32]byte
	body prefixNodeBody
}

func cleanResidencyHitBenchmarkCases(b *testing.B) []cleanResidencyHitBenchmarkCase {
	b.Helper()
	result := make([]cleanResidencyHitBenchmarkCase, 0, 32)
	for i := 0; i < cap(result); i++ {
		key := [32]byte{byte(i + 1), 0x11}
		payload := bytes.Repeat([]byte{byte(i + 3)}, 256)
		leaf, err := newAccountStateLeafNode(NewItem(key, payload))
		if err != nil {
			b.Fatal(err)
		}
		data, err := leaf.SerializeWithPrefix()
		if err != nil {
			b.Fatal(err)
		}
		body, err := decodePrefixBody(data)
		if err != nil {
			b.Fatal(err)
		}
		result = append(result, cleanResidencyHitBenchmarkCase{hash: leaf.Hash(), body: body})
	}
	return result
}

func BenchmarkCleanResidencyHit(b *testing.B) {
	cases := cleanResidencyHitBenchmarkCases(b)
	for _, parallel := range []bool{false, true} {
		name := "serial"
		if parallel {
			name = "parallel"
		}
		b.Run(name, func(b *testing.B) {
			cache := NewCleanResidency(1<<20, nil)
			b.Cleanup(cache.Close)
			for _, item := range cases {
				cache.insert(item.hash, item.body)
			}
			b.ReportAllocs()
			b.ResetTimer()
			if parallel {
				var next atomic.Uint64
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						index := int(next.Add(1)-1) % len(cases)
						node, ok := cache.lookup(cases[index].hash)
						if !ok {
							b.Fatal("clean residency hit was not found")
						}
						runtime.KeepAlive(node)
					}
				})
				return
			}
			for i := 0; i < b.N; i++ {
				node, ok := cache.lookup(cases[i%len(cases)].hash)
				if !ok {
					b.Fatal("clean residency hit was not found")
				}
				runtime.KeepAlive(node)
			}
		})
	}
}
