package adaptor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
)

// CanonicalSTValidation returns the canonical serialized validation while
// preserving the presence and values of optional fields received on the wire.
func CanonicalSTValidation(v *consensus.Validation) ([]byte, error) {
	if v == nil {
		return nil, errors.New("nil validation")
	}
	if len(v.Raw) == 0 {
		return serializeSTValidationChecked(v)
	}
	fields, err := binarycodec.DecodeBytes(v.Raw)
	if err != nil {
		return nil, fmt.Errorf("decode validation: %w", err)
	}
	canonical, err := binarycodec.EncodeBytesTrusted(fields)
	if err != nil {
		return nil, fmt.Errorf("encode validation: %w", err)
	}
	return canonical, nil
}

// XRPL SField type codes. An off-by-2 for UINT384/UINT512 would be
// latent (no validation field uses these types) but would break the
// (type<<16)|field canonical sort order for any future-added field of
// those types.
const (
	typeUINT16    = 1
	typeUINT32    = 2
	typeUINT64    = 3
	typeHash128   = 4
	typeHash256   = 5
	typeAmount    = 6
	typeBlob      = 7
	typeAccountID = 8
	typeSTObject  = 14
	typeSTArray   = 15
	typeUINT8     = 16
	typeHash160   = 17
	typePathSet   = 18
	typeVector256 = 19
	typeUINT96    = 20
	typeUINT192   = 21
	typeUINT384   = 22
	typeUINT512   = 23
)

// Known field codes within their type groups.
const (
	// UINT32 fields (type 2)
	fieldFlags          = 2
	fieldLedgerSequence = 6
	fieldCloseTime      = 7
	fieldSigningTime    = 9
	fieldLoadFee        = 24
	fieldReserveBase    = 31
	fieldReserveInc     = 32
	// SmartEscrow fee votes.
	fieldGasLimit          = 81
	fieldBytecodeSizeLimit = 82
	fieldGasPrice          = 83

	// UINT64 fields (type 3)
	fieldBaseFee       = 5
	fieldCookie        = 10
	fieldServerVersion = 11

	// Hash256 fields (type 5)
	fieldLedgerHash    = 1
	fieldConsensusHash = 23
	fieldValidatedHash = 25

	// Blob/VL fields (type 7)
	fieldSigningPubKey = 3
	fieldSignature     = 6

	// Vector256 fields (type 19).
	// sfAmendments is VECTOR256 field 3. A value of 19 would match the
	// TYPE code, not the field code — a common confusion. With the
	// wrong field code, outbound flag-ledger votes would be malformed
	// and inbound amendment votes from peers would never match the
	// parser switch.
	fieldAmendments = 3

	// Amount fields (type 6) — post-featureXRPFees fee-voting.
	fieldBaseFeeDrops          = 22
	fieldReserveBaseDrops      = 23
	fieldReserveIncrementDrops = 24
)

// Validation flags.
const (
	// vfFullValidation marks a full validation (vs. a partial one).
	vfFullValidation = 0x00000001

	// vfFullyCanonicalSig asserts the signature is in canonical form
	// (low-S, compressed pubkey). Set on every outbound validation:
	// canonicality is optional today, but the network may make it
	// mandatory, so stamping it now keeps us forward-compatible.
	vfFullyCanonicalSig = 0x80000000
)

var (
	errShortData           = errors.New("stvalidation: unexpected end of data")
	errInvalidVL           = errors.New("stvalidation: invalid VL encoding")
	errMissingFields       = errors.New("stvalidation: missing required fields")
	errDuplicateField      = errors.New("stvalidation: duplicate field")
	errUnexpectedField     = errors.New("stvalidation: unexpected field")
	errNonCanonicalFieldID = errors.New("stvalidation: non-canonical field id")
	errInvalidFieldValue   = errors.New("stvalidation: invalid field value")
	errVLEncodedTooLong    = errors.New("stvalidation: variable length exceeds 918744 bytes")
)

type validationFieldSpec struct {
	name        string
	requiredBit uint32
	defaultZero bool
}

const (
	requiredFlags uint32 = 1 << iota
	requiredLedgerHash
	requiredLedgerSequence
	requiredSigningTime
	requiredSigningPubKey
	requiredSignature

	allRequiredValidationFields = requiredFlags |
		requiredLedgerHash |
		requiredLedgerSequence |
		requiredSigningTime |
		requiredSigningPubKey |
		requiredSignature
)

const minValidationBytes = 50

func validationFieldKey(typeCode, fieldCode int) uint32 {
	return uint32(typeCode)<<16 | uint32(fieldCode)
}

var validationTemplate = map[uint32]validationFieldSpec{
	validationFieldKey(typeUINT32, fieldFlags):             {name: "Flags", requiredBit: requiredFlags},
	validationFieldKey(typeUINT32, fieldLedgerSequence):    {name: "LedgerSequence", requiredBit: requiredLedgerSequence},
	validationFieldKey(typeUINT32, fieldCloseTime):         {name: "CloseTime"},
	validationFieldKey(typeUINT32, fieldSigningTime):       {name: "SigningTime", requiredBit: requiredSigningTime},
	validationFieldKey(typeUINT32, fieldLoadFee):           {name: "LoadFee"},
	validationFieldKey(typeUINT32, fieldReserveBase):       {name: "ReserveBase"},
	validationFieldKey(typeUINT32, fieldReserveInc):        {name: "ReserveIncrement"},
	validationFieldKey(typeUINT32, fieldGasLimit):          {name: "GasLimit"},
	validationFieldKey(typeUINT32, fieldBytecodeSizeLimit): {name: "BytecodeSizeLimit"},
	validationFieldKey(typeUINT32, fieldGasPrice):          {name: "GasPrice"},

	validationFieldKey(typeUINT64, fieldBaseFee):       {name: "BaseFee"},
	validationFieldKey(typeUINT64, fieldCookie):        {name: "Cookie", defaultZero: true},
	validationFieldKey(typeUINT64, fieldServerVersion): {name: "ServerVersion"},

	validationFieldKey(typeHash256, fieldLedgerHash):    {name: "LedgerHash", requiredBit: requiredLedgerHash},
	validationFieldKey(typeHash256, fieldConsensusHash): {name: "ConsensusHash"},
	validationFieldKey(typeHash256, fieldValidatedHash): {name: "ValidatedHash"},

	validationFieldKey(typeAmount, fieldBaseFeeDrops):          {name: "BaseFeeDrops"},
	validationFieldKey(typeAmount, fieldReserveBaseDrops):      {name: "ReserveBaseDrops"},
	validationFieldKey(typeAmount, fieldReserveIncrementDrops): {name: "ReserveIncrementDrops"},

	validationFieldKey(typeBlob, fieldSigningPubKey): {name: "SigningPubKey", requiredBit: requiredSigningPubKey},
	validationFieldKey(typeBlob, fieldSignature):     {name: "Signature", requiredBit: requiredSignature},

	validationFieldKey(typeVector256, fieldAmendments): {name: "Amendments"},
}

type validationSigningField struct {
	key  uint32
	wire []byte
}

// parseSTValidation parses XRPL-binary-encoded STValidation bytes into a
// consensus.Validation. It also populates SigningData with the serialized
// bytes of all fields except sfSignature, suitable for signature verification.
// sfSigningPubKey is included in SigningData (isSigningField=true per XRPL spec).
func parseSTValidation(data []byte) (*consensus.Validation, error) {
	if len(data) < minValidationBytes {
		return nil, fmt.Errorf("stvalidation: data too short (%d bytes)", len(data))
	}

	v := &consensus.Validation{}
	var signingFields []validationSigningField
	var present uint32
	seen := make(map[uint32]struct{}, len(validationTemplate))
	var previousKey uint32
	havePrevious := false

	pos := 0
	for pos < len(data) {
		fieldStart := pos

		typeCode, fieldCode, err := readFieldHeader(data, &pos)
		if err != nil {
			return nil, err
		}

		key := validationFieldKey(typeCode, fieldCode)
		spec, allowed := validationTemplate[key]
		if !allowed {
			return nil, fmt.Errorf("%w: type=%d field=%d", errUnexpectedField, typeCode, fieldCode)
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("%w: %s", errDuplicateField, spec.name)
		}
		if havePrevious && key <= previousKey {
			return nil, fmt.Errorf("%w: %s", errNonCanonicalFieldID, spec.name)
		}
		previousKey = key
		havePrevious = true

		// Determine field data length and advance pos past it.
		// For VL-encoded fields, skipFieldData reads past the VL prefix and data,
		// returning just the data length. The actual data ends at pos.
		dataLen, err := skipFieldData(typeCode, data, &pos)
		if err != nil {
			return nil, fmt.Errorf("stvalidation: field (type=%d, field=%d): %w", typeCode, fieldCode, err)
		}

		fieldData := data[pos-dataLen : pos]
		if spec.defaultZero && binary.BigEndian.Uint64(fieldData) == 0 {
			return nil, fmt.Errorf("%w: %s may not be explicitly set to default", errInvalidFieldValue, spec.name)
		}
		if typeCode == typeAmount {
			if err := validateAmount(fieldData); err != nil {
				return nil, fmt.Errorf("%w: %s: %v", errInvalidFieldValue, spec.name, err)
			}
		}
		if typeCode == typeVector256 && len(fieldData)%32 != 0 {
			return nil, fmt.Errorf("%w: %s length %d", errInvalidFieldValue, spec.name, len(fieldData))
		}
		if typeCode == typeBlob && fieldCode == fieldSigningPubKey {
			if len(fieldData) != 33 || (fieldData[0] != 0x02 && fieldData[0] != 0x03) {
				return nil, fmt.Errorf("%w: %s", errInvalidFieldValue, spec.name)
			}
		}

		seen[key] = struct{}{}
		present |= spec.requiredBit

		// sfSignature (isSigningField=false) is excluded from the signing hash.
		// All other fields, including sfSigningPubKey (isSigningField=true), are included.
		excludeFromSigning := (typeCode == typeBlob && fieldCode == fieldSignature)

		if !excludeFromSigning {
			signingFields = append(signingFields, validationSigningField{
				key:  key,
				wire: data[fieldStart:pos],
			})
		}

		// Extract known fields.
		switch {
		case typeCode == typeUINT32 && fieldCode == fieldFlags:
			flags := binary.BigEndian.Uint32(fieldData)
			v.Flags = flags
			v.Full = (flags & vfFullValidation) != 0

		case typeCode == typeUINT32 && fieldCode == fieldLedgerSequence:
			v.LedgerSeq = binary.BigEndian.Uint32(fieldData)

		case typeCode == typeUINT32 && fieldCode == fieldSigningTime:
			epoch := binary.BigEndian.Uint32(fieldData)
			v.SignTime = xrplEpochToTime(epoch)

		case typeCode == typeUINT32 && fieldCode == fieldCloseTime:
			// sfCloseTime is optional — some validators omit it.
			// Surfaced on the Validation struct for RPC consumers.
			// Does not affect signature verification (SigningData
			// still captures the raw bytes).
			epoch := binary.BigEndian.Uint32(fieldData)
			v.CloseTime = xrplEpochToTime(epoch)

		case typeCode == typeUINT32 && fieldCode == fieldLoadFee:
			v.SetLoadFee(binary.BigEndian.Uint32(fieldData))

		case typeCode == typeUINT32 && fieldCode == fieldReserveBase:
			v.SetReserveBase(binary.BigEndian.Uint32(fieldData))

		case typeCode == typeUINT32 && fieldCode == fieldReserveInc:
			v.SetReserveIncrement(binary.BigEndian.Uint32(fieldData))

		case typeCode == typeUINT32 && fieldCode == fieldGasLimit:
			amount := binary.BigEndian.Uint32(fieldData)
			v.SmartEscrow.GasLimit = &amount
		case typeCode == typeUINT32 && fieldCode == fieldBytecodeSizeLimit:
			amount := binary.BigEndian.Uint32(fieldData)
			v.SmartEscrow.BytecodeSizeLimit = &amount
		case typeCode == typeUINT32 && fieldCode == fieldGasPrice:
			amount := binary.BigEndian.Uint32(fieldData)
			v.SmartEscrow.GasPrice = &amount
		case typeCode == typeUINT64 && fieldCode == fieldBaseFee:
			v.SetBaseFee(binary.BigEndian.Uint64(fieldData))

		case typeCode == typeUINT64 && fieldCode == fieldCookie:
			v.Cookie = binary.BigEndian.Uint64(fieldData)

		case typeCode == typeUINT64 && fieldCode == fieldServerVersion:
			v.ServerVersion = binary.BigEndian.Uint64(fieldData)

		case typeCode == typeAmount && fieldCode == fieldBaseFeeDrops:
			if amt, ok := parseXRPAmount(fieldData); ok {
				v.SetBaseFeeDrops(amt)
			} else {
				v.SetBaseFeeDropsNonNative()
			}

		case typeCode == typeAmount && fieldCode == fieldReserveBaseDrops:
			if amt, ok := parseXRPAmount(fieldData); ok {
				v.SetReserveBaseDrops(amt)
			} else {
				v.SetReserveBaseDropsNonNative()
			}

		case typeCode == typeAmount && fieldCode == fieldReserveIncrementDrops:
			if amt, ok := parseXRPAmount(fieldData); ok {
				v.SetReserveIncrementDrops(amt)
			} else {
				v.SetReserveIncrementDropsNonNative()
			}

		case typeCode == typeHash256 && fieldCode == fieldLedgerHash:
			copy(v.LedgerID[:], fieldData)

		case typeCode == typeHash256 && fieldCode == fieldConsensusHash:
			var hash [32]byte
			copy(hash[:], fieldData)
			v.SetConsensusHash(hash)

		case typeCode == typeHash256 && fieldCode == fieldValidatedHash:
			copy(v.ValidatedHash[:], fieldData)

		case typeCode == typeVector256 && fieldCode == fieldAmendments:
			n := len(fieldData) / 32
			v.Amendments = make([][32]byte, 0, n)
			for i := range n {
				var id [32]byte
				copy(id[:], fieldData[i*32:(i+1)*32])
				v.Amendments = append(v.Amendments, id)
			}

		case typeCode == typeBlob && fieldCode == fieldSigningPubKey:
			copy(v.SigningPubKey[:], fieldData)
			// Default NodeID to calcNodeID(signingKey). The
			// consensus router substitutes the master-derived
			// NodeID via the manifest cache after parsing when
			// the validator has rotated keys; absent a manifest
			// mapping, the signing-key-derived value is the
			// fallback.
			v.NodeID = consensus.CalcNodeID(v.SigningPubKey)

		case typeCode == typeBlob && fieldCode == fieldSignature:
			v.Signature = make([]byte, len(fieldData))
			copy(v.Signature, fieldData)
		}
	}

	sort.Slice(signingFields, func(i, j int) bool {
		return signingFields[i].key < signingFields[j].key
	})
	for _, field := range signingFields {
		v.SigningData = append(v.SigningData, field.wire...)
	}
	v.Raw = append([]byte(nil), data...)

	if missing := allRequiredValidationFields &^ present; missing != 0 {
		return nil, fmt.Errorf("%w: mask=0x%x", errMissingFields, missing)
	}

	return v, nil
}

// serializeSTValidation produces XRPL-binary-encoded STValidation bytes from a
// consensus.Validation. Fields are written in canonical order (ascending type
// code, then ascending field code within each type).
//
// Optional supplementary fields are emitted when present; fields without
// explicit presence tracking use a non-zero value as their proxy.
func serializeSTValidationChecked(v *consensus.Validation) ([]byte, error) {
	return serializeSTValidationModeChecked(v, true)
}

func serializeSTValidationWithoutSignatureChecked(v *consensus.Validation) ([]byte, error) {
	return serializeSTValidationModeChecked(v, false)
}

func serializeSTValidationModeChecked(v *consensus.Validation, includeSignature bool) ([]byte, error) {
	if v == nil {
		return nil, errors.New("nil validation")
	}
	if includeSignature && len(v.Signature) > maxVLEncodedLength {
		return nil, fmt.Errorf("signature length %d exceeds VL maximum %d", len(v.Signature), maxVLEncodedLength)
	}
	if len(v.Amendments) > maxVLEncodedLength/32 {
		return nil, fmt.Errorf("amendments length %d exceeds VL maximum %d", len(v.Amendments)*32, maxVLEncodedLength)
	}

	var buf []byte

	// --- UINT32 fields (type 2) ---

	flags := v.Flags
	buf = appendFieldHeader(buf, typeUINT32, fieldFlags)
	buf = binary.BigEndian.AppendUint32(buf, flags)

	// sfLedgerSequence (field 6)
	buf = appendFieldHeader(buf, typeUINT32, fieldLedgerSequence)
	buf = binary.BigEndian.AppendUint32(buf, v.LedgerSeq)

	if !v.CloseTime.IsZero() {
		buf = appendFieldHeader(buf, typeUINT32, fieldCloseTime)
		buf = binary.BigEndian.AppendUint32(buf, timeToXrplEpoch(v.CloseTime))
	}

	// sfSigningTime (field 9)
	buf = appendFieldHeader(buf, typeUINT32, fieldSigningTime)
	buf = binary.BigEndian.AppendUint32(buf, timeToXrplEpoch(v.SignTime))

	// sfLoadFee (field 24) — optional
	if v.HasLoadFee() {
		buf = appendFieldHeader(buf, typeUINT32, fieldLoadFee)
		buf = binary.BigEndian.AppendUint32(buf, v.LoadFee)
	}

	// sfReserveBase (field 31) — optional flag-ledger fee vote (legacy
	// pre-XRPFees form).
	if v.HasReserveBase() {
		buf = appendFieldHeader(buf, typeUINT32, fieldReserveBase)
		buf = binary.BigEndian.AppendUint32(buf, v.ReserveBase)
	}

	// sfReserveIncrement (field 32) — optional flag-ledger fee vote.
	if v.HasReserveIncrement() {
		buf = appendFieldHeader(buf, typeUINT32, fieldReserveInc)
		buf = binary.BigEndian.AppendUint32(buf, v.ReserveIncrement)
	}

	if vote := v.SmartEscrow.GasLimit; vote != nil {
		buf = appendFieldHeader(buf, typeUINT32, fieldGasLimit)
		buf = binary.BigEndian.AppendUint32(buf, *vote)
	}
	if vote := v.SmartEscrow.BytecodeSizeLimit; vote != nil {
		buf = appendFieldHeader(buf, typeUINT32, fieldBytecodeSizeLimit)
		buf = binary.BigEndian.AppendUint32(buf, *vote)
	}
	if vote := v.SmartEscrow.GasPrice; vote != nil {
		buf = appendFieldHeader(buf, typeUINT32, fieldGasPrice)
		buf = binary.BigEndian.AppendUint32(buf, *vote)
	}

	// --- UINT64 fields (type 3) ---

	// sfBaseFee (field 5) — optional flag-ledger fee vote (legacy
	// pre-XRPFees form).
	if v.HasBaseFee() {
		buf = appendFieldHeader(buf, typeUINT64, fieldBaseFee)
		buf = binary.BigEndian.AppendUint64(buf, v.BaseFee)
	}

	// sfCookie (field 10) — optional
	if v.Cookie != 0 {
		buf = appendFieldHeader(buf, typeUINT64, fieldCookie)
		buf = binary.BigEndian.AppendUint64(buf, v.Cookie)
	}

	// sfServerVersion (field 11) — optional build-version field so the
	// network can track which implementation versions are in play.
	if v.ServerVersion != 0 {
		buf = appendFieldHeader(buf, typeUINT64, fieldServerVersion)
		buf = binary.BigEndian.AppendUint64(buf, v.ServerVersion)
	}

	// --- Hash256 fields (type 5) ---
	// Must come BEFORE AMOUNT (type 6) per canonical ascending-type
	// ordering. Peers re-serialize the signing preimage in that order;
	// a preimage mismatch would cause signature verification to fail on
	// flag ledgers where AMOUNT fee-vote fields are present.

	// sfLedgerHash (field 1)
	buf = appendFieldHeader(buf, typeHash256, fieldLedgerHash)
	buf = append(buf, v.LedgerID[:]...)

	// sfConsensusHash (field 23) — optional. Ties the validation to
	// a specific transaction-set agreement, disambiguating concurrent
	// ledgers at the same seq with divergent tx sets. An explicit zero
	// hash remains present when the local tx-set ID is zero.
	if v.HasConsensusHash() {
		buf = appendFieldHeader(buf, typeHash256, fieldConsensusHash)
		buf = append(buf, v.ConsensusHash[:]...)
	}

	// sfValidatedHash (field 25) — optional, emitted under
	// featureHardenedValidations. The hash of the validator's current
	// fully-validated ledger at sign time, giving peers an additional
	// fork-detection signal beyond sfLedgerHash. Zero-hash means "not
	// set".
	if v.ValidatedHash != ([32]byte{}) {
		buf = appendFieldHeader(buf, typeHash256, fieldValidatedHash)
		buf = append(buf, v.ValidatedHash[:]...)
	}

	// --- Amount fields (type 6) ---
	// Emitted AFTER Hash256 per canonical ordering. See note above.

	if amount, ok := v.BaseFeeDropsVote(); ok {
		buf = appendFieldHeader(buf, typeAmount, fieldBaseFeeDrops)
		buf = appendXRPAmount(buf, amount)
	}
	if amount, ok := v.ReserveBaseDropsVote(); ok {
		buf = appendFieldHeader(buf, typeAmount, fieldReserveBaseDrops)
		buf = appendXRPAmount(buf, amount)
	}
	if amount, ok := v.ReserveIncrementDropsVote(); ok {
		buf = appendFieldHeader(buf, typeAmount, fieldReserveIncrementDrops)
		buf = appendXRPAmount(buf, amount)
	}

	// --- Blob/VL fields (type 7) ---

	// sfSigningPubKey (field 3) — emit the 33-byte ephemeral signing
	// key, NOT the 20-byte NodeID. NodeID is master-derived in-memory
	// state (calcNodeID(masterKey)); the wire field carries the
	// ephemeral signing key the validator actually signed with.
	buf = appendFieldHeader(buf, typeBlob, fieldSigningPubKey)
	var err error
	buf, err = appendVLChecked(buf, v.SigningPubKey[:])
	if err != nil {
		return nil, fmt.Errorf("signing public key: %w", err)
	}

	// sfSignature (field 6)
	if includeSignature && len(v.Signature) > 0 {
		buf = appendFieldHeader(buf, typeBlob, fieldSignature)
		buf, err = appendVLChecked(buf, v.Signature)
		if err != nil {
			return nil, fmt.Errorf("signature: %w", err)
		}
	}

	// --- Vector256 fields (type 19) ---

	// sfAmendments — VECTOR256 (type 19) FIELD 3. Flag-ledger amendment
	// vote: each entry is a 32-byte amendment ID the validator wishes
	// to signal support for. Encoded as VL(concat(ids)). Emitted last
	// because Vector256 (type 19) follows typeBlob (7) in canonical
	// ordering.
	if len(v.Amendments) > 0 {
		buf = appendFieldHeader(buf, typeVector256, fieldAmendments)
		blob := make([]byte, 0, 32*len(v.Amendments))
		for _, id := range v.Amendments {
			blob = append(blob, id[:]...)
		}
		buf, err = appendVLChecked(buf, blob)
		if err != nil {
			return nil, fmt.Errorf("amendments: %w", err)
		}
	}

	return buf, nil
}

// readFieldHeader reads the XRPL field ID at data[*pos] and advances *pos.
// Returns (typeCode, fieldCode).
func readFieldHeader(data []byte, pos *int) (int, int, error) {
	if *pos >= len(data) {
		return 0, 0, errShortData
	}
	b := data[*pos]
	*pos++

	typeCode := int(b >> 4)
	fieldCode := int(b & 0x0F)

	if typeCode == 0 {
		if *pos >= len(data) {
			return 0, 0, errShortData
		}
		typeCode = int(data[*pos])
		*pos++
		if typeCode < 16 {
			return 0, 0, errNonCanonicalFieldID
		}
	}

	if fieldCode == 0 {
		if *pos >= len(data) {
			return 0, 0, errShortData
		}
		fieldCode = int(data[*pos])
		*pos++
		if fieldCode < 16 {
			return 0, 0, errNonCanonicalFieldID
		}
	}

	return typeCode, fieldCode, nil
}

// skipFieldData determines the data length for a field of the given type,
// advances *pos past the data, and returns the data length.
func skipFieldData(typeCode int, data []byte, pos *int) (int, error) {
	switch typeCode {
	case typeUINT8:
		return advanceFixed(data, pos, 1)
	case typeUINT16:
		return advanceFixed(data, pos, 2)
	case typeUINT32:
		return advanceFixed(data, pos, 4)
	case typeUINT64:
		return advanceFixed(data, pos, 8)
	case typeHash128:
		return advanceFixed(data, pos, 16)
	case typeHash160:
		return advanceFixed(data, pos, 20)
	case typeHash256:
		return advanceFixed(data, pos, 32)
	case typeUINT384:
		return advanceFixed(data, pos, 48)
	case typeUINT512:
		return advanceFixed(data, pos, 64)

	case typeAmount:
		return skipAmount(data, pos)

	case typeBlob, typeAccountID, typeVector256:
		return skipVL(data, pos)

	case typeSTObject:
		return skipUntilMarker(data, pos, 0xE1)
	case typeSTArray:
		return skipUntilMarker(data, pos, 0xF1)
	case typePathSet:
		return skipUntilMarker(data, pos, 0x00)

	default:
		return 0, fmt.Errorf("unknown type code %d", typeCode)
	}
}

func advanceFixed(data []byte, pos *int, n int) (int, error) {
	if *pos+n > len(data) {
		return 0, errShortData
	}
	*pos += n
	return n, nil
}

func skipAmount(data []byte, pos *int) (int, error) {
	if *pos+8 > len(data) {
		return 0, errShortData
	}

	raw := binary.BigEndian.Uint64(data[*pos : *pos+8])
	length := 8
	switch {
	case raw&(uint64(1)<<63) != 0:
		length = 48
	case raw&(uint64(1)<<61) != 0:
		length = 33
	}
	if length == 8 && raw == 0 {
		return 0, fmt.Errorf("%w: negative zero is not canonical", errInvalidFieldValue)
	}
	if length > len(data)-*pos {
		return 0, errShortData
	}
	*pos += length
	return length, nil
}

func validateAmount(data []byte) error {
	if len(data) < 8 {
		return errShortData
	}

	raw := binary.BigEndian.Uint64(data[:8])
	switch {
	case raw&(uint64(1)<<63) != 0:
		if len(data) != 48 {
			return fmt.Errorf("issued amount length %d", len(data))
		}
		if isZero160(data[8:28]) {
			return errors.New("invalid native currency")
		}
		if isZero160(data[28:48]) {
			return errors.New("invalid native account")
		}

		offset := int(raw >> 54)
		mantissa := raw & ((uint64(1) << 54) - 1)
		if mantissa == 0 {
			if offset != 512 {
				return errors.New("invalid currency value")
			}
			return nil
		}

		exponent := (offset & 255) - 97
		if mantissa < 1_000_000_000_000_000 ||
			mantissa > 9_999_999_999_999_999 ||
			exponent < -96 ||
			exponent > 80 {
			return errors.New("invalid currency value")
		}
		return nil

	case raw&(uint64(1)<<61) != 0:
		if len(data) != 33 {
			return fmt.Errorf("MPT amount length %d", len(data))
		}
		return nil

	default:
		if len(data) != 8 {
			return fmt.Errorf("native amount length %d", len(data))
		}
		if raw == 0 {
			return errors.New("negative zero is not canonical")
		}
		return nil
	}
}

func isZero160(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

// skipVL reads a variable-length prefix and advances past the data.
func skipVL(data []byte, pos *int) (int, error) {
	length, err := readVLLength(data, pos)
	if err != nil {
		return 0, err
	}
	if *pos+length > len(data) {
		return 0, errShortData
	}
	*pos += length
	return length, nil
}

// readVLLength reads the XRPL variable-length prefix and returns the data length.
func readVLLength(data []byte, pos *int) (int, error) {
	if *pos >= len(data) {
		return 0, errShortData
	}
	b1 := int(data[*pos])
	*pos++

	if b1 <= 192 {
		return b1, nil
	}
	if b1 <= 240 {
		if *pos >= len(data) {
			return 0, errShortData
		}
		b2 := int(data[*pos])
		*pos++
		return 193 + ((b1 - 193) * 256) + b2, nil
	}
	if b1 <= 254 {
		if *pos+1 >= len(data) {
			return 0, errShortData
		}
		b2 := int(data[*pos])
		b3 := int(data[*pos+1])
		*pos += 2
		length := 12481 + ((b1 - 241) * 65536) + (b2 * 256) + b3
		if length > maxVLEncodedLength {
			return 0, errVLEncodedTooLong
		}
		return length, nil
	}
	return 0, errInvalidVL
}

// skipUntilMarker advances past a nested structure until the end marker byte.
func skipUntilMarker(data []byte, pos *int, marker byte) (int, error) {
	start := *pos
	for *pos < len(data) {
		if data[*pos] == marker {
			*pos++
			return *pos - start, nil
		}
		typeCode, _, err := readFieldHeader(data, pos)
		if err != nil {
			return 0, err
		}
		if _, err := skipFieldData(typeCode, data, pos); err != nil {
			return 0, err
		}
	}
	return 0, fmt.Errorf("missing end marker 0x%02X", marker)
}

// appendFieldHeader appends the XRPL field ID encoding for the given
// type and field codes.
func appendFieldHeader(buf []byte, typeCode, fieldCode int) []byte {
	if typeCode < 16 && fieldCode < 16 {
		return append(buf, byte((typeCode<<4)|fieldCode))
	}
	if typeCode < 16 && fieldCode >= 16 {
		return append(buf, byte(typeCode<<4), byte(fieldCode))
	}
	if typeCode >= 16 && fieldCode < 16 {
		return append(buf, byte(fieldCode), byte(typeCode))
	}
	return append(buf, 0, byte(typeCode), byte(fieldCode))
}

// parseXRPAmount decodes an 8-byte native XRPL Amount.
func parseXRPAmount(data []byte) (drops.XRPAmount, bool) {
	if len(data) != 8 {
		return 0, false
	}
	raw := binary.BigEndian.Uint64(data)
	if raw == 0 || raw&(1<<63) != 0 || raw&(1<<61) != 0 {
		return 0, false
	}
	magnitude := int64(raw &^ (1 << 62))
	if raw&(1<<62) == 0 {
		magnitude = -magnitude
	}
	return drops.XRPAmount(magnitude), true
}

// appendXRPAmount appends an XRPL-encoded native Amount.
func appendXRPAmount(buf []byte, amount drops.XRPAmount) []byte {
	value := amount.Drops()
	var magnitude uint64
	if value < 0 {
		magnitude = uint64(-(value + 1))
		magnitude++
	} else {
		magnitude = uint64(value) | 1<<62
	}
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], magnitude)
	return append(buf, encoded[:]...)
}

const maxVLEncodedLength = 918744

func appendVLChecked(buf []byte, data []byte) ([]byte, error) {
	prefix, err := encodeVLPrefix(len(data))
	if err != nil {
		return nil, err
	}
	buf = append(buf, prefix...)
	return append(buf, data...), nil
}

func encodeVLPrefix(length int) ([]byte, error) {
	if length < 0 || length > maxVLEncodedLength {
		return nil, errVLEncodedTooLong
	}
	if length <= 192 {
		return []byte{byte(length)}, nil
	}
	if length <= 12480 {
		offset := length - 193
		return []byte{byte(193 + offset/256), byte(offset % 256)}, nil
	}
	offset := length - 12481
	return []byte{byte(241 + offset/65536), byte((offset / 256) % 256), byte(offset % 256)}, nil
}
