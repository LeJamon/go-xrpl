package handlers

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodecdefs "github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	binarycodectypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
)

func serializedFieldParseMessage(value any, path string, defs *binarycodecdefs.Definitions) string {
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}

	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		fieldValue := object[name]
		field, err := defs.FieldInstanceByName(name)
		if err != nil || name == "taker_gets_funded" || name == "taker_pays_funded" {
			return fmt.Sprintf("Field '%s.%s' is unknown.", path, name)
		}

		fieldPath := path + "." + name
		switch field.Type {
		case "STObject":
			child, ok := parsedInnerObject(fieldValue)
			if !ok {
				return fmt.Sprintf("Field '%s' is not a JSON object.", fieldPath)
			}
			object[name] = child
			if message := serializedFieldParseMessage(child, fieldPath, defs); message != "" {
				return message
			}
			if !binarycodectypes.CanonicalizeInnerObjectTemplate(name, child) {
				return fmt.Sprintf("Object '%s' contents did not meet requirements for that type.", name)
			}
		case "STArray":
			if fieldValue == nil {
				continue
			}
			items, ok := fieldValue.([]any)
			if !ok {
				return fmt.Sprintf("Field '%s' is not a JSON array.", fieldPath)
			}
			if len(items) > binarycodectypes.MaxJSONArrayElements {
				return fmt.Sprintf(
					"Field '%s' exceeds allowed JSON array size of %d elements per field.",
					fieldPath, binarycodectypes.MaxJSONArrayElements)
			}
			for i, item := range items {
				itemObject, ok := item.(map[string]any)
				if !ok || len(itemObject) != 1 {
					return fmt.Sprintf(
						"Field '%s[%d]' must be an object with a single key/object value.",
						fieldPath, i)
				}
				var wrapperName string
				var wrapperValue any
				for wrapperName, wrapperValue = range itemObject {
				}
				wrapperField, err := defs.FieldInstanceByName(wrapperName)
				if err != nil || wrapperName == "taker_gets_funded" || wrapperName == "taker_pays_funded" {
					return fmt.Sprintf("Field '%s.%s' is unknown.", fieldPath, wrapperName)
				}
				var wrapperObject map[string]any
				if wrapperValue == nil {
					wrapperObject = map[string]any{}
				} else {
					wrapperObject, ok = wrapperValue.(map[string]any)
					if !ok {
						return fmt.Sprintf(
							"Field '%s[%d]' must be an object with a single key/object value.",
							fieldPath, i)
					}
					if wrapperObject == nil {
						wrapperObject = map[string]any{}
					}
				}
				itemObject[wrapperName] = wrapperObject
				itemPath := fmt.Sprintf("%s.[%d].%s", fieldPath, i, wrapperName)
				if message := serializedFieldParseMessage(wrapperObject, itemPath, defs); message != "" {
					return fmt.Sprintf("Error at '%s'. %s", itemPath, message)
				}
				if wrapperField.Type != "STObject" {
					return fmt.Sprintf(
						"Item '%s' at index %d is not an object.  Arrays may only contain objects.",
						itemPath, i)
				}
				if !binarycodectypes.CanonicalizeInnerObjectTemplate(wrapperName, wrapperObject) {
					return fmt.Sprintf(
						"Error at '%s'. Object '%s' contents did not meet requirements for that type.",
						itemPath, wrapperName)
				}
			}
		default:
			normalized, message := validateSerializedLeaf(name, field.Type, fieldValue, fieldPath, defs)
			if message != "" {
				return message
			}
			object[name] = normalized
		}
	}

	return ""
}

func parsedInnerObject(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	return object, ok && object != nil
}

func validateSerializedLeaf(
	name string,
	fieldType string,
	value any,
	path string,
	defs *binarycodecdefs.Definitions,
) (any, string) {
	switch fieldType {
	case "UInt8":
		return validateUInt8(name, value, path, defs)
	case "UInt16":
		return validateUInt16(name, value, path, defs)
	case "UInt32":
		return validateUInt32(name, value, path, defs)
	case "UInt64":
		return validateUInt64(name, value, path)
	case "Int32":
		return validateInt32(value, path)
	case "Amount":
		parseJSONAmount := false
		switch typed := value.(type) {
		case string, json.Number:
			parseJSONAmount = true
		case map[string]any:
			_, parseJSONAmount = typed["mpt_issuance_id"]
			if issuer, ok := typed["issuer"].(string); ok && !parseJSONAmount {
				if classic, ok := hexAccountToClassic(issuer); ok {
					typed["issuer"] = classic
				}
			}
		}
		if parseJSONAmount {
			raw, err := json.Marshal(value)
			if err != nil {
				return value, fmt.Sprintf("Field '%s' has invalid data.", path)
			}
			amount, err := state.AmountFromJSON(raw)
			if err != nil {
				return value, fmt.Sprintf("Field '%s' has invalid data.", path)
			}
			switch {
			case amount.IsNative():
				value = amount.Value()
			case amount.IsMPT():
				value = map[string]any{
					"value":           amount.Value(),
					"mpt_issuance_id": amount.MPTIssuanceID(),
				}
			default:
				value = map[string]any{
					"value":    amount.Value(),
					"currency": amount.Currency,
					"issuer":   amount.Issuer,
				}
			}
		}
	case "Hash128":
		return validateHash(value, path, 16)
	case "Hash160":
		return validateHash(value, path, 20)
	case "Hash192":
		return validateHash(value, path, 24)
	case "Hash256":
		return validateHash(value, path, 32)
	case "Blob":
		return validateBlob(value, path)
	case "AccountID":
		return validateAccount(value, path)
	case "Vector256", "PathSet":
		if value == nil {
			return value, ""
		}
		items, ok := value.([]any)
		if !ok {
			return value, fmt.Sprintf("Field '%s' must be a JSON array.", path)
		}
		if len(items) == 0 {
			return value, ""
		}
		if len(items) > binarycodectypes.MaxJSONArrayElements {
			return value, fmt.Sprintf("Field '%s' exceeds allowed JSON array size of %d elements per field.", path, binarycodectypes.MaxJSONArrayElements)
		}
		if fieldType == "Vector256" {
			for i, item := range items {
				text, ok := item.(string)
				if !ok {
					if _, n, integer := integerNumericValue(item); !integer || n != 0 {
						return value, fmt.Sprintf("Field '%s' has invalid data.", path)
					}
					text = "0"
				}
				text, _, _ = strings.Cut(text, "\x00")
				hash, ok := parseUint256Hex(text)
				if !ok {
					return value, fmt.Sprintf("Field '%s' has invalid data.", path)
				}
				items[i] = strings.ToUpper(hex.EncodeToString(hash[:]))
			}
			return items, ""
		}
		return items, normalizePathSteps(items, path)
	}

	serializedType := binarycodectypes.SerializedTypeFor(fieldType)
	if serializedType == nil {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if _, err := serializedType.FromJSON(value); err != nil {
		return value, fmt.Sprintf("Field '%s' has invalid data.", path)
	}
	return value, ""
}

func validateUInt8(name string, value any, path string, defs *binarycodecdefs.Definitions) (any, string) {
	if text, ok := value.(string); ok {
		if text != "" && (text[0] < '0' || text[0] > '9') {
			if name != "TransactionResult" {
				return value, fmt.Sprintf("Field '%s' has bad type.", path)
			}
			code, err := defs.TransactionResultCode(text)
			if err != nil || code < 0 || code > math.MaxUint8 {
				return value, fmt.Sprintf("Field '%s' is out of range.", path)
			}
			return uint8(code), ""
		}
		n, err := strconv.ParseUint(text, 10, 8)
		if err != nil {
			return value, fmt.Sprintf("Field '%s' has invalid data.", path)
		}
		return uint8(n), ""
	}

	negative, n, ok := integerNumericValue(value)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if negative || n > math.MaxUint8 {
		return value, fmt.Sprintf("Field '%s' is out of range.", path)
	}
	return uint8(n), ""
}

func validateUInt16(name string, value any, path string, defs *binarycodecdefs.Definitions) (any, string) {
	if text, ok := value.(string); ok {
		switch name {
		case "TransactionType":
			if code, err := defs.TransactionTypeCode(text); err == nil {
				return uint16(code), ""
			}
		case "LedgerEntryType":
			if code, err := defs.LedgerEntryTypeCode(text); err == nil {
				return uint16(code), ""
			}
		}
		if text == "" || text[0] < '0' || text[0] > '9' {
			return value, fmt.Sprintf("Field '%s' has invalid data.", path)
		}
		n, err := strconv.ParseUint(text, 10, 16)
		if err != nil {
			return value, fmt.Sprintf("Field '%s' has invalid data.", path)
		}
		return uint16(n), ""
	}

	negative, n, ok := integerNumericValue(value)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if negative || n > math.MaxUint16 {
		return value, fmt.Sprintf("Field '%s' has invalid data.", path)
	}
	return uint16(n), ""
}

func validateUInt32(name string, value any, path string, defs *binarycodecdefs.Definitions) (any, string) {
	if text, ok := value.(string); ok {
		if name == "PermissionValue" {
			if code, err := defs.DelegatablePermissionValue(text); err == nil {
				return uint32(code), ""
			}
		}
		n, err := strconv.ParseUint(text, 10, 32)
		if err != nil {
			return value, fmt.Sprintf("Field '%s' has invalid data.", path)
		}
		return uint32(n), ""
	}

	negative, n, ok := integerNumericValue(value)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if negative || n > math.MaxUint32 {
		return value, fmt.Sprintf("Field '%s' has invalid data.", path)
	}
	return uint32(n), ""
}

func validateUInt64(name string, value any, path string) (any, string) {
	if text, ok := value.(string); ok {
		base := 16
		if binarycodecdefs.IsBaseTenUInt64FieldName(name) {
			base = 10
		}
		n, err := strconv.ParseUint(text, base, 64)
		if err != nil {
			return value, fmt.Sprintf("Field '%s' has invalid data.", path)
		}
		return n, ""
	}

	negative, n, ok := integerNumericValue(value)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if negative {
		return value, fmt.Sprintf("Field '%s' has invalid data.", path)
	}
	return n, ""
}

func validateInt32(value any, path string) (any, string) {
	if text, ok := value.(string); ok {
		n, err := strconv.ParseInt(text, 10, 32)
		if err != nil {
			return value, fmt.Sprintf("Field '%s' has invalid data.", path)
		}
		return int32(n), ""
	}

	negative, magnitude, ok := integerNumericValue(value)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if (!negative && magnitude > math.MaxInt32) || (negative && magnitude > uint64(math.MaxInt32)+1) {
		return value, fmt.Sprintf("Field '%s' is out of range.", path)
	}
	n := int64(magnitude)
	if negative {
		n = -n
	}
	return int32(n), ""
}

func validateHash(value any, path string, size int) (any, string) {
	text, ok := value.(string)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if text == "" || text == "0" {
		return strings.Repeat("0", size*2), ""
	}
	decoded, err := hex.DecodeString(text)
	if err != nil || len(decoded) != size {
		return value, fmt.Sprintf("Field '%s' has invalid data.", path)
	}
	return value, ""
}

func validateBlob(value any, path string) (any, string) {
	text, ok := value.(string)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if len(text)%2 != 0 {
		text = "0" + text
	}
	if _, err := hex.DecodeString(text); err != nil {
		return value, fmt.Sprintf("Field '%s' has invalid data.", path)
	}
	return text, ""
}

func validateAccount(value any, path string) (any, string) {
	text, ok := value.(string)
	if !ok {
		return value, fmt.Sprintf("Field '%s' has bad type.", path)
	}
	if account, err := parseSerializedAccount(text); err == nil {
		return state.EncodeAccountIDSafe(account), ""
	}
	return value, fmt.Sprintf("Field '%s' has invalid data.", path)
}

func parseSerializedAccount(text string) ([20]byte, error) {
	if raw, ok := parseBaseUintHex(text, 20); ok {
		return [20]byte(raw), nil
	}
	return state.DecodeAccountID(text)
}

func integerNumericValue(value any) (negative bool, magnitude uint64, ok bool) {
	switch n := value.(type) {
	case json.Number:
		if strings.ContainsAny(n.String(), ".eE") {
			return false, 0, false
		}
		if strings.HasPrefix(n.String(), "-") {
			parsed, err := strconv.ParseInt(n.String(), 10, 32)
			if err != nil {
				return false, 0, false
			}
			return parsed < 0, uint64(-parsed), true
		}
		parsed, err := strconv.ParseUint(n.String(), 10, 32)
		return false, parsed, err == nil
	case int:
		return signedMagnitude(int64(n))
	case int8:
		return signedMagnitude(int64(n))
	case int16:
		return signedMagnitude(int64(n))
	case int32:
		return signedMagnitude(int64(n))
	case int64:
		return signedMagnitude(n)
	case uint:
		return false, uint64(n), true
	case uint8:
		return false, uint64(n), true
	case uint16:
		return false, uint64(n), true
	case uint32:
		return false, uint64(n), true
	case uint64:
		return false, n, true
	}
	return false, 0, false
}

func signedMagnitude(value int64) (negative bool, magnitude uint64, ok bool) {
	if value < 0 {
		return true, uint64(-(value + 1)) + 1, true
	}
	return false, uint64(value), true
}

// hexAccountToClassic reads a non-zero 160-bit hex account like base_uint
// parseHex and returns its classic address. rippled reads an amount issuer
// with toIssuer, which tries parseHex before base58 (AccountID.cpp:172-181).
// A zero account is not converted, so it keeps failing as it does today.
func hexAccountToClassic(text string) (string, bool) {
	decoded, ok := parseBaseUintHex(text, 20)
	if !ok || bytes.Equal(decoded, make([]byte, 20)) {
		return "", false
	}
	classic, err := addresscodec.EncodeAccountIDToClassicAddress(decoded)
	if err != nil {
		return "", false
	}
	return classic, true
}

// normalizePathSteps reads each path step like STParsedJSON. An account,
// asset or issuer that JsonCpp reads as false (null, "", [], {} or a string
// starting with NUL, json_value.cpp:836-848) is absent and dropped from the
// step, and strings are cut at their first NUL like asString. An account or
// issuer must be a string, read as 160-bit hex first and then as base58
// (STParsedJSON.cpp:813-834, 877-895). A zero account or issuer sets no step
// type bit, so it is dropped from the step. The path element's type fields and
// other ignored keys are omitted from the normalized representation.
func normalizePathSteps(paths []any, path string) string {
	for i, item := range paths {
		if item == nil {
			paths[i] = []any{}
			continue
		}
		steps, ok := item.([]any)
		if !ok {
			return fmt.Sprintf("Field '%s[%d]' must be a JSON array.", path, i)
		}
		if len(steps) > binarycodectypes.MaxJSONArrayElements {
			return fmt.Sprintf(
				"Field '%s[%d]' exceeds allowed JSON array size of %d elements per field.",
				path, i, binarycodectypes.MaxJSONArrayElements)
		}
		for j, step := range steps {
			element, ok := step.(map[string]any)
			if !ok || element == nil {
				return fmt.Sprintf("Field '%s[%d][%d]' is not a JSON object.", path, i, j)
			}
			name := fmt.Sprintf("%s[%d][%d]", path, i, j)
			normalized, message := parsePathElement(element, name, path)
			if message != "" {
				return message
			}
			steps[j] = normalized
		}
	}
	return ""
}

func parsePathElement(element map[string]any, name, path string) (map[string]any, string) {
	_, hasCurrency := element["currency"]
	_, hasMPT := element["mpt_issuance_id"]
	if hasCurrency && hasMPT {
		return nil, "Invalid Asset."
	}
	asset := "currency"
	if hasMPT {
		asset = "mpt_issuance_id"
	}

	step := make(map[string]any, 3)
	var mptIssuer []byte
	present := false
	for _, key := range []string{"account", asset, "issuer"} {
		value := element[key]
		if !jsonCppTrue(value) {
			continue
		}
		present = true
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Sprintf("Field '%s.%s' must be a string.", name, key)
		}
		text, _, _ = strings.Cut(text, "\x00")
		switch key {
		case "currency":
			// A full-width hexadecimal currency is opaque, including reserved values.
			if _, ok := parseBaseUintHex(text, 20); !ok {
				if _, err := binarycodectypes.SerializedTypeFor("Currency").FromJSON(text); err != nil {
					return nil, fmt.Sprintf("Field '%s.currency' has invalid data.", name)
				}
			}
			step[key] = text
		case "mpt_issuance_id":
			id, ok := parseBaseUintHex(text, 24)
			if !ok {
				return nil, fmt.Sprintf("Field '%s.mpt_issuance_id' has invalid data.", name)
			}
			mptIssuer = id[4:]
			if [20]byte(mptIssuer) == ([20]byte{}) {
				return nil, fmt.Sprintf("Field '%s.account' has invalid data.", name)
			}
			step[key] = text
		default:
			id, err := parseSerializedAccount(text)
			if err != nil {
				return nil, fmt.Sprintf("Field '%s.%s' has invalid data.", name, key)
			}
			if key == "issuer" && hasMPT {
				if mptIssuer == nil {
					return nil, fmt.Sprintf("Field '%s' has invalid data.", path)
				}
				if id != [20]byte(mptIssuer) {
					return nil, fmt.Sprintf("Field '%s.issuer' has invalid data.", name)
				}
			}
			if id != ([20]byte{}) {
				step[key] = state.EncodeAccountIDSafe(id)
			}
		}
	}
	if !present {
		return nil, fmt.Sprintf("Field '%s' has invalid data.", name)
	}
	return step, ""
}

// jsonCppTrue mirrors JsonCpp Value::operator bool (json_value.cpp:836-848):
// null, a string starting with NUL, and an empty array or object are false.
func jsonCppTrue(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case string:
		return value != "" && value[0] != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	}
	return true
}
