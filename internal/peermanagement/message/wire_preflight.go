package message

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	maxWireDepth        = 100
	maxTagOrLengthBytes = 5
	maxUnknownFields    = 16
	maxTransactions     = 10_000
	// The wire envelope is twice the semantic reply cap. Queries are rejected
	// at the semantic cap after decoding so their subtype-specific charge can
	// be selected; replies use their own acquisition cap.
	maxGetObjects      = 2 * 12_288
	maxGetLedgerNodes  = 12_288
	maxLedgerDataNodes = 12_288
	maxEndpoints       = 1_023
	maxValidatorBlobs  = 5
)

var (
	ErrWireLimit     = errors.New("protobuf wire resource limit")
	ErrMalformedWire = errors.New("malformed protobuf wire")
)

type WireLimitReason string

const (
	WireLimitDepth          WireLimitReason = "nesting-depth"
	WireLimitFieldCount     WireLimitReason = "field-count"
	WireLimitTransactions   WireLimitReason = "transactions"
	WireLimitGetObjects     WireLimitReason = "get-objects"
	WireLimitGetLedger      WireLimitReason = "get-ledger-nodes"
	WireLimitLedgerData     WireLimitReason = "ledger-data-nodes"
	WireLimitEndpoints      WireLimitReason = "endpoints"
	WireLimitValidatorBlobs WireLimitReason = "validator-blobs"
	WireLimitProofPath      WireLimitReason = "proof-path"
	WireLimitEntrySize      WireLimitReason = "entry-size"
)

type WireLimitError struct {
	Reason   WireLimitReason
	Limit    int
	Observed int
}

func (e *WireLimitError) Error() string {
	return fmt.Sprintf("%s: %s: got %d, limit %d", ErrWireLimit, e.Reason, e.Observed, e.Limit)
}

func (e *WireLimitError) Unwrap() error {
	return ErrWireLimit
}

func (e *WireLimitError) Unverified() bool {
	return e.Reason == WireLimitDepth
}

// collectionLimit bounds the element count of one repeated root message
// field.
type collectionLimit struct {
	field  protowire.Number
	reason WireLimitReason
	max    int
}

// maxCollectionLimits is the most collection limits one type may declare.
const maxCollectionLimits = 2

var wireDescriptors = func() (descriptors [len(codecs)]protoreflect.MessageDescriptor) {
	for msgType, codec := range codecs {
		if codec != nil {
			descriptors[msgType] = codec.newProto().ProtoReflect().Descriptor()
		}
	}
	return descriptors
}()

type wireScanState struct {
	msgType          MessageType
	collections      []collectionLimit
	collectionCounts [maxCollectionLimits]int
	wirePayloadInfo
	validateRequired bool
	missingRequired  error

	getLedgerNodes int
}

func Preflight(msgType MessageType, data []byte) error {
	_, err := scanWirePayload(msgType, data, false)
	return err
}

// ValidatePayload checks framing and proto2 initialization without decoding the message into memory.
func ValidatePayload(msgType MessageType, data []byte) error {
	_, err := scanWirePayload(msgType, data, true)
	return err
}

// ValidateLedgerData returns the hash of a local transaction-set reply, if
// present, so the peer can match it before queuing the frame for decoding.
func ValidateLedgerData(data []byte) (txSetHash []byte, err error) {
	info, err := scanWirePayload(TypeLedgerData, data, true)
	if err != nil {
		return nil, err
	}
	if info.ledgerType == LedgerInfoTsCandidate && info.ledgerSeq == 0 &&
		len(info.ledgerHash) == 32 && info.hasNodes && !info.hasCookie {
		return info.ledgerHash, nil
	}
	return nil, nil
}

type wirePayloadInfo struct {
	manifestCount int
	ledgerHash    []byte
	ledgerSeq     uint32
	ledgerType    LedgerInfoType
	hasNodes      bool
	hasCookie     bool
}

func scanWirePayload(
	msgType MessageType,
	data []byte,
	validateRequired bool,
) (wirePayloadInfo, error) {
	codec, ok := codecFor(msgType)
	if !ok {
		return wirePayloadInfo{}, fmt.Errorf("unknown message type: %d", msgType)
	}
	descriptor := wireDescriptors[msgType]
	state := wireScanState{
		msgType:          msgType,
		collections:      codec.collections,
		validateRequired: validateRequired,
	}
	consumed, err := state.scanMessage(data, descriptor, 1)
	if err != nil {
		return wirePayloadInfo{}, err
	}
	if consumed != len(data) {
		return wirePayloadInfo{}, malformedWire(consumed, "unexpected end group")
	}
	return state.wirePayloadInfo, state.missingRequired
}

func (s *wireScanState) scanMessage(
	data []byte,
	descriptor protoreflect.MessageDescriptor,
	depth int,
) (int, error) {
	var singular uint64
	unknown := 0
	limit := maxUnknownFields
	if depth > 1 && s.msgType == TypeManifests {
		limit = 0
	}
	required, err := newRequiredFieldSet(descriptor, s.validateRequired)
	if err != nil {
		return 0, err
	}
	for offset := 0; offset < len(data); {
		fieldOffset := offset
		number, wireType, tagLen := protowire.ConsumeTag(data[offset:])
		if tagLen < 0 || tagLen > maxTagOrLengthBytes || number < protowire.MinValidNumber || number > protowire.MaxValidNumber {
			return 0, malformedWire(fieldOffset, "invalid tag")
		}
		offset += tagLen

		var field protoreflect.FieldDescriptor
		if descriptor != nil {
			field = descriptor.Fields().ByNumber(number)
		}
		if wireType == protowire.StartGroupType {
			return 0, wireLimit(WireLimitFieldCount, limit, limit+1)
		}
		if depth == 1 {
			if err := s.countEntry(field, wireType); err != nil {
				return 0, err
			}
		}
		value := data[offset:]
		valueLen, err := s.scanValue(value, field, wireType, depth)
		if err != nil {
			return 0, malformedWireAt(err, fieldOffset)
		}
		known := field != nil && fieldWireType(field) == wireType
		if known && field.Kind() == protoreflect.EnumKind {
			enum, _ := protowire.ConsumeVarint(value)
			known = field.Enum().Values().ByNumber(protoreflect.EnumNumber(enum)) != nil
		}
		repeat := false
		if known && !field.IsList() {
			bit := uint64(1) << uint(field.Index())
			repeat = singular&bit != 0
			singular |= bit
		}
		if !known || repeat {
			unknown++
			if unknown > limit {
				return 0, wireLimit(WireLimitFieldCount, limit, unknown)
			}
		}
		if depth == 1 && known {
			s.observeRootField(number, value)
		}
		required.observe(field, wireType, value)
		offset += valueLen
	}
	// Required fields are checked by the protobuf parse after the wire limits.
	if s.missingRequired == nil {
		s.missingRequired = required.check()
	}
	return len(data), nil
}

func (s *wireScanState) scanValue(
	data []byte,
	field protoreflect.FieldDescriptor,
	wireType protowire.Type,
	depth int,
) (int, error) {
	switch wireType {
	case protowire.VarintType:
		_, n := protowire.ConsumeVarint(data)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		return n, nil
	case protowire.Fixed32Type:
		if len(data) < 4 {
			return 0, errors.New("truncated fixed32")
		}
		return 4, nil
	case protowire.Fixed64Type:
		if len(data) < 8 {
			return 0, errors.New("truncated fixed64")
		}
		return 8, nil
	case protowire.BytesType:
		value, n := protowire.ConsumeBytes(data)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		if n-len(value) > maxTagOrLengthBytes {
			return 0, errors.New("invalid length")
		}
		if depth == 1 && field != nil {
			minimum := 0
			switch {
			case s.msgType == TypeManifests && field.Number() == 1:
				minimum = 53
			case s.msgType == TypeReplayDeltaResponse && field.Number() == 3:
				minimum = 48
			}
			if len(value) < minimum {
				return 0, wireLimit(WireLimitEntrySize, minimum, len(value))
			}
		}
		if field != nil && field.Kind() == protoreflect.MessageKind {
			if depth >= maxWireDepth {
				return 0, wireLimit(WireLimitDepth, maxWireDepth, depth+1)
			}
			if _, err := s.scanMessage(value, field.Message(), depth+1); err != nil {
				return 0, err
			}
		}
		return n, nil
	default:
		return 0, errors.New("invalid wire type")
	}
}

func (s *wireScanState) observeRootField(number protowire.Number, value []byte) {
	if s.msgType == TypeManifests && number == 1 {
		s.manifestCount++
	}
	if s.msgType != TypeLedgerData {
		return
	}
	switch number {
	case 1:
		s.ledgerHash, _ = protowire.ConsumeBytes(value)
	case 2:
		seq, _ := protowire.ConsumeVarint(value)
		s.ledgerSeq = uint32(seq)
	case 3:
		kind, _ := protowire.ConsumeVarint(value)
		s.ledgerType = LedgerInfoType(kind)
	case 4:
		s.hasNodes = true
	case 5:
		s.hasCookie = true
	}
}

// countEntry counts a capped repeated root field at its tag, so an entry past
// the cap is rejected before the bytes after it are read.
func (s *wireScanState) countEntry(field protoreflect.FieldDescriptor, wireType protowire.Type) error {
	if field == nil || !field.IsList() || wireType != protowire.BytesType {
		return nil
	}
	if s.msgType == TypeGetLedger && field.Number() == 5 {
		s.getLedgerNodes++
		if s.getLedgerNodes > maxGetLedgerNodes {
			return wireLimit(WireLimitGetLedger, maxGetLedgerNodes, s.getLedgerNodes)
		}
	}
	for i, limit := range s.collections {
		if limit.field != field.Number() {
			continue
		}
		s.collectionCounts[i]++
		count := s.collectionCounts[i]
		if count > limit.max {
			return wireLimit(limit.reason, limit.max, count)
		}
		return nil
	}
	return nil
}

type requiredFieldSet struct {
	descriptor protoreflect.MessageDescriptor
	numbers    protoreflect.FieldNumbers
	seen       uint64
}

func newRequiredFieldSet(descriptor protoreflect.MessageDescriptor, enabled bool) (requiredFieldSet, error) {
	if !enabled || descriptor == nil {
		return requiredFieldSet{}, nil
	}
	numbers := descriptor.RequiredNumbers()
	if numbers.Len() > 64 {
		return requiredFieldSet{}, fmt.Errorf("message %s declares %d required fields; wire admission supports at most 64", descriptor.FullName(), numbers.Len())
	}
	return requiredFieldSet{descriptor: descriptor, numbers: numbers}, nil
}

func (r *requiredFieldSet) observe(
	field protoreflect.FieldDescriptor,
	wireType protowire.Type,
	data []byte,
) {
	if field == nil || r.numbers == nil || field.Cardinality() != protoreflect.Required {
		return
	}
	if fieldWireType(field) != wireType {
		return
	}
	if field.Kind() == protoreflect.EnumKind {
		value, _ := protowire.ConsumeVarint(data)
		if field.Enum().Values().ByNumber(protoreflect.EnumNumber(value)) == nil {
			return
		}
	}
	for i := 0; i < r.numbers.Len(); i++ {
		if r.numbers.Get(i) == field.Number() {
			r.seen |= uint64(1) << uint(i)
			return
		}
	}
}

func (r *requiredFieldSet) check() error {
	if r.numbers == nil {
		return nil
	}
	for i := 0; i < r.numbers.Len(); i++ {
		if r.seen&(uint64(1)<<uint(i)) == 0 {
			field := r.descriptor.Fields().ByNumber(r.numbers.Get(i))
			return fmt.Errorf("%w: missing required field %s", ErrMalformedWire, field.FullName())
		}
	}
	return nil
}

func fieldWireType(field protoreflect.FieldDescriptor) protowire.Type {
	switch field.Kind() {
	case protoreflect.BoolKind,
		protoreflect.EnumKind,
		protoreflect.Int32Kind,
		protoreflect.Int64Kind,
		protoreflect.Sint32Kind,
		protoreflect.Sint64Kind,
		protoreflect.Uint32Kind,
		protoreflect.Uint64Kind:
		return protowire.VarintType
	case protoreflect.Fixed32Kind,
		protoreflect.FloatKind,
		protoreflect.Sfixed32Kind:
		return protowire.Fixed32Type
	case protoreflect.Fixed64Kind,
		protoreflect.DoubleKind,
		protoreflect.Sfixed64Kind:
		return protowire.Fixed64Type
	case protoreflect.StringKind,
		protoreflect.BytesKind,
		protoreflect.MessageKind:
		return protowire.BytesType
	case protoreflect.GroupKind:
		return protowire.StartGroupType
	default:
		return protowire.Type(-1)
	}
}

func wireLimit(reason WireLimitReason, limit, observed int) error {
	return &WireLimitError{Reason: reason, Limit: limit, Observed: observed}
}

func malformedWire(offset int, reason string) error {
	return fmt.Errorf("%w at byte %d: %s", ErrMalformedWire, offset, reason)
}

func malformedWireAt(err error, offset int) error {
	if errors.Is(err, ErrWireLimit) || errors.Is(err, ErrMalformedWire) {
		return err
	}
	return malformedWire(offset, err.Error())
}
