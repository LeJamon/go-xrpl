package binarycodec

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/types"
)

var (
	// ErrSigningClaimFieldNotFound is returned when the channel and amount fields are not both present.
	ErrSigningClaimFieldNotFound = errors.New("channel and amount fields are required")
	// ErrBatchFlagsFieldNotFound is returned when the flags field is missing.
	ErrBatchFlagsFieldNotFound = errors.New("missing flags field")
	// ErrBatchAccountFieldNotFound is returned when the batch account field is missing.
	ErrBatchAccountFieldNotFound = errors.New("missing account field")
	// ErrBatchSequenceFieldNotFound is returned when the batch sequence field is missing.
	ErrBatchSequenceFieldNotFound = errors.New("missing sequence field")
	// ErrBatchAccountNotString is returned when the batch account field is not a string.
	ErrBatchAccountNotString = errors.New("account field must be a string")
	// ErrBatchSequenceNotUInt32 is returned when the batch sequence is not a uint32.
	ErrBatchSequenceNotUInt32 = errors.New("sequence field must be a uint32")
	// ErrBatchTxIDsFieldNotFound is returned when the txIDs field is missing.
	ErrBatchTxIDsFieldNotFound = errors.New("missing txIDs field")
	// ErrBatchTxIDsNotArray is returned when the txIDs field is not an array.
	ErrBatchTxIDsNotArray = errors.New("txIDs field must be an array")
	// ErrBatchTxIDNotString is returned when a txID is not a string.
	ErrBatchTxIDNotString = errors.New("each txID must be a string")
	// ErrBatchFlagsNotUInt32 is returned when the flags field is not a uint32.
	ErrBatchFlagsNotUInt32 = errors.New("flags field must be a uint32")
	// ErrBatchTxIDsLengthTooLong is returned when the txIDs field is too long.
	ErrBatchTxIDsLengthTooLong = errors.New("txIDs length exceeds maximum uint32 value")
	// ErrBatchTooManyTxIDs is returned when the batch contains too many txIDs.
	ErrBatchTooManyTxIDs = errors.New("txIDs length exceeds maximum batch size")
	// ErrUnknownField is returned when Encode receives a JSON key with no
	// matching field definition. Silently dropping unknown keys masks typos
	// (e.g. "Acount" vs "Account") that produce different binary transactions.
	ErrUnknownField = errors.New("unknown field")
)

// AsArrayTooLargeError reports whether err is a JSON array-size-cap violation
// raised during JSON->binary encoding and, if so, returns rippled's error
// message. RPC entry points map it to invalidParams.
func AsArrayTooLargeError(err error) (string, bool) {
	var e *types.JSONArrayTooLargeError
	if errors.As(err, &e) {
		return e.Error(), true
	}
	return "", false
}

const (
	txMultiSigPrefix          = "534D5400"
	paymentChannelClaimPrefix = "434C4D00"
	txSigPrefix               = "53545800"
	batchPrefix               = "42434800"
	counterpartySigPrefix     = "43505400"
	counterpartyMultiPrefix   = "43504D00"
	sponsorSigPrefix          = "53504E00"
	sponsorMultiPrefix        = "53504D00"
)

// SigningRole identifies the transaction signature slot being encoded.
type SigningRole uint8

// Signing role values used by the role-specific signing helpers.
const (
	TransactionRole SigningRole = iota
	CounterpartyRole
	SponsorRole
)

// hexUpperTable mirrors encoding/hex.encodeStd but in uppercase so we can
// write hex directly into a []byte without an extra ToUpper pass over the
// concatenated result. The signing helpers below run on every outbound tx,
// so avoiding the redundant copy/uppercase saves measurable allocs.
const hexUpperTable = "0123456789ABCDEF"

func appendHexUpper(dst, src []byte) []byte {
	for _, b := range src {
		dst = append(dst, hexUpperTable[b>>4], hexUpperTable[b&0x0f])
	}
	return dst
}

func hexUpper(src []byte) string {
	buf := make([]byte, 0, len(src)*2)
	return string(appendHexUpper(buf, src))
}

// EncodeBytes encodes a JSON transaction object directly to canonical binary
// bytes. Prefer this over Encode on hot paths that immediately re-decode.
// EncodeBytes does not mutate the caller-supplied map. An unknown field name
// is treated as an error rather than silently dropped — see [ErrUnknownField].
func EncodeBytes(json map[string]any) ([]byte, error) {
	return encodeBytes(json, types.NewSTObject)
}

// EncodeDecodedFields re-encodes a field map produced by the binary decoder.
// It preserves reserved currency values that external JSON cannot specify.
func EncodeDecodedFields(fields map[string]any) ([]byte, error) {
	return encodeBytes(fields, types.NewDecodedSTObject)
}

// EncodeBytesTrusted encodes a protocol object constructed by trusted internal
// code. Unlike EncodeBytes, it does not apply the JSON-input-only 512-element
// array limit. Unknown fields and all binary-format validation remain enforced.
func EncodeBytesTrusted(json map[string]any) ([]byte, error) {
	return encodeBytes(json, types.NewTrustedSTObject)
}

func encodeBytes(json map[string]any, newObject func(*serdes.BinarySerializer) *types.STObject) ([]byte, error) {
	defs := definitions.Get()
	for k := range json {
		if !defs.HasField(k) {
			return nil, fmt.Errorf("%w: %q", ErrUnknownField, k)
		}
	}

	serializer := serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec())
	return newObject(serializer).FromJSON(json)
}

// Encode converts a JSON transaction object to a hex string in the canonical
// binary format. The binary format is defined in XRPL's core codebase.
func Encode(json map[string]any) (string, error) {
	b, err := EncodeBytes(json)
	if err != nil {
		return "", err
	}
	return hexUpper(b), nil
}

// EncodeForMultisigning encodes a transaction into binary format in preparation for providing one
// signature towards a multi-signed transaction. Only signing fields are
// encoded. The caller's map is never mutated.
func EncodeForMultisigning(json map[string]any, xrpAccountID string) (string, error) {
	return EncodeForMultisigningRole(json, xrpAccountID, TransactionRole, false)
}

// EncodeForSigningRole encodes a transaction for a role-specific signature.
// Counterparty and sponsor prefixes are enabled by cleanupEnabled; ordinary
// transaction signatures always use the legacy transaction prefix.
func EncodeForSigningRole(json map[string]any, role SigningRole, cleanupEnabled bool) (string, error) {
	return encodeSigningFields(json, nil, role, cleanupEnabled, EncodeBytes)
}

// EncodeForMultisigningRole encodes a transaction for a role-specific
// multisignature. Ordinary transaction multisigning blanks SigningPubKey;
// nested counterparty and sponsor multisigning preserve the outer key.
func EncodeForMultisigningRole(
	json map[string]any,
	xrpAccountID string,
	role SigningRole,
	cleanupEnabled bool,
) (string, error) {
	return encodeSigningFields(json, &xrpAccountID, role, cleanupEnabled, EncodeBytes)
}

// EncodeForMultisigningTarget encodes a transaction for a multi-signature held
// in a nested signing object. The outer SigningPubKey remains part of the
// payload while the non-signing target object is excluded.
func EncodeForMultisigningTarget(json map[string]any, xrpAccountID string) (string, error) {
	return EncodeForMultisigningRole(json, xrpAccountID, CounterpartyRole, false)
}

// EncodeDecodedSigningFields builds the signing preimage of a transaction decoded
// from binary. A non-nil signer selects the multisigning preimage for that account.
func EncodeDecodedSigningFields(fields map[string]any, signer *string, role SigningRole, cleanupEnabled bool) (string, error) {
	return encodeSigningFields(fields, signer, role, cleanupEnabled, EncodeDecodedFields)
}

func encodeSigningFields(fields map[string]any, signer *string, role SigningRole, cleanupEnabled bool, encode func(map[string]any) ([]byte, error)) (string, error) {
	prefix, err := signingPrefix(role, signer != nil, cleanupEnabled)
	if err != nil {
		return "", err
	}
	signing := removeNonSigningFields(fields)
	var suffix []byte
	if signer != nil {
		if role == TransactionRole {
			signing["SigningPubKey"] = ""
		}
		suffix, err = (&types.AccountID{}).FromJSON(*signer)
		if err != nil {
			return "", err
		}
	}
	encoded, err := encode(signing)
	if err != nil {
		return "", err
	}
	return prefix + hexUpper(encoded) + hexUpper(suffix), nil
}

func signingPrefix(role SigningRole, multiSigning, cleanupEnabled bool) (string, error) {
	var singlePrefix, multiPrefix string

	switch role {
	case TransactionRole:
		singlePrefix, multiPrefix = txSigPrefix, txMultiSigPrefix
	case CounterpartyRole:
		if cleanupEnabled {
			singlePrefix, multiPrefix = counterpartySigPrefix, counterpartyMultiPrefix
		} else {
			singlePrefix, multiPrefix = txSigPrefix, txMultiSigPrefix
		}
	case SponsorRole:
		if cleanupEnabled {
			singlePrefix, multiPrefix = sponsorSigPrefix, sponsorMultiPrefix
		} else {
			singlePrefix, multiPrefix = txSigPrefix, txMultiSigPrefix
		}
	default:
		return "", fmt.Errorf("invalid signing role: %d", role)
	}
	if multiSigning {
		return multiPrefix, nil
	}
	return singlePrefix, nil
}

// EncodeForSigning encodes a transaction into binary format in preparation for signing.
func EncodeForSigning(json map[string]any) (string, error) {
	return EncodeForSigningRole(json, TransactionRole, false)
}

// EncodeForSigningClaim encodes a payment channel claim into binary format in preparation for signing.
// The message format is: HashPrefix('CLM\0') + channel_id (32 bytes) + amount (8 bytes big-endian uint64)
// Note: Unlike normal XRP amounts, payment channel claim amounts use the full uint64 range as raw drops,
// without the XRP amount validation limits.
func EncodeForSigningClaim(json map[string]any) (string, error) {
	if json["Channel"] == nil || json["Amount"] == nil {
		return "", ErrSigningClaimFieldNotFound
	}

	channel, err := types.NewHash256().FromJSON(json["Channel"])

	if err != nil {
		return "", err
	}

	// Parse amount as raw uint64 drops (not using Amount type to avoid XRP validation limits)
	var amountStr string
	switch v := json["Amount"].(type) {
	case string:
		amountStr = v
	default:
		return "", errors.New("amount must be a string")
	}

	drops, err := strconv.ParseUint(amountStr, 10, 64)
	if err != nil {
		return "", err
	}

	// Serialize as 8-byte big-endian uint64
	amount := make([]byte, 8)
	amount[0] = byte(drops >> 56)
	amount[1] = byte(drops >> 48)
	amount[2] = byte(drops >> 40)
	amount[3] = byte(drops >> 32)
	amount[4] = byte(drops >> 24)
	amount[5] = byte(drops >> 16)
	amount[6] = byte(drops >> 8)
	amount[7] = byte(drops)

	return paymentChannelClaimPrefix + hexUpper(channel) + hexUpper(amount), nil
}

// EncodeForSigningBatch encodes a batch transaction into binary format in preparation for signing.
func EncodeForSigningBatch(json map[string]any) (string, error) {
	if json["account"] == nil {
		return "", ErrBatchAccountFieldNotFound
	}
	if json["sequence"] == nil {
		return "", ErrBatchSequenceFieldNotFound
	}
	if json["flags"] == nil {
		return "", ErrBatchFlagsFieldNotFound
	}
	if json["txIDs"] == nil {
		return "", ErrBatchTxIDsFieldNotFound
	}

	txIDsInterface, ok := json["txIDs"].([]string)
	if !ok {
		return "", ErrBatchTxIDsNotArray
	}
	if len(txIDsInterface) > 8 {
		return "", ErrBatchTooManyTxIDs
	}

	account, ok := json["account"].(string)
	if !ok {
		return "", ErrBatchAccountNotString
	}
	_, accountID, err := addresscodec.DecodeClassicAddressToAccountID(account)
	if err != nil {
		return "", err
	}

	sequence, ok := json["sequence"].(uint32)
	if !ok {
		return "", ErrBatchSequenceNotUInt32
	}

	_, ok = json["flags"].(uint32)
	if !ok {
		return "", ErrBatchFlagsNotUInt32
	}

	flagsType := &types.UInt32{}
	flagsBytes, err := flagsType.FromJSON(json["flags"])
	if err != nil {
		return "", err
	}

	txIDsLengthType := &types.UInt32{}
	txIDsLength := len(txIDsInterface)
	if uint64(txIDsLength) > math.MaxUint32 {
		return "", ErrBatchTxIDsLengthTooLong
	}
	txIDsLengthBytes, err := txIDsLengthType.FromJSON(uint32(txIDsLength))
	if err != nil {
		return "", err
	}

	totalSize := len(batchPrefix) + 2*len(accountID) + 8 + 2*len(flagsBytes) + 2*len(txIDsLengthBytes) + txIDsLength*2*types.HashLengthBytes
	buf := make([]byte, 0, totalSize)
	buf = append(buf, batchPrefix...)
	buf = appendHexUpper(buf, accountID)
	sequenceBytes := make([]byte, 4)
	sequenceBytes[0] = byte(sequence >> 24)
	sequenceBytes[1] = byte(sequence >> 16)
	sequenceBytes[2] = byte(sequence >> 8)
	sequenceBytes[3] = byte(sequence)
	buf = appendHexUpper(buf, sequenceBytes)
	buf = appendHexUpper(buf, flagsBytes)
	buf = appendHexUpper(buf, txIDsLengthBytes)

	for _, txID := range txIDsInterface {
		hash256 := types.NewHash256()
		txIDBytes, err := hash256.FromJSON(txID)
		if err != nil {
			return "", err
		}
		buf = appendHexUpper(buf, txIDBytes)
	}

	return string(buf), nil
}

// removeNonSigningFields returns a copy of the JSON transaction object with
// all non-signing fields stripped. The caller's map is never mutated.
func removeNonSigningFields(json map[string]any) map[string]any {
	defs := definitions.Get()
	out := make(map[string]any, len(json))
	for k, v := range json {
		fi, _ := defs.FieldInstanceByName(k)
		if fi != nil && !fi.IsSigningField {
			continue
		}
		out[k] = v
	}
	return out
}

// DecodeBytes decodes canonical binary bytes into a JSON transaction object.
// Use [EncodeDecodedFields] to round-trip reserved currency values.
func DecodeBytes(b []byte) (map[string]any, error) {
	p := serdes.NewBinaryParser(b, definitions.Get())
	st := types.NewSTObject(serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec()))
	// ToJSONStrict consumes fields until the parser is exhausted, mirroring
	// rippled's `while (!sit.empty())` loop (STObject.cpp:243): any trailing
	// bytes are read as a further field and rejected if they are malformed, so
	// no separate trailing-byte check is needed.
	return st.ToJSONStrict(p)
}

// DecodeBytesAllowOverCap preserves over-cap XRP and MPT magnitudes and the
// wire sign of zero-valued MPTs in a decoded transaction.
func DecodeBytesAllowOverCap(b []byte) (map[string]any, error) {
	p := serdes.NewBinaryParserAllowOverCap(b, definitions.Get())
	st := types.NewSTObject(serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec()))
	return st.ToJSONStrict(p)
}

// DecodeBytesGeneric decodes a generic STObject, keeping raw wire amounts and
// numeric codes that have no registered name.
func DecodeBytesGeneric(b []byte) (map[string]any, error) {
	p := serdes.NewGenericObjectParser(b, definitions.Get())
	st := types.NewSTObject(serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec()))
	decoded, err := st.ToJSON(p)
	if err != nil {
		return nil, err
	}
	result, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("generic STObject decoded as %T", decoded)
	}
	return result, nil
}

// DecodeLedgerFields preserves historical MPT amounts and NFT offer prices in
// ledger entries and transaction metadata.
func DecodeLedgerFields(b []byte) (map[string]any, error) {
	p := serdes.NewBinaryParserPreserveRawMPT(b, definitions.Get())
	st := types.NewSTObject(serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec()))
	fields, err := st.ToJSONStrict(p)
	var invalidAmount *types.InvalidAmountError
	if err == nil || !errors.As(err, &invalidAmount) {
		return fields, err
	}

	fields, decodeErr := DecodeBytesAllowOverCap(b)
	if decodeErr != nil {
		return nil, decodeErr
	}
	if !validLedgerXRPFields(fields, fields["LedgerEntryType"] == "NFTokenOffer") {
		return nil, err
	}
	return fields, nil
}

// DecodeMetadata decodes transaction metadata with generic STObject
// semantics. A top-level object end marker terminates the object, as it does
// for rippled's STObject(SerialIter&) constructor.
func DecodeMetadata(b []byte) (map[string]any, error) {
	p := serdes.NewBinaryParserAllowOverCap(b, definitions.Get())
	st := types.NewSTObject(serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec()))
	value, err := st.ToJSON(p)
	if err != nil {
		return nil, err
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("decoded metadata is not an object")
	}
	return fields, nil
}

func validLedgerXRPFields(fields map[string]any, allowOfferPrice bool) bool {
	for name, field := range fields {
		switch v := field.(type) {
		case types.RawXRPAmount:
			if name != "Amount" || !allowOfferPrice {
				return false
			}
		case map[string]any:
			offerFields := fields["LedgerEntryType"] == "NFTokenOffer" &&
				(name == "NewFields" || name == "FinalFields" || name == "PreviousFields")
			if !validLedgerXRPFields(v, offerFields) {
				return false
			}
		case []any:
			for _, element := range v {
				if obj, ok := element.(map[string]any); ok && !validLedgerXRPFields(obj, false) {
					return false
				}
			}
		}
	}
	return true
}

// DecodeBytesWithTemplate decodes canonical binary bytes and validates the
// resulting top-level object against a registered protocol template.
func DecodeBytesWithTemplate(b []byte, templateName string) (map[string]any, error) {
	p := serdes.NewBinaryParser(b, definitions.Get())
	st := types.NewSTObject(serdes.NewBinarySerializer(serdes.DefaultFieldIDCodec()))
	return st.ToJSONStrictWithTemplate(p, templateName)
}

// Decode decodes a hex string in the canonical binary format into a JSON
// transaction object. Use [EncodeDecodedFields] to round-trip reserved currencies.
func Decode(hexEncoded string) (map[string]any, error) {
	b, err := hex.DecodeString(hexEncoded)
	if err != nil {
		return nil, err
	}
	return DecodeBytes(b)
}
