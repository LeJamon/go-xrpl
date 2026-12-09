package protocol

import (
	"slices"
	"strings"
)

const upperHexDigits = "0123456789ABCDEF"

// UpperHex returns the uppercase hexadecimal encoding of b, the canonical JSON
// form of Hash and Blob values. An empty or nil b yields "".
func UpperHex(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.Grow(2 * len(b))
	var chunk [128]byte
	for len(b) > 0 {
		n := min(len(b), len(chunk)/2)
		out := chunk[:2*n]
		encodeUpperHex(out, b[:n])
		sb.Write(out)
		b = b[n:]
	}
	return sb.String()
}

// AppendUpperHex appends the uppercase hexadecimal encoding of src to dst and
// returns the extended buffer. The slices may overlap.
func AppendUpperHex(dst, src []byte) []byte {
	start := len(dst)
	dst = slices.Grow(dst, 2*len(src))[:start+2*len(src)]
	out := dst[start:]
	// Stage src in the second half so forward encoding cannot overwrite unread bytes.
	input := out[len(src):]
	copy(input, src)
	encodeUpperHex(out, input)
	return dst
}

func encodeUpperHex(dst, src []byte) {
	for i, v := range src {
		dst[2*i] = upperHexDigits[v>>4]
		dst[2*i+1] = upperHexDigits[v&0x0f]
	}
}
