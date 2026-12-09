package protocol

import "strings"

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
		sb.Write(AppendUpperHex(chunk[:0], b[:n]))
		b = b[n:]
	}
	return sb.String()
}

// AppendUpperHex appends the uppercase hexadecimal encoding of src to dst and
// returns the extended buffer.
func AppendUpperHex(dst, src []byte) []byte {
	for _, v := range src {
		dst = append(dst, upperHexDigits[v>>4], upperHexDigits[v&0x0f])
	}
	return dst
}
