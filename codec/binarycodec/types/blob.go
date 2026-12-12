//revive:disable:var-naming
package types

import (
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/LeJamon/go-xrpl/protocol"
)

// ErrNoLengthPrefix error is raised when no length prefix size is given.
var ErrNoLengthPrefix = errors.New("no length prefix size given")

// Blob struct is used for manipulating hexadecimal data.
type Blob struct{}

// FromJSON method for Blob converts a hexadecimal string from JSON to a byte array.
func (b *Blob) FromJSON(json any) ([]byte, error) {
	s, ok := json.(string)
	if !ok {
		return nil, fmt.Errorf("blob: expected a hex string but got %T", json)
	}
	if len(s)%2 != 0 {
		s = "0" + s
	}
	v, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return v, nil
}

// ToJSON method for Blob reads a certain number of bytes from a BinaryParser
// and converts it into a hexadecimal string.
// It returns an error if no length prefix is specified or if the read operation fails.
func (b *Blob) ToJSON(p *serdes.BinaryParser, opts ...int) (any, error) {
	// If no length prefix is specified, return an error.
	if opts == nil {
		return nil, ErrNoLengthPrefix
	}
	// Read the specified number of bytes.
	// If the read operation fails, return an error.
	val, err := p.ReadBytes(opts[0])
	if err != nil {
		return nil, err
	}
	// Convert the bytes to a hexadecimal string and return it.
	return protocol.UpperHex(val), nil
}
