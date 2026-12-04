package handlers

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	binarycodecdefs "github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	binarycodectypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
)

func TestSerializedFieldParseMessageLeafValidation(t *testing.T) {
	tests := []struct {
		name    string
		field   string
		value   any
		message string
	}{
		{
			name:    "UInt32 bad type",
			field:   "Sequence",
			value:   []any{},
			message: "Field 'tx_json.Sequence' has bad type.",
		},
		{
			name:    "UInt32 invalid string data",
			field:   "Sequence",
			value:   "4294967296",
			message: "Field 'tx_json.Sequence' has invalid data.",
		},
		{name: "permission numeric string", field: "PermissionValue", value: "60000", message: "Field 'tx_json.PermissionValue' has invalid data."},
		{name: "invalid permission sentinel", field: "PermissionValue", value: "Invalid", message: "Field 'tx_json.PermissionValue' has invalid data."},
		{name: "invalid transaction sentinel", field: "TransactionType", value: "Invalid", message: "Field 'tx_json.TransactionType' has invalid data."},
		{
			name:    "UInt8 out of range",
			field:   "CloseResolution",
			value:   json.Number("256"),
			message: "Field 'tx_json.CloseResolution' is out of range.",
		},
		{
			name:    "transaction type does not accept ledger entry name",
			field:   "TransactionType",
			value:   "AccountRoot",
			message: "Field 'tx_json.TransactionType' has invalid data.",
		},
		{
			name:    "UInt16 string does not accept leading plus",
			field:   "SignerWeight",
			value:   "+1",
			message: "Field 'tx_json.SignerWeight' has invalid data.",
		},
		{
			name:    "hash bad type",
			field:   "InvoiceID",
			value:   []any{},
			message: "Field 'tx_json.InvoiceID' has bad type.",
		},
		{
			name:    "hash invalid data",
			field:   "InvoiceID",
			value:   "not-hex",
			message: "Field 'tx_json.InvoiceID' has invalid data.",
		},
		{
			name:    "an empty vector element is not a hash",
			field:   "CredentialIDs",
			value:   []any{""},
			message: "Field 'tx_json.CredentialIDs' has invalid data.",
		},
		{
			name:    "UInt8 string with a digit prefix and trailing text",
			field:   "TickSize",
			value:   "0x05",
			message: "Field 'tx_json.TickSize' has invalid data.",
		},
		{
			name:    "UInt8 empty string",
			field:   "TickSize",
			value:   "",
			message: "Field 'tx_json.TickSize' has invalid data.",
		},
		{
			name:    "UInt8 string without a digit prefix",
			field:   "TickSize",
			value:   "x5",
			message: "Field 'tx_json.TickSize' has bad type.",
		},
		{
			name:    "transaction result below uint8",
			field:   "TransactionResult",
			value:   "temMALFORMED",
			message: "Field 'tx_json.TransactionResult' is out of range.",
		},
		{
			name:    "unknown transaction result",
			field:   "TransactionResult",
			value:   "tecNOT_A_RESULT",
			message: "Field 'tx_json.TransactionResult' is out of range.",
		},
		{
			name:    "odd-length blob with invalid hex",
			field:   "Domain",
			value:   "12z",
			message: "Field 'tx_json.Domain' has invalid data.",
		},
		{
			name:    "account zero with padding",
			field:   "RegularKey",
			value:   "00",
			message: "Field 'tx_json.RegularKey' has invalid data.",
		},
		{
			name:    "blob bad type",
			field:   "Domain",
			value:   []any{},
			message: "Field 'tx_json.Domain' has bad type.",
		},
		{
			name:    "blob invalid data",
			field:   "Domain",
			value:   "GG",
			message: "Field 'tx_json.Domain' has invalid data.",
		},
		{
			name:    "account bad type",
			field:   "Destination",
			value:   []any{},
			message: "Field 'tx_json.Destination' has bad type.",
		},
		{
			name:    "account invalid data",
			field:   "Destination",
			value:   "not-an-account",
			message: "Field 'tx_json.Destination' has invalid data.",
		},
		{
			name:    "amount invalid object data",
			field:   "Amount",
			value:   map[string]any{"currency": "USD", "value": "1"},
			message: "Field 'tx_json.Amount' has invalid data.",
		},
		{
			name:    "native amount above supply cap",
			field:   "Amount",
			value:   "100000000000000001",
			message: "Field 'tx_json.Amount' has invalid data.",
		},
		{
			name:  "numeric amount",
			field: "Fee",
			value: json.Number("50"),
		},
		{
			name:    "numeric amount outside JSON uint range",
			field:   "Fee",
			value:   json.Number("4294967296"),
			message: "Field 'tx_json.Fee' has invalid data.",
		},
		{
			name:    "numeric amount exponent",
			field:   "Fee",
			value:   json.Number("1e2"),
			message: "Field 'tx_json.Fee' has invalid data.",
		},
		{
			name:  "string amount integral exponent",
			field: "Fee",
			value: "1e2",
		},
		{
			name:    "string amount leading zero",
			field:   "Fee",
			value:   "010",
			message: "Field 'tx_json.Fee' has invalid data.",
		},
		{
			name:    "path step account not a string",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"account": json.Number("5")}}},
			message: "Field 'tx_json.Paths[0][0].account' must be a string.",
		},
		{
			name:    "path step issuer of two hex digits",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"currency": "USD", "issuer": "00"}}},
			message: "Field 'tx_json.Paths[0][0].issuer' has invalid data.",
		},
		{
			name:    "path step account neither hex nor base58",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"currency": "USD"}}, []any{map[string]any{"account": "rBADxxxx"}}},
			message: "Field 'tx_json.Paths[1][0].account' has invalid data.",
		},
		{
			name:    "path step with only empty values",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"currency": "USD"}, map[string]any{"account": "", "issuer": nil}}},
			message: "Field 'tx_json.Paths[0][1]' has invalid data.",
		},
		{
			name:    "path step with only empty containers",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"account": []any{}, "currency": "\x00USD", "issuer": map[string]any{}}}},
			message: "Field 'tx_json.Paths[0][0]' has invalid data.",
		},
		{
			name:    "path step with only an empty MPT",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"mpt_issuance_id": ""}}},
			message: "Field 'tx_json.Paths[0][0]' has invalid data.",
		},
		{
			name:    "path step account of false",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"account": false, "currency": "USD"}}},
			message: "Field 'tx_json.Paths[0][0].account' must be a string.",
		},
		{
			name:    "path step account of a non-empty array",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"account": []any{json.Number("1")}, "currency": "USD"}}},
			message: "Field 'tx_json.Paths[0][0].account' must be a string.",
		},
		{
			name:    "path step currency and MPT members conflict before value parsing",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"currency": "USD", "mpt_issuance_id": nil, "account": json.Number("1")}}},
			message: "Invalid Asset.",
		},
		{
			name:    "path step MPT with a zero embedded issuer",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"mpt_issuance_id": "000000010000000000000000000000000000000000000000"}}},
			message: "Field 'tx_json.Paths[0][0].account' has invalid data.",
		},
		{
			name:  "path step MPT issuer mismatch",
			field: "Paths",
			value: []any{[]any{map[string]any{
				"mpt_issuance_id": "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8",
				"issuer":          "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			}}},
			message: "Field 'tx_json.Paths[0][0].issuer' has invalid data.",
		},
		{
			name:    "path step issuer with a null MPT ID",
			field:   "Paths",
			value:   []any{[]any{map[string]any{"mpt_issuance_id": nil, "issuer": "0"}}},
			message: "Field 'tx_json.Paths' has invalid data.",
		},
		{
			name:    "path step is not an object",
			field:   "Paths",
			value:   []any{[]any{nil}},
			message: "Field 'tx_json.Paths[0][0]' is not a JSON object.",
		},
		{
			name:    "inner path is not an array",
			field:   "Paths",
			value:   []any{nil, map[string]any{}},
			message: "Field 'tx_json.Paths[1]' must be a JSON array.",
		},
	}

	defs := binarycodecdefs.Get()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := map[string]any{test.field: test.value}
			if got := serializedFieldParseMessage(object, "tx_json", defs); got != test.message {
				t.Fatalf("message = %q, want %q", got, test.message)
			}
		})
	}
}

func TestSerializedFieldParseMessageNormalizesParsedValues(t *testing.T) {
	tests := []struct {
		name  string
		field string
		value any
		want  any
	}{
		{
			name:  "zero MPT issuance ID",
			field: "Amount",
			value: map[string]any{"mpt_issuance_id": "0", "value": "1"},
			want:  map[string]any{"mpt_issuance_id": strings.Repeat("0", 48), "value": "1"},
		},
		{name: "empty amount array defaults to zero", field: "Amount", value: []any{}, want: "0"},
		{name: "UInt32 leading plus", field: "Sequence", value: "+1", want: uint32(1)},
		{name: "numeric permission", field: "PermissionValue", value: json.Number("60000"), want: uint32(60000)},
		{name: "transaction permission", field: "PermissionValue", value: "Payment", want: uint32(1)},
		{name: "Hash128 empty string", field: "EmailHash", value: "", want: strings.Repeat("0", 32)},
		{name: "Hash128 zero", field: "EmailHash", value: "0", want: strings.Repeat("0", 32)},
		{name: "Hash160 zero", field: "TakerPaysCurrency", value: "0", want: strings.Repeat("0", 40)},
		{name: "Hash192 empty string", field: "MPTokenIssuanceID", value: "", want: strings.Repeat("0", 48)},
		{name: "Hash192 zero", field: "MPTokenIssuanceID", value: "0", want: strings.Repeat("0", 48)},
		{name: "Hash256 empty string", field: "InvoiceID", value: "", want: strings.Repeat("0", 64)},
		{name: "Hash256 zero", field: "VaultID", value: "0", want: strings.Repeat("0", 64)},
		{
			name:  "vector of zero hashes",
			field: "CredentialIDs",
			value: []any{"0", json.Number("-0"), "0\x00tail"},
			want:  []any{strings.Repeat("0", 64), strings.Repeat("0", 64), strings.Repeat("0", 64)},
		},
		{name: "odd-length blob", field: "Domain", value: "616", want: "0616"},
		{name: "single digit blob", field: "Domain", value: "A", want: "0A"},
		{name: "even-length blob", field: "Domain", value: "6162", want: "6162"},
		{name: "account zero", field: "RegularKey", value: "0", want: "rrrrrrrrrrrrrrrrrrrrrhoLvTp"},
		{name: "account hex", field: "RegularKey", value: strings.Repeat("ab", 20), want: "rGe5Ug6AUNqjGSs6DZrgrSM9n6aEUMMzvf"},
		{name: "account base58", field: "Destination", value: "rGe5Ug6AUNqjGSs6DZrgrSM9n6aEUMMzvf", want: "rGe5Ug6AUNqjGSs6DZrgrSM9n6aEUMMzvf"},
		{
			name:  "path step with only a zero account becomes an empty step",
			field: "Paths",
			value: []any{[]any{map[string]any{"account": "0", "type": 1, "type_hex": "01"}}},
			want:  []any{[]any{map[string]any{}}},
		},
		{
			name:  "null inner path becomes an empty path",
			field: "Paths",
			value: []any{nil},
			want:  []any{[]any{}},
		},
		{name: "UInt8 decimal string with a leading zero", field: "TickSize", value: "05", want: uint8(5)},
		{name: "transaction result name", field: "TransactionResult", value: "tecCLAIM", want: uint8(100)},
		{
			name:  "amount issuer in hex",
			field: "Amount",
			value: map[string]any{"currency": "USD", "issuer": "F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F", "value": "1"},
			want:  map[string]any{"currency": "USD", "issuer": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "value": "1"},
		},
		{
			name:  "amount issuer in lowercase hex",
			field: "LimitAmount",
			value: map[string]any{"currency": "USD", "issuer": "f51dfc2a09d62cbba1dfbdd4691dac96ad98b90f", "value": "1"},
			want:  map[string]any{"currency": "USD", "issuer": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "value": "1"},
		},
		{
			name:  "amount issuer zero hex",
			field: "Amount",
			value: map[string]any{"currency": "USD", "issuer": strings.Repeat("0", 40), "value": "1"},
			want:  map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp", "value": "1"},
		},
		{
			name:  "amount issuer zero shorthand",
			field: "LimitAmount",
			value: map[string]any{"currency": "USD", "issuer": "0", "value": "1"},
			want:  map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp", "value": "1"},
		},
		{
			name:  "amount string zero issuer",
			field: "SendMax",
			value: "1/USD/0",
			want:  map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp", "value": "1"},
		},
		{
			name:  "amount array zero issuer",
			field: "DeliverMin",
			value: []any{"1", "USD", "0"},
			want:  map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp", "value": "1"},
		},
		{
			name:  "path step account and issuer in hex",
			field: "Paths",
			value: []any{[]any{
				map[string]any{"account": "b5f762798a53d543a014caf8b297cff8f2f937e8"},
				map[string]any{"currency": "USD", "issuer": "F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F"},
			}},
			want: []any{[]any{
				map[string]any{"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				map[string]any{"currency": "USD", "issuer": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"},
			}},
		},
		{
			name:  "path step zero issuer is dropped",
			field: "Paths",
			value: []any{[]any{map[string]any{"currency": "USD", "issuer": "0"}}},
			want:  []any{[]any{map[string]any{"currency": "USD"}}},
		},
		{
			name:  "path step zero accounts in every form are dropped",
			field: "Paths",
			value: []any{
				[]any{map[string]any{"account": "0", "currency": "USD"}},
				[]any{map[string]any{"currency": "XRP", "issuer": strings.Repeat("0", 40)}},
				[]any{map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp"}},
			},
			want: []any{
				[]any{map[string]any{"currency": "USD"}},
				[]any{map[string]any{"currency": "XRP"}},
				[]any{map[string]any{"currency": "USD"}},
			},
		},
		{
			name:  "path step empty values are dropped",
			field: "Paths",
			value: []any{
				[]any{map[string]any{"account": "", "currency": "USD"}},
				[]any{map[string]any{"account": nil, "currency": "USD"}},
				[]any{map[string]any{"account": []any{}, "currency": "USD"}},
				[]any{map[string]any{"currency": "USD", "issuer": map[string]any{}}},
				[]any{map[string]any{"account": "\x00x", "currency": "USD"}},
			},
			want: []any{
				[]any{map[string]any{"currency": "USD"}},
				[]any{map[string]any{"currency": "USD"}},
				[]any{map[string]any{"currency": "USD"}},
				[]any{map[string]any{"currency": "USD"}},
				[]any{map[string]any{"currency": "USD"}},
			},
		},
		{
			name:  "path step empty assets are dropped",
			field: "Paths",
			value: []any{
				[]any{map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "currency": ""}},
				[]any{map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "currency": nil}},
				[]any{map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "mpt_issuance_id": ""}},
			},
			want: []any{
				[]any{map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}},
				[]any{map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}},
				[]any{map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}},
			},
		},
		{
			name:  "path step strings are cut at NUL",
			field: "Paths",
			value: []any{[]any{
				map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK\x00x"},
				map[string]any{"currency": "USD\x00x", "issuer": "F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F\x00x"},
			}},
			want: []any{[]any{
				map[string]any{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"},
				map[string]any{"currency": "USD", "issuer": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"},
			}},
		},
		{
			name:  "path step ignored keys are removed",
			field: "Paths",
			value: []any{[]any{map[string]any{
				"account":  "b5f762798a53d543a014caf8b297cff8f2f937e8",
				"type":     1,
				"type_hex": "01",
				"ignored":  "value",
			}}},
			want: []any{[]any{map[string]any{
				"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			}}},
		},
	}

	defs := binarycodecdefs.Get()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := map[string]any{test.field: test.value}
			if message := serializedFieldParseMessage(object, "tx_json", defs); message != "" {
				t.Fatalf("message = %q, want success", message)
			}
			if got := object[test.field]; !reflect.DeepEqual(got, test.want) {
				t.Fatalf("%s = %#v, want %#v", test.field, got, test.want)
			}
		})
	}
}

func TestSerializedFieldParseMessageCanonicalizesNativeAmount(t *testing.T) {
	object := map[string]any{"Fee": "1e2"}
	if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("message = %q, want success", message)
	}
	if got := object["Fee"]; got != "100" {
		t.Fatalf("Fee = %#v, want canonical drops string", got)
	}
}

func TestSerializedFieldParseMessagePathArrayLimits(t *testing.T) {
	outer := make([]any, binarycodectypes.MaxJSONArrayElements+1)
	if got := serializedFieldParseMessage(
		map[string]any{"Paths": outer}, "tx_json", binarycodecdefs.Get(),
	); got != "Field 'tx_json.Paths' exceeds allowed JSON array size of 512 elements per field." {
		t.Fatalf("outer limit message = %q", got)
	}

	inner := make([]any, binarycodectypes.MaxJSONArrayElements+1)
	for i := range inner {
		inner[i] = map[string]any{"currency": "USD"}
	}
	if got := serializedFieldParseMessage(
		map[string]any{"Paths": []any{inner}}, "tx_json", binarycodecdefs.Get(),
	); got != "Field 'tx_json.Paths[0]' exceeds allowed JSON array size of 512 elements per field." {
		t.Fatalf("inner limit message = %q", got)
	}
}

func TestSerializedFieldParseMessageCanonicalizesIssuedAmountString(t *testing.T) {
	object := map[string]any{"Amount": "1/USD/rMRxj8jED6ZCjtjgFxB4cz1MGVNtYqCEyS"}
	if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("message = %q, want success", message)
	}
	want := map[string]any{
		"value":    "1",
		"currency": "USD",
		"issuer":   "rMRxj8jED6ZCjtjgFxB4cz1MGVNtYqCEyS",
	}
	if got := object["Amount"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("Amount = %#v, want %#v", got, want)
	}
}

func TestSerializedFieldParseMessagePreservesIssuedAmountObject(t *testing.T) {
	object := map[string]any{
		"Amount": map[string]any{
			"value":    "1e2",
			"currency": "USD",
			"issuer":   "rMRxj8jED6ZCjtjgFxB4cz1MGVNtYqCEyS",
		},
	}
	if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("message = %q, want success", message)
	}
	want := map[string]any{
		"value":    "1e2",
		"currency": "USD",
		"issuer":   "rMRxj8jED6ZCjtjgFxB4cz1MGVNtYqCEyS",
	}
	if got := object["Amount"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("Amount = %#v, want %#v", got, want)
	}
}

func TestSerializedFieldParseMessageCanonicalizesMPTObject(t *testing.T) {
	object := map[string]any{
		"Amount": map[string]any{
			"mpt_issuance_id": "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8",
			"value":           "1e2",
		},
	}
	if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("message = %q, want success", message)
	}
	want := map[string]any{
		"value":           "100",
		"mpt_issuance_id": "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8",
	}
	if got := object["Amount"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("Amount = %#v, want %#v", got, want)
	}
}

func TestSerializedFieldParseMessageMPTObjectValidation(t *testing.T) {
	const issuanceID = "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	valid := func(value any) map[string]any {
		return map[string]any{
			"mpt_issuance_id": issuanceID,
			"value":           value,
		}
	}

	tests := []struct {
		name   string
		value  any
		mutate func(map[string]any)
		valid  bool
	}{
		{name: "numeric value", value: json.Number("100"), valid: true},
		{name: "maximum value", value: "9223372036854775807", valid: true},
		{name: "zero at int32 exponent limit", value: "0e2147483647", valid: true},
		{name: "numeric exponent", value: json.Number("1e2")},
		{name: "fractional value", value: "1.5"},
		{name: "out of range", value: "9223372036854775808"},
		{name: "zero exponent outside int32", value: "0e2147483648"},
		{name: "missing value", mutate: func(object map[string]any) { delete(object, "value") }},
		{name: "mixed currency", value: "1e2", mutate: func(object map[string]any) { object["currency"] = "USD" }},
		{name: "invalid identifier", value: "1e2", mutate: func(object map[string]any) {
			object["mpt_issuance_id"] = "not-an-issuance-id"
		}},
		{name: "non-string identifier", value: "1e2", mutate: func(object map[string]any) {
			object["mpt_issuance_id"] = json.Number("1")
		}},
		{name: "reserved currency", value: "1e2", mutate: func(object map[string]any) {
			delete(object, "mpt_issuance_id")
			object["currency"] = "XRP"
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := valid(test.value)
			if test.mutate != nil {
				test.mutate(object)
			}
			message := serializedFieldParseMessage(map[string]any{"Amount": object}, "tx_json", binarycodecdefs.Get())
			if test.valid {
				if message != "" {
					t.Fatalf("message = %q, want success", message)
				}
				return
			}
			if message != "Field 'tx_json.Amount' has invalid data." {
				t.Fatalf("message = %q, want invalid amount data", message)
			}
		})
	}
}

func TestSerializedFieldParseMessageInnerTemplate(t *testing.T) {
	object := map[string]any{
		"Signers": []any{
			map[string]any{
				"Signer": map[string]any{
					"SigningPubKey": "",
					"TxnSignature":  "",
				},
			},
		},
	}
	want := "Error at 'tx_json.Signers.[0].Signer'. Object 'Signer' contents did not meet requirements for that type."
	if got := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

func TestSerializedFieldParseMessageRejectsInvalidArrayWrappers(t *testing.T) {
	tests := []struct {
		name    string
		wrapper map[string]any
		want    string
	}{
		{
			name: "multiple wrappers",
			wrapper: map[string]any{
				"Memo":   map[string]any{},
				"Signer": map[string]any{},
			},
			want: "Field 'tx_json.Memos[0]' must be an object with a single key/object value.",
		},
		{
			name:    "non STObject wrapper",
			wrapper: map[string]any{"Account": map[string]any{}},
			want: "Item 'tx_json.Memos.[0].Account' at index 0 is not an object.  " +
				"Arrays may only contain objects.",
		},
		{
			name:    "funded gets wrapper",
			wrapper: map[string]any{"taker_gets_funded": map[string]any{}},
			want:    "Field 'tx_json.Memos.taker_gets_funded' is unknown.",
		},
		{
			name:    "funded pays wrapper",
			wrapper: map[string]any{"taker_pays_funded": map[string]any{}},
			want:    "Field 'tx_json.Memos.taker_pays_funded' is unknown.",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := map[string]any{"Memos": []any{test.wrapper}}
			if got := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); got != test.want {
				t.Fatalf("message = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSerializedFieldParseMessageNullInnerObjectSemantics(t *testing.T) {
	direct := map[string]any{"Memo": nil}
	want := "Field 'tx_json.Memo' is not a JSON object."
	if message := serializedFieldParseMessage(direct, "tx_json", binarycodecdefs.Get()); message != want {
		t.Fatalf("direct message = %q, want %q", message, want)
	}
	var typedNil map[string]any
	direct = map[string]any{"Memo": typedNil}
	if message := serializedFieldParseMessage(direct, "tx_json", binarycodecdefs.Get()); message != want {
		t.Fatalf("typed-nil direct message = %q, want %q", message, want)
	}

	wrapper := map[string]any{"Memo": typedNil}
	array := map[string]any{"Memos": []any{wrapper}}
	if message := serializedFieldParseMessage(array, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("array message = %q", message)
	}
	if !reflect.DeepEqual(wrapper["Memo"], map[string]any{}) {
		t.Fatalf("array Memo = %#v, want empty object", wrapper["Memo"])
	}
}

func TestSerializedFieldParseMessageCanonicalizesInnerDiscardable(t *testing.T) {
	entry := map[string]any{
		"Account":      "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"hash":         "0000000000000000000000000000000000000000000000000000000000000000",
		"SignerWeight": json.Number("1"),
	}
	object := map[string]any{
		"SignerEntries": []any{map[string]any{"SignerEntry": entry}},
	}
	if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("message = %q, want success", message)
	}
	if _, ok := entry["hash"]; ok {
		t.Fatal("discardable hash was not removed")
	}
}

func TestSerializedFieldParseMessageUsesSharedDefaultStyle(t *testing.T) {
	object := map[string]any{
		"PriceDataSeries": []any{map[string]any{
			"PriceData": map[string]any{
				"BaseAsset":  "XRP",
				"QuoteAsset": "USD",
				"Scale":      json.Number("0"),
			},
		}},
	}
	want := "Error at 'tx_json.PriceDataSeries.[0].PriceData'. " +
		"Object 'PriceData' contents did not meet requirements for that type."
	if got := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

func TestSerializedFieldParseMessageSponsorSignatureTemplate(t *testing.T) {
	object := map[string]any{
		"SponsorSignature": map[string]any{
			"SigningPubKey": "",
			"Sequence":      1,
		},
	}
	want := "Object 'SponsorSignature' contents did not meet requirements for that type."
	if got := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}
