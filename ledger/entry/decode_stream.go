package entry

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/protocol"
)

// streamReader is a zero-allocation cursor over an XRPL binary blob. It is
// the minimum surface needed by the per-entry-type streaming decoders: read
// the field header (typeCode, fieldCode), peek raw bytes for fixed-width
// fields, and decode VL prefixes. Unlike serdes.BinaryParser this never
// copies bytes — fixed-width readers consume sub-slices of the original blob
// in-place and translate to the canonical decoded form (uppercase hex string
// for Hash*, decimal string for XRP drops, base58 for AccountID).
type streamReader struct {
	data []byte
	pos  int
}

func newStreamReader(data []byte) *streamReader { return &streamReader{data: data} }

func (r *streamReader) hasMore() bool { return r.pos < len(r.data) }

// readFieldHeader matches the format documented at
// codec/binarycodec/serdes/binary_parser.go:readFieldHeader.
func (r *streamReader) readFieldHeader() (typeCode, fieldCode int, err error) {
	if r.pos >= len(r.data) {
		return 0, 0, errors.New("ledgerfields: out of bounds reading field header")
	}
	b := r.data[r.pos]
	r.pos++
	typeCode = int(b >> 4)
	fieldCode = int(b & 0x0F)
	if typeCode == 0 {
		if r.pos >= len(r.data) {
			return 0, 0, errors.New("ledgerfields: out of bounds reading extended typeCode")
		}
		typeCode = int(r.data[r.pos])
		r.pos++
		if typeCode < 16 {
			return 0, 0, serdes.ErrInvalidTypecode
		}
	}
	if fieldCode == 0 {
		if r.pos >= len(r.data) {
			return 0, 0, errors.New("ledgerfields: out of bounds reading extended fieldCode")
		}
		fieldCode = int(r.data[r.pos])
		r.pos++
		if fieldCode < 16 {
			return 0, 0, serdes.ErrInvalidFieldcode
		}
	}
	return typeCode, fieldCode, nil
}

func (r *streamReader) readUint16() (uint16, error) {
	if r.pos+2 > len(r.data) {
		return 0, errors.New("ledgerfields: out of bounds reading UInt16")
	}
	v := binary.BigEndian.Uint16(r.data[r.pos:])
	r.pos += 2
	return v, nil
}

func (r *streamReader) readUint32() (uint32, error) {
	if r.pos+4 > len(r.data) {
		return 0, errors.New("ledgerfields: out of bounds reading UInt32")
	}
	v := binary.BigEndian.Uint32(r.data[r.pos:])
	r.pos += 4
	return v, nil
}

func (r *streamReader) readInt32() (int32, error) {
	if r.pos+4 > len(r.data) {
		return 0, errors.New("ledgerfields: out of bounds reading Int32")
	}
	v := int32(binary.BigEndian.Uint32(r.data[r.pos:]))
	r.pos += 4
	return v, nil
}

func (r *streamReader) readUint8() (byte, error) {
	if r.pos+1 > len(r.data) {
		return 0, errors.New("ledgerfields: out of bounds reading UInt8")
	}
	v := r.data[r.pos]
	r.pos++
	return v, nil
}

// readUint64Hex reads 8 bytes and returns the lowercase hex string with no
// leading zeros — see rippled STUInt64::getJson hex branch
// (src/libxrpl/protocol/STInteger.cpp:251).
func (r *streamReader) readUint64Hex() (string, error) {
	v, err := r.readUint64Raw()
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(v, 16), nil
}

// readUint64Decimal reads 8 bytes and returns the decimal string — see
// rippled STUInt64::getJson base-10 branch
// (src/libxrpl/protocol/STInteger.cpp:248), used for SFields flagged
// sMD_BaseTen (sfMaximumAmount, sfOutstandingAmount,
// sfConfidentialOutstandingAmount, sfMPTAmount, sfLockedAmount).
func (r *streamReader) readUint64Decimal() (string, error) {
	v, err := r.readUint64Raw()
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(v, 10), nil
}

func (r *streamReader) readUint64Raw() (uint64, error) {
	if r.pos+8 > len(r.data) {
		return 0, errors.New("ledgerfields: out of bounds reading UInt64")
	}
	v := binary.BigEndian.Uint64(r.data[r.pos : r.pos+8])
	r.pos += 8
	return v, nil
}

func (r *streamReader) readHash(n int) (string, error) {
	if r.pos+n > len(r.data) {
		return "", errors.New("ledgerfields: out of bounds reading Hash")
	}
	s := protocol.UpperHex(r.data[r.pos : r.pos+n])
	r.pos += n
	return s, nil
}

// readVariableLength decodes the 1-3 byte length prefix used for AccountID
// and Blob.
func (r *streamReader) readVariableLength() (int, error) {
	b1, err := r.readUint8()
	if err != nil {
		return 0, err
	}
	switch {
	case b1 <= 192:
		return int(b1), nil
	case b1 <= 240:
		b2, err := r.readUint8()
		if err != nil {
			return 0, err
		}
		return 193 + (int(b1)-193)*256 + int(b2), nil
	case b1 <= 254:
		b2, err := r.readUint8()
		if err != nil {
			return 0, err
		}
		b3, err := r.readUint8()
		if err != nil {
			return 0, err
		}
		length := 12481 + (int(b1)-241)*65536 + int(b2)*256 + int(b3)
		if length > 918744 {
			return 0, serdes.ErrVariableLengthTooLong
		}
		return length, nil
	default:
		return 0, errors.New("ledgerfields: invalid VL prefix")
	}
}

// readAccountID reads a VL-prefixed 20-byte payload and base58-encodes it to
// the classic XRPL address — matching the value binarycodec.Decode would
// have produced.
func (r *streamReader) readAccountID() (string, error) {
	n, err := r.readVariableLength()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", nil
	}
	if r.pos+n > len(r.data) {
		return "", errors.New("ledgerfields: out of bounds reading AccountID")
	}
	s, err := addresscodec.Encode(r.data[r.pos:r.pos+n], []byte{addresscodec.AccountAddressPrefix}, addresscodec.AccountAddressLength)
	r.pos += n
	return s, err
}

// readBlobHex reads a VL-prefixed blob and returns its uppercase hex
// representation.
func (r *streamReader) readBlobHex() (string, error) {
	n, err := r.readVariableLength()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", nil
	}
	if r.pos+n > len(r.data) {
		return "", errors.New("ledgerfields: out of bounds reading Blob")
	}
	s := protocol.UpperHex(r.data[r.pos : r.pos+n])
	r.pos += n
	return s, nil
}

// AccountRoot exposes the decimal balance even when only its original wire
// representation can encode a magnitude above the XRP supply cap.
type overCapBalance struct {
	decimal string
	raw     types.RawXRPAmount
}

func (r *streamReader) readAccountBalance() (string, *overCapBalance, error) {
	sub := serdes.NewBinaryParserAllowOverCap(r.data[r.pos:], definitions.Get())
	start := sub.Remaining()
	value, err := (&types.Amount{}).ToJSON(sub)
	if err != nil {
		return "", nil, err
	}
	r.pos += start - sub.Remaining()
	switch v := value.(type) {
	case string:
		return v, nil, nil
	case types.RawXRPAmount:
		decimal := strconv.FormatUint(v.Drops, 10)
		if v.Negative {
			decimal = "-" + decimal
		}
		return decimal, &overCapBalance{decimal: decimal, raw: v}, nil
	default:
		return "", nil, errUnsupportedAmount
	}
}

func (r *streamReader) readAmountAny() (any, error) {
	return r.decodeViaCodec(&types.Amount{}, -1)
}

func (r *streamReader) readAmountAnyAllowOverCap() (any, error) {
	sub := serdes.NewBinaryParserAllowOverCap(r.data[r.pos:], definitions.Get())
	start := sub.Remaining()
	value, err := (&types.Amount{}).ToJSON(sub)
	if err != nil {
		return nil, err
	}
	r.pos += start - sub.Remaining()
	return value, nil
}

func (r *streamReader) readAmountAnyAllowRawMPT() (any, error) {
	sub := serdes.NewBinaryParserPreserveRawMPT(r.data[r.pos:], definitions.Get())
	start := sub.Remaining()
	value, err := (&types.Amount{}).ToJSON(sub)
	if err != nil {
		return nil, err
	}
	r.pos += start - sub.Remaining()
	return value, nil
}

var (
	badCurrencyBytes = []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 'X', 'R', 'P', 0, 0, 0, 0, 0}
	usdCurrencyBytes = []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 'U', 'S', 'D', 0, 0, 0, 0, 0}
)

const badCurrencyHex = "0000000000000000000000005852500000000000"

func (r *streamReader) readAmountAnyAllowBadCurrency() (any, bool, error) {
	if r.pos+types.CurrencyAmountByteLength > len(r.data) ||
		r.data[r.pos]&types.NotXRPBitMask == 0 ||
		!bytes.Equal(r.data[r.pos+8:r.pos+28], badCurrencyBytes) {
		value, err := r.readAmountAny()
		return value, false, err
	}

	amountBytes := append([]byte(nil), r.data[r.pos:r.pos+types.CurrencyAmountByteLength]...)
	copy(amountBytes[8:28], usdCurrencyBytes)
	parser := serdes.NewBinaryParser(amountBytes, definitions.Get())
	value, err := (&types.Amount{}).ToJSON(parser)
	if err != nil {
		return nil, false, err
	}
	amount, ok := value.(map[string]any)
	if !ok {
		return nil, false, errors.New("ledgerfields: badCurrency amount decoded to wrong type")
	}
	amount["currency"] = badCurrencyHex
	r.pos += types.CurrencyAmountByteLength
	return amount, true, nil
}

var errUnsupportedAmount = errors.New("ledgerfields: non-XRP amount in streaming decode")

// readVector256 reads a VL-prefixed array of 32-byte hashes and returns
// the canonical decoded form ([]string of uppercase hex hashes) that
// binarycodec.Decode would produce. Used by ledger entries that carry
// Vector256 with sMD_default (LedgerHashes.Hashes, Amendments.Amendments).
func (r *streamReader) readVector256() ([]string, error) {
	return r.readVector256Into(nil)
}

func (r *streamReader) readVector256Into(indexes *Vector256Value) ([]string, error) {
	n, err := r.readVariableLength()
	if err != nil {
		return nil, err
	}
	if n%32 != 0 {
		return nil, errors.New("ledgerfields: Vector256 length not a multiple of 32")
	}
	if r.pos+n > len(r.data) {
		return nil, errors.New("ledgerfields: out of bounds reading Vector256")
	}
	if indexes != nil {
		values := make(Vector256Value, n/32)
		for i := range values {
			copy(values[i][:], r.data[r.pos:r.pos+32])
			r.pos += 32
		}
		*indexes = values
		return nil, nil
	}
	out := make([]string, 0, n/32)
	end := r.pos + n
	for r.pos < end {
		out = append(out, protocol.UpperHex(r.data[r.pos:r.pos+32]))
		r.pos += 32
	}
	return out, nil
}

// readSTObject and readSTArray drive a sub-parser over the underlying byte
// slice via binarycodec.types and resync r.pos by how many bytes the
// sub-parser consumed. The compound types' decoders contain rippled-faithful
// recursive logic (nested STObjects, ObjectEndMarker handling, enum string
// substitution) that is not worth re-implementing inline; the cost is one
// BinaryParser allocation per compound field, paid only on ledger entries
// that carry one (AMM, SignerList, NFTokenPage, Vault, …).
func (r *streamReader) readSTObject(templateName string) (map[string]any, error) {
	// Depth 1: the object is a nested field of the entry, so the nesting-depth
	// cap counts it as one level in (STVar.cpp:122).
	v, err := r.decodeViaCodec(&types.STObject{}, 1)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("ledgerfields: STObject decode returned wrong type")
	}
	if err := validateDecodedInnerObject(templateName, m); err != nil {
		return nil, fmt.Errorf("ledgerfields: %s: %w", templateName, err)
	}
	return m, nil
}

func (r *streamReader) readSTArray(fieldName string) ([]any, error) {
	// Depth 1: the array is a nested field of the entry, so the nesting-depth
	// cap counts it as one level in (STVar.cpp:122).
	v, err := r.decodeViaCodec(&types.STArray{}, 1)
	if err != nil {
		return nil, err
	}
	a, ok := v.([]any)
	if !ok {
		return nil, errors.New("ledgerfields: STArray decode returned wrong type")
	}
	if err := validateDecodedSTArray(fieldName, a); err != nil {
		return nil, err
	}
	return a, nil
}

// readIssue reads an Issue (XRP / IOU / MPT shape, 20 / 40 / 44 bytes).
func (r *streamReader) readIssue() (any, error) {
	return r.decodeViaCodec(&types.Issue{}, -1)
}

// readXChainBridge reads an XChainBridge (two VL-prefixed door accounts, each
// followed by a 20/40-byte issue); the codec determines the length itself.
func (r *streamReader) readXChainBridge() (any, error) {
	return r.decodeViaCodec(&types.XChainBridge{}, -1)
}

// readNumber reads a 12-byte Number.
func (r *streamReader) readNumber() (any, error) {
	return r.decodeViaCodec(&types.Number{}, -1)
}

// decodeViaCodec builds a sub-parser positioned at r.pos, hands it to the
// supplied SerializedType to decode, then advances r.pos by the number of
// bytes the sub-parser consumed. vlen < 0 means "no explicit length"; the
// decoder figures out where the value ends from its own grammar (Issue uses
// internal markers, STObject/STArray scan for end markers).
func (r *streamReader) decodeViaCodec(st types.SerializedType, vlen int) (any, error) {
	sub := serdes.NewBinaryParser(r.data[r.pos:], definitions.Get())
	startRem := sub.Remaining()
	var v any
	var err error
	if vlen < 0 {
		v, err = st.ToJSON(sub)
	} else {
		v, err = st.ToJSON(sub, vlen)
	}
	if err != nil {
		return nil, err
	}
	consumed := startRem - sub.Remaining()
	r.pos += consumed
	return v, nil
}
