package serdes

import (
	"errors"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
)

var (
	// ErrLengthPrefixTooLong is returned when the length of the value exceeds 918744 bytes.
	ErrLengthPrefixTooLong = errors.New("length of value must not exceed 918744 bytes of data")
)

// BinarySerializer serializes field instances and their values into binary format.
type BinarySerializer struct {
	sink         []byte
	fieldIDCodec *FieldIDCodec
}

// NewBinarySerializer creates a BinarySerializer with the provided FieldIDCodec.
func NewBinarySerializer(fieldIDCodec *FieldIDCodec) *BinarySerializer {
	return &BinarySerializer{
		fieldIDCodec: fieldIDCodec,
	}
}

func (s *BinarySerializer) put(v []byte) {
	s.sink = append(s.sink, v...)
}

// Bytes returns the serialized binary data accumulated in the serializer.
// The returned slice aliases the serializer's internal buffer; callers must
// not mutate it or retain it across further writes.
func (s *BinarySerializer) Bytes() []byte {
	return s.sink
}

// WriteFieldAndValue serializes a field instance and its value into binary format and writes it to the sink.
func (s *BinarySerializer) WriteFieldAndValue(fi definitions.FieldInstance, value []byte) error {
	var err error
	s.sink, err = s.fieldIDCodec.appendFieldID(s.sink, fi.FieldName)
	if err != nil {
		return err
	}

	if fi.IsVLEncoded {
		s.sink, err = appendVariableLength(s.sink, len(value))
		if err != nil {
			return err
		}
	}

	s.put(value)

	if fi.Type == "STObject" {
		s.put([]byte{0xE1})
	}
	return nil
}

func appendVariableLength(dst []byte, length int) ([]byte, error) {
	if length < 0 {
		return dst, ErrLengthPrefixTooLong
	}
	if length <= 192 {
		return append(dst, byte(length)), nil
	}
	if length <= 12480 {
		length -= 193
		b1 := byte((length >> 8) + 193)
		b2 := byte((length & 0xFF))
		return append(dst, b1, b2), nil
	}
	if length <= 918744 {
		length -= 12481
		b1 := byte((length >> 16) + 241)
		b2 := byte((length >> 8) & 0xFF)
		b3 := byte(length & 0xFF)
		return append(dst, b1, b2, b3), nil
	}
	return dst, ErrLengthPrefixTooLong
}
