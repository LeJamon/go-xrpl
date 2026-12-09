package protocol

import (
	"encoding/hex"
	"strings"
	"testing"
)

func oracleUpperHex(b []byte) string {
	return strings.ToUpper(hex.EncodeToString(b))
}

func TestUpperHex(t *testing.T) {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	tests := []struct {
		name string
		in   []byte
		want string
	}{
		{"nil", nil, ""},
		{"empty", []byte{}, ""},
		{"single", []byte{0xab}, "AB"},
		{"digits only", []byte{0x01, 0x23, 0x45}, "012345"},
		{"mixed", []byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0x9f}, "DEADBEEF009F"},
		{"every byte", all, oracleUpperHex(all)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UpperHex(tt.in); got != tt.want {
				t.Errorf("UpperHex(%x) = %q, want %q", tt.in, got, tt.want)
			}
			if got := string(AppendUpperHex([]byte("x"), tt.in)); got != "x"+tt.want {
				t.Errorf("AppendUpperHex(%x) = %q, want %q", tt.in, got, "x"+tt.want)
			}
		})
	}
}

func TestAppendUpperHexOverlap(t *testing.T) {
	for _, tt := range []struct {
		name        string
		prefix, cap int
		offset      int
	}{
		{"same start", 0, 12, 0},
		{"source inside prefix", 4, 12, 1},
		{"source crosses prefix", 3, 12, 2},
		{"source inside output", 2, 12, 4},
		{"destination grows", 2, 4, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buf := []byte{0xfa, 0xce, 0x01, 0xab, 0xcd, 0x09, 0xff, 0xee, 0, 0, 0, 0}
			dst := buf[:tt.prefix:tt.cap]
			src := buf[tt.offset : tt.offset+3]
			want := string(dst) + oracleUpperHex(src)
			if got := string(AppendUpperHex(dst, src)); got != want {
				t.Errorf("AppendUpperHex = %q, want %q", got, want)
			}
		})
	}
}

func TestUpperHexAllocations(t *testing.T) {
	b := make([]byte, 32)
	if n := testing.AllocsPerRun(100, func() { _ = UpperHex(b) }); n != 1 {
		t.Errorf("UpperHex allocations = %v, want 1", n)
	}
	if n := testing.AllocsPerRun(100, func() { _ = UpperHex(nil) }); n != 0 {
		t.Errorf("UpperHex(nil) allocations = %v, want 0", n)
	}
	dst := make([]byte, 0, 64)
	if n := testing.AllocsPerRun(100, func() { _ = AppendUpperHex(dst, b) }); n != 0 {
		t.Errorf("AppendUpperHex allocations = %v, want 0", n)
	}
}

func FuzzUpperHex(f *testing.F) {
	f.Add([]byte(nil))
	f.Add([]byte{0x00, 0x0a, 0xa0, 0xff})
	f.Add(make([]byte, 32))
	f.Fuzz(func(t *testing.T, b []byte) {
		want := oracleUpperHex(b)
		if got := UpperHex(b); got != want {
			t.Fatalf("UpperHex(%x) = %q, want %q", b, got, want)
		}
		if got := string(AppendUpperHex(nil, b)); got != want {
			t.Fatalf("AppendUpperHex(nil, %x) = %q, want %q", b, got, want)
		}
	})
}

func BenchmarkUpperHex(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"Hash160", 20}, {"Hash256", 32}, {"PublicKey", 33}, {"Signature", 72}, {"Blob1K", 1024}} {
		in := make([]byte, size.n)
		for i := range in {
			in[i] = byte(i*37 + 11)
		}
		b.Run(size.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = UpperHex(in)
			}
		})
	}
}
