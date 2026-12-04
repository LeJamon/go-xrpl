package handlers

import "encoding/hex"

// parseBaseUintHex reads a size-byte value like rippled base_uint parseHex
// (base_uint.h parseFromStringView): "0" is the zero value, anything else
// must be exactly 2*size hex digits.
func parseBaseUintHex(value string, size int) ([]byte, bool) {
	if value == "0" {
		return make([]byte, size), true
	}
	if len(value) != 2*size {
		return nil, false
	}
	decoded, err := hex.DecodeString(value)
	if err != nil {
		return nil, false
	}
	return decoded, true
}

func parseUint192Hex(value string) ([24]byte, bool) {
	var id [24]byte
	decoded, ok := parseBaseUintHex(value, len(id))
	if !ok {
		return id, false
	}
	copy(id[:], decoded)
	return id, true
}

func parseUint256Hex(value string) ([32]byte, bool) {
	var key [32]byte
	decoded, ok := parseBaseUintHex(value, len(key))
	if !ok {
		return key, false
	}
	copy(key[:], decoded)
	return key, true
}
