// Package serdes provides utilities to parse and serialize XRPL binary data fields.
package serdes

import (
	"errors"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
)

var (
	// ErrParserOutOfBound is returned when the parser is out of bounds.
	ErrParserOutOfBound = errors.New("parser out of bounds")
	// ErrInvalidTypecode is returned when the typecode is invalid.
	ErrInvalidTypecode = errors.New("invalid typecode")
	// ErrInvalidFieldcode is returned when the fieldcode is invalid.
	ErrInvalidFieldcode = errors.New("invalid fieldcode")
	// ErrInvalidVLPrefix is returned when a variable-length prefix starts with
	// the reserved byte 0xFF, which rippled rejects (Serializer.cpp, "b1>254").
	ErrInvalidVLPrefix = errors.New("invalid variable length prefix")
	// ErrVariableLengthTooLong is returned when a variable-length prefix
	// decodes to a payload length the encoder cannot emit.
	ErrVariableLengthTooLong = errors.New("variable length exceeds 918744 bytes")
)

// BinaryParser parses binary-encoded XRPL data into field instances based on definitions.
type BinaryParser struct {
	data                []byte
	definitions         *definitions.Definitions
	allowOverCap        bool
	preserveRawMPT      bool
	numericUnknownEnums bool
}

// NewBinaryParser returns a new BinaryParser initialized with the given data.
func NewBinaryParser(d []byte, definitions *definitions.Definitions) *BinaryParser {
	return &BinaryParser{
		data:        d,
		definitions: definitions,
	}
}

// NewBinaryParserAllowOverCap retains wire-only XRP and MPT values when decoding transactions.
func NewBinaryParserAllowOverCap(d []byte, definitions *definitions.Definitions) *BinaryParser {
	return &BinaryParser{
		data:           d,
		definitions:    definitions,
		allowOverCap:   true,
		preserveRawMPT: true,
	}
}

// NewBinaryParserPreserveRawMPT preserves legacy token amounts in stored ledger data.
func NewBinaryParserPreserveRawMPT(d []byte, definitions *definitions.Definitions) *BinaryParser {
	return &BinaryParser{data: d, definitions: definitions, preserveRawMPT: true}
}

// PreservesRawMPT reports whether MPT wire magnitudes and signed zero survive decoding.
func (p *BinaryParser) PreservesRawMPT() bool {
	return p.preserveRawMPT
}

// AllowsOverCap reports whether the parser accepts XRP above the supply cap.
func (p *BinaryParser) AllowsOverCap() bool {
	return p.allowOverCap
}

// NewGenericObjectParser retains wire amounts and numeric codes without a registered name.
func NewGenericObjectParser(data []byte, definitions *definitions.Definitions) *BinaryParser {
	p := NewBinaryParserAllowOverCap(data, definitions)
	p.numericUnknownEnums = true
	return p
}

// NumericUnknownEnums reports whether unregistered field codes stay numeric in JSON.
func (p *BinaryParser) NumericUnknownEnums() bool {
	return p.numericUnknownEnums
}

// ReadField reads the next field in the data.
// It reads the field's header, fetches the field's name based on its header,
// and then gets the FieldInstance for that field name.
func (p *BinaryParser) ReadField() (*definitions.FieldInstance, error) {
	fh, err := p.readFieldHeader()
	if err != nil {
		return nil, err
	}
	fn, err := p.definitions.FieldNameByHeader(*fh)
	if err != nil {
		return nil, err
	}
	f, err := p.definitions.FieldInstanceByName(fn)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// readFieldHeader reads the header of the next field in the data.
func (p *BinaryParser) readFieldHeader() (*definitions.FieldHeader, error) {
	// Read the first byte of the field header
	typeCode, err := p.ReadByte()
	if err != nil {
		return nil, err
	}

	// The field code is the last 4 bits of the first byte
	fieldCode := typeCode & 15
	typeCode >>= 4

	// Read the type code if it's not in the first byte
	if typeCode == 0 {
		typeCode, err = p.ReadByte()
		if err != nil {
			return nil, err
		}
		if typeCode == 0 || typeCode < 16 {
			return nil, ErrInvalidTypecode
		}
	}

	// Read the field code if it's not in the first byte
	if fieldCode == 0 {
		fieldCode, err = p.ReadByte()
		if err != nil {
			return nil, err
		}
		if fieldCode == 0 || fieldCode < 16 {
			return nil, ErrInvalidFieldcode
		}
	}

	return &definitions.FieldHeader{
		TypeCode:  int32(typeCode),
		FieldCode: int32(fieldCode),
	}, nil
}

// ReadByte reads the next byte in the data.
// It returns an error if no more data is available.
func (p *BinaryParser) ReadByte() (byte, error) {
	if len(p.data) < 1 {
		return 0, ErrParserOutOfBound
	}
	b := p.data[0]
	p.data = p.data[1:]
	return b, nil
}

// Peek returns the next byte in the data without advancing the read cursor.
// It returns an error if no more data is available.
func (p *BinaryParser) Peek() (byte, error) {
	if len(p.data) < 1 {
		return 0, ErrParserOutOfBound
	}
	return p.data[0], nil
}

// ReadBytes reads the next n bytes in the data.
// It returns an error if fewer than n bytes are available.
// The returned slice is a copy; the parser's backing buffer is never aliased.
func (p *BinaryParser) ReadBytes(n int) ([]byte, error) {
	if n < 0 {
		return nil, ErrParserOutOfBound
	}
	if len(p.data) < n {
		return nil, ErrParserOutOfBound
	}
	out := make([]byte, n)
	copy(out, p.data[:n])
	p.data = p.data[n:]
	return out, nil
}

// HasMore returns true if there is more data to read, and false otherwise.
func (p *BinaryParser) HasMore() bool {
	return len(p.data) != 0
}

// Remaining reports the number of unread bytes still in the parser. Used by
// callers that drive a sub-parser over a slice and need to know how much was
// consumed so they can advance their own cursor.
func (p *BinaryParser) Remaining() int {
	return len(p.data)
}

// ReadVariableLength reads a variable-length field from the binary data
// and returns the length as an integer. The length is determined by
// 1 to 3 bytes length prefix according to XRPL documentation. The lead
// byte 0xFF is reserved and rejected, as in rippled.
func (p *BinaryParser) ReadVariableLength() (int, error) {
	b1, err := p.ReadByte()
	if err != nil {
		return 0, err
	}
	switch {
	case b1 <= 192:
		return int(b1), nil
	case b1 <= 240:
		b2, err := p.ReadByte()
		if err != nil {
			return 0, err
		}
		return 193 + ((int(b1) - 193) * 256) + int(b2), nil
	case b1 <= 254:
		b2, err := p.ReadByte()
		if err != nil {
			return 0, err
		}
		b3, err := p.ReadByte()
		if err != nil {
			return 0, err
		}
		length := 12481 + ((int(b1) - 241) * 65536) + (int(b2) * 256) + int(b3)
		if length > 918744 {
			return 0, ErrVariableLengthTooLong
		}
		return length, nil
	default:
		return 0, ErrInvalidVLPrefix
	}
}
