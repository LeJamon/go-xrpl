//revive:disable:var-naming
package types

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
)

// maxNestingDepth caps how deeply STObject/STArray containers may nest during
// decoding, mirroring rippled's limit (STVar.cpp:122, STObject.cpp:89). A field
// constructed at depth > maxNestingDepth is rejected.
const maxNestingDepth = 10

// STObject represents a map of serialized field instances, where each key is a field name
// and the associated value is the field's value. This structure allows us to represent nested
// and complex structures of the Ripple protocol.
type STObject struct {
	binarySerializer   *serdes.BinarySerializer
	source             fieldSource
	innerTemplateField string
}

// NewSTObject returns a new STObject with the given binary serializer.
func NewSTObject(bs *serdes.BinarySerializer) *STObject {
	return &STObject{binarySerializer: bs}
}

// NewDecodedSTObject encodes fields materialized from binary, including reserved currencies.
func NewDecodedSTObject(bs *serdes.BinarySerializer) *STObject {
	return &STObject{binarySerializer: bs, source: decodedFields}
}

// NewTrustedSTObject returns an STObject for protocol objects constructed by
// trusted internal code. It preserves all structural validation while skipping
// the JSON-input-only array element limit.
func NewTrustedSTObject(bs *serdes.BinarySerializer) *STObject {
	return &STObject{binarySerializer: bs, source: trustedFields}
}

// FromJSON serializes fields in canonical ordinal order.
func (t *STObject) FromJSON(json any) ([]byte, error) {
	jsonMap, ok := json.(map[string]any)
	if !ok {
		return nil, errNotValidJSON
	}
	var local [16]objectField
	fields, err := collectObjectFields(local[:0], jsonMap)
	if err != nil {
		return nil, err
	}
	if t.innerTemplateField != "" {
		values := make(map[string]any, len(fields))
		fieldOrder := make([]string, 0, len(fields))
		kept := fields[:0]
		for _, field := range fields {
			name := field.def.FieldName
			if isDiscardableInnerField(name) || isDefaultInnerField(t.innerTemplateField, name, field.value) {
				continue
			}
			values[name] = field.value
			fieldOrder = append(fieldOrder, name)
			kept = append(kept, field)
		}
		fields = kept
		slices.Sort(fieldOrder)
		if err := validateObjectTemplate(t.innerTemplateField, values, fieldOrder); err != nil {
			return nil, err
		}
	}

	for _, field := range fields {
		v, fieldValue := field.def, field.value
		if !v.IsSerialized {
			continue
		}

		st := t.source.serializedType(v.Type)
		if st == nil {
			return nil, fmt.Errorf("unknown type %q for field %q", v.Type, v.FieldName)
		}
		if v.Type == "STObject" {
			object, ok := fieldValue.(map[string]any)
			if !ok || object == nil {
				return nil, errNotValidJSON
			}
			st.(*STObject).innerTemplateField = v.FieldName
		}
		if t.source == jsonFields {
			if err := checkJSONArraySize(v.FieldName, v.Type, fieldValue); err != nil {
				return nil, err
			}
		}
		b, err := t.source.encode(st, fieldValue)
		if err != nil {
			return nil, err
		}
		err = t.binarySerializer.WriteFieldAndValue(*v, b)
		if err != nil {
			return nil, err
		}
	}
	return t.binarySerializer.Bytes(), nil
}

// checkJSONArraySize enforces MaxJSONArrayElements on a JSON array field before
// it is serialized, mirroring rippled's per-array-field maxSTParsedJSONArraySize
// cap. Only STArray/Vector256/PathSet field values are JSON arrays; the outer
// PathSet array is capped here, its inner paths in PathSet.FromJSON.
func checkJSONArraySize(fieldName, fieldType string, value any) error {
	switch fieldType {
	case "STArray", "Vector256", "PathSet":
		if n, ok := jsonArrayLen(value); ok && n > MaxJSONArrayElements {
			return &JSONArrayTooLargeError{Field: fieldName}
		}
	}
	return nil
}

// jsonArrayLen reports the length of a JSON array value in any of the shapes the
// codec accepts, or (0, false) if the value is not an array.
func jsonArrayLen(value any) (int, bool) {
	switch v := value.(type) {
	case []any:
		return len(v), true
	case []map[string]any:
		return len(v), true
	case []string:
		return len(v), true
	default:
		return 0, false
	}
}

// ToJSON decodes an object. A nested object ends at its marker and a top-level
// object ends at the end of the input.
func (t *STObject) ToJSON(p *serdes.BinaryParser, opts ...int) (any, error) {
	depth := 0
	if len(opts) > 0 {
		depth = opts[0]
	}
	m, _, err := t.toJSON(p, depth, "")
	return m, err
}

// ToJSONStrict decodes a top-level object.
func (t *STObject) ToJSONStrict(p *serdes.BinaryParser) (map[string]any, error) {
	return t.toJSONStrict(p, "")
}

// ToJSONStrictWithTemplate decodes a top-level object and validates it against
// a registered object template.
func (t *STObject) ToJSONStrictWithTemplate(p *serdes.BinaryParser, templateName string) (map[string]any, error) {
	if _, ok := objectTemplates[templateName]; !ok {
		return nil, fmt.Errorf("unknown object template %q", templateName)
	}
	return t.toJSONStrict(p, templateName)
}

func (t *STObject) toJSONStrict(p *serdes.BinaryParser, templateName string) (map[string]any, error) {
	m, fieldOrder, err := t.toJSON(p, 0, templateName)
	if err != nil {
		return nil, err
	}
	if templateName != "" {
		if err := validateObjectTemplate(templateName, m, fieldOrder); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (t *STObject) toJSON(p *serdes.BinaryParser, depth int, templateName string) (map[string]any, []string, error) {
	m := make(map[string]any)
	_, trackOrder := objectTemplates[templateName]
	var fieldOrder []string

	for p.HasMore() {
		fi, err := p.ReadField()
		if err != nil {
			return nil, nil, fmt.Errorf("ReadField error: %w", err)
		}

		if fi.FieldName == "ObjectEndMarker" {
			if depth == 0 {
				return nil, nil, errStrayEndMarker
			}
			return m, fieldOrder, nil
		}
		if fi.FieldName == "ArrayEndMarker" {
			return nil, nil, errIllegalArrayEndMarker
		}

		// Each field is constructed one level deeper than its parent. rippled
		// rejects here, before parsing the field's value, when that level exceeds
		// the cap (STVar.cpp:122) — the guard that prevents unbounded recursion.
		childDepth := depth + 1
		if childDepth > maxNestingDepth {
			return nil, nil, errMaxNestingDepth
		}

		// rippled rejects an object that carries the same field twice — a key
		// serialization invariant (STObject.cpp:283-293). A map cannot represent
		// duplicates anyway, so detect it before the second value silently
		// overwrites the first and the re-encoding drops a field.
		if _, dup := m[fi.FieldName]; dup {
			return nil, nil, fmt.Errorf("duplicate field detected: %q", fi.FieldName)
		}

		st := SerializedTypeFor(fi.Type)
		if st == nil {
			return nil, nil, fmt.Errorf("unknown type %q for field %q", fi.Type, fi.FieldName)
		}

		var res any
		if fi.IsVLEncoded {
			vlen, err := p.ReadVariableLength()
			if err != nil {
				return nil, nil, fmt.Errorf("ReadVariableLength error for field %q: %w", fi.FieldName, err)
			}
			res, err = st.ToJSON(p, vlen)
			if err != nil {
				return nil, nil, fmt.Errorf("ToJSON error for VL field %q (type=%s, vlen=%d): %w", fi.FieldName, fi.Type, vlen, err)
			}
		} else {
			switch fi.Type {
			case "STObject":
				var childOrder []string
				res, childOrder, err = st.(*STObject).toJSON(p, childDepth, fi.FieldName)
				if err == nil {
					err = validateObjectTemplate(fi.FieldName, res.(map[string]any), childOrder)
				}
			case "STArray":
				res, err = st.ToJSON(p, childDepth)
			default:
				res, err = st.ToJSON(p)
			}
			if err != nil {
				return nil, nil, fmt.Errorf("ToJSON error for field %q (type=%s): %w", fi.FieldName, fi.Type, err)
			}
		}
		res, err = enumToStr(fi.FieldName, res, p.NumericUnknownEnums())
		if err != nil {
			return nil, nil, err
		}

		res = coerceUInt64BaseTen(fi.Type, fi.FieldName, res)

		m[fi.FieldName] = res
		if trackOrder {
			fieldOrder = append(fieldOrder, fi.FieldName)
		}
	}
	if depth > 0 {
		return nil, nil, errMissingObjectEndMarker
	}
	return m, fieldOrder, nil
}

// coerceUInt64BaseTen converts the lowercase-hex string produced by
// UInt64.ToJSON into the decimal string rippled emits for SFields flagged
// sMD_BaseTen — see rippled src/libxrpl/protocol/STInteger.cpp:246 and the
// rippled SField definitions in include/xrpl/protocol/detail/sfields.macro.
// A no-op for any other field/type combination.
func coerceUInt64BaseTen(fieldType, fieldName string, value any) any {
	if fieldType != "UInt64" {
		return value
	}
	if !definitions.IsBaseTenUInt64FieldName(fieldName) {
		return value
	}
	s, ok := value.(string)
	if !ok {
		return value
	}
	n, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return value
	}
	return strconv.FormatUint(n, 10)
}

type objectField struct {
	def   *definitions.FieldInstance
	value any
}

func collectObjectFields(fields []objectField, input map[string]any) ([]objectField, error) {
	resolved, err := resolveXAddresses(input)
	if err != nil {
		return nil, err
	}
	defs := definitions.Get()
	if len(resolved) > cap(fields) {
		fields = make([]objectField, 0, len(resolved))
	}
	for name, value := range resolved {
		def, err := defs.FieldInstanceByName(name)
		if err != nil {
			return nil, err
		}
		value, err = parseSpecialFields(name, value)
		if err != nil {
			return nil, err
		}
		fields = append(fields, objectField{def, value})
	}
	slices.SortStableFunc(fields, func(a, b objectField) int {
		return cmp.Compare(a.def.Ordinal, b.def.Ordinal)
	})
	return fields, nil
}

func resolveXAddresses(json map[string]any) (map[string]any, error) {
	var processedJSON map[string]any
	for k, v := range json {
		strVal, ok := v.(string)
		if !ok || !addresscodec.IsValidXAddress(strVal) {
			continue
		}
		classicAddr, tag, _, err := addresscodec.XAddressToClassicAddressWithTagPresence(strVal)
		if err != nil {
			return nil, fmt.Errorf("failed to decode X-address for field %s: %w", k, err)
		}
		if processedJSON == nil {
			processedJSON = maps.Clone(json)
		}
		processedJSON[k] = classicAddr
		if tag != nil {
			tagValue := *tag
			var tagFieldName string
			switch k {
			case "Destination":
				tagFieldName = "DestinationTag"
			case "Account":
				tagFieldName = "SourceTag"
			default:
				return nil, fmt.Errorf("%s cannot have an associated tag", k)
			}
			if existingTag, exists := processedJSON[tagFieldName]; exists {
				existingTagValue, err := uint32FromJSON(existingTag)
				if err != nil {
					return nil, err
				}
				if existingTagValue != tagValue {
					return nil, fmt.Errorf("duplicate %s: X-address tag (%d) does not match existing tag (%v)", tagFieldName, tagValue, existingTag)
				}
			}
			processedJSON[tagFieldName] = tagValue
		}
	}

	if processedJSON == nil {
		return json, nil
	}
	return processedJSON, nil
}

// parseSpecialFields is a helper function that handles special fields that need type parsing.
func parseSpecialFields(k string, v any) (any, error) {
	if k == "PermissionValue" {
		if strValue, ok := v.(string); ok {
			if permissionValue, err := definitions.Get().DelegatablePermissionValue(strValue); err == nil {
				return uint32(permissionValue), nil
			}
			// A value with no registered name may be supplied in its decimal form
			// (the round-trip of an unknown sfPermissionValue). Parse it as a plain
			// UINT32 so it re-encodes rather than erroring.
			n, err := strconv.ParseUint(strValue, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("PermissionValue: unknown permission %q", strValue)
			}
			return uint32(n), nil
		}
	}

	// Resolve LedgerEntryType strings to their correct ledger entry type code.
	// UInt16.FromJSON tries transaction types first, which causes collisions for
	// names shared by both maps (e.g., "DepositPreauth" is tx type 19 but ledger
	// entry type 112). By resolving here we guarantee the ledger entry map wins.
	if k == "LedgerEntryType" {
		if strValue, ok := v.(string); ok {
			code, err := definitions.Get().LedgerEntryTypeCode(strValue)
			if err != nil {
				return nil, err
			}
			return int(code), nil
		}
	}

	// For UInt64 SFields rippled emits as decimal (sMD_BaseTen — sfMPTAmount,
	// sfMaximumAmount, sfOutstandingAmount, sfLockedAmount), accept the decimal
	// string and hand UInt64.FromJSON a numeric value so it skips its default
	// base-16 string parse. See rippled STParsedJSON.cpp:441-449.
	if definitions.IsBaseTenUInt64FieldName(k) {
		if strValue, ok := v.(string); ok {
			n, err := strconv.ParseUint(strValue, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			return n, nil
		}
	}

	return v, nil
}

// enumToStr is a helper function that takes a field name and its associated value,
// and returns a string representation of the value if the field is an enumerated type
// (i.e., TransactionType, TransactionResult, LedgerEntryType, PermissionValue).
// If the field is not an enumerated type, the original value is returned.
func enumToStr(fieldName string, value any, numericUnknown bool) (any, error) {
	switch fieldName {
	case "TransactionType", "TransactionResult", "LedgerEntryType":
		code, ok := value.(int)
		if !ok {
			return nil, fmt.Errorf("%s: expected int code but got %T", fieldName, value)
		}
		var name string
		var err error
		switch fieldName {
		case "TransactionType":
			name, err = definitions.Get().TransactionTypeName(int32(code))
		case "TransactionResult":
			name, err = definitions.Get().TransactionResultName(int32(code))
		default:
			name, err = definitions.Get().LedgerEntryTypeName(int32(code))
		}
		if err != nil && numericUnknown {
			return value, nil
		}
		return name, err
	case "PermissionValue":
		code, ok := value.(uint32)
		if !ok {
			return nil, fmt.Errorf("PermissionValue: expected uint32 but got %T", value)
		}
		// Convert the permission value to its name when one is registered.
		if name, err := definitions.Get().DelegatablePermissionName(int32(code)); err == nil {
			return name, nil
		}
		if numericUnknown {
			return code, nil
		}
		// sfPermissionValue is a plain UINT32; a value with no registered name is
		// still valid on the wire. Emit its decimal form so it round-trips through
		// the string-typed struct field and reaches the delegatability check
		// rather than failing to decode.
		return strconv.FormatUint(uint64(code), 10), nil
	default:
		return value, nil
	}
}
