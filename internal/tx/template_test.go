package tx

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// encodeTx encodes a field map into a binary transaction blob.
func encodeTx(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	hexStr, err := binarycodec.Encode(fields)
	if err != nil {
		t.Fatalf("binarycodec.Encode(%v): %v", fields, err)
	}
	blob, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return blob
}

const (
	testAccount     = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	testDestination = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
)

// baseCommon returns the common fields every transaction carries, so a tx blob
// can be built by adding only the type-specific fields under test.
func baseCommon(txType string) map[string]any {
	return map[string]any{
		"TransactionType": txType,
		"Account":         testAccount,
		"Sequence":        uint32(1),
		"Fee":             "10",
		"SigningPubKey":   "",
	}
}

// TestParseFromBinary_DisallowedField verifies that a binary transaction
// carrying a codec-known field that is not in its type's template is rejected
// at parse, before it can be applied — matching rippled's STTx template
// application ("found in disallowed location").
func TestParseFromBinary_DisallowedField(t *testing.T) {
	cases := []struct {
		name          string
		txType        string
		disallowedKey string
		disallowedVal any
	}{
		{
			name:          "Payment carrying NFTokenID",
			txType:        "Payment",
			disallowedKey: "NFTokenID",
			disallowedVal: "00000000000000000000000000000000000000000000000000000000DEADBEEF",
		},
		{
			name:          "OfferCreate carrying Destination",
			txType:        "OfferCreate",
			disallowedKey: "Destination",
			disallowedVal: testDestination,
		},
		{
			name:          "AccountSet carrying Amount",
			txType:        "AccountSet",
			disallowedKey: "Amount",
			disallowedVal: "1000000",
		},
		{
			name:          "TrustSet carrying TakerPays",
			txType:        "TrustSet",
			disallowedKey: "TakerPays",
			disallowedVal: "1000000",
		},
		{
			name:          "EscrowFinish carrying Destination",
			txType:        "EscrowFinish",
			disallowedKey: "Destination",
			disallowedVal: testDestination,
		},
		{
			name:          "Clawback carrying top-level MPTokenIssuanceID",
			txType:        "Clawback",
			disallowedKey: "MPTokenIssuanceID",
			disallowedVal: "000000000000000000000001000000000000000000000001",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := baseCommon(tc.txType)
			fields[tc.disallowedKey] = tc.disallowedVal
			blob := encodeTx(t, fields)

			_, err := ParseFromBinary(blob)
			if err == nil {
				t.Fatalf("expected parse to reject %s carrying %s, got nil error",
					tc.txType, tc.disallowedKey)
			}
			re, ok := ter.AsResultError(err)
			if !ok {
				t.Fatalf("expected a ResultError, got %T: %v", err, err)
			}
			if re.Code != ter.TemMALFORMED {
				t.Fatalf("expected TemMALFORMED, got %v: %v", re.Code, err)
			}
		})
	}
}

func TestParseJSON_ClawbackDisallowedField(t *testing.T) {
	_, err := ParseJSON([]byte(`{
		"TransactionType":"Clawback",
		"Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Amount":{"value":"100","mpt_issuance_id":"000000000000000000000001000000000000000000000001"},
		"Holder":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"MPTokenIssuanceID":"000000000000000000000001000000000000000000000001"
	}`))
	if err == nil {
		t.Fatal("expected JSON parse to reject Clawback carrying MPTokenIssuanceID")
	}
	re, ok := ter.AsResultError(err)
	if !ok {
		t.Fatalf("expected a ResultError, got %T: %v", err, err)
	}
	if re.Code != ter.TemMALFORMED {
		t.Fatalf("expected TemMALFORMED, got %v: %v", re.Code, err)
	}
}

func TestParseFromBinary_MissingRequiredField(t *testing.T) {
	fields := baseCommon("Payment")
	fields["Amount"] = "1000000"

	_, err := ParseFromBinary(encodeTx(t, fields))
	if err == nil {
		t.Fatal("expected parse to reject Payment without Destination")
	}
	re, ok := ter.AsResultError(err)
	if !ok {
		t.Fatalf("expected a ResultError, got %T: %v", err, err)
	}
	if re.Code != ter.TemMALFORMED {
		t.Fatalf("expected TemMALFORMED, got %v: %v", re.Code, err)
	}
}

func TestParseFromBinary_RejectsInvalidLength(t *testing.T) {
	for _, blob := range [][]byte{
		make([]byte, 31),
		make([]byte, MaxVLLength+1),
	} {
		_, err := ParseFromBinary(blob)
		if err == nil {
			t.Fatalf("expected parse to reject %d-byte transaction", len(blob))
		}
		re, ok := ter.AsResultError(err)
		if !ok {
			t.Fatalf("expected a ResultError, got %T: %v", err, err)
		}
		if re.Code != ter.TemMALFORMED {
			t.Fatalf("expected TemMALFORMED, got %v: %v", re.Code, err)
		}
	}
}

// TestParseFromBinary_AllowedFields verifies that transactions carrying only
// their own template fields plus the common fields parse successfully.
func TestParseFromBinary_AllowedFields(t *testing.T) {
	cases := []struct {
		name   string
		fields map[string]any
	}{
		{
			name: "Payment with template fields",
			fields: func() map[string]any {
				f := baseCommon("Payment")
				f["Destination"] = testDestination
				f["Amount"] = "1000000"
				f["DestinationTag"] = uint32(42)
				return f
			}(),
		},
		{
			name: "OfferCreate with template fields",
			fields: func() map[string]any {
				f := baseCommon("OfferCreate")
				f["TakerPays"] = "1000000"
				f["TakerGets"] = "2000000"
				f["Expiration"] = uint32(100)
				return f
			}(),
		},
		{
			name: "Payment with common optional fields",
			fields: func() map[string]any {
				f := baseCommon("Payment")
				f["Destination"] = testDestination
				f["Amount"] = "1000000"
				f["SourceTag"] = uint32(7)
				f["LastLedgerSequence"] = uint32(500)
				f["Memos"] = []any{}
				return f
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blob := encodeTx(t, tc.fields)
			if _, err := ParseFromBinary(blob); err != nil {
				t.Fatalf("expected parse to succeed, got: %v", err)
			}
		})
	}
}

// TestCheckTemplate_CommonFieldsAllowedForEveryType verifies that the field
// allowlist never rejects a transaction that carries only common fields,
// across every transaction type in the table. This guards against an omission
// in a type's template that would spuriously reject otherwise-valid traffic.
func TestCheckTemplate_CommonFieldsAllowedForEveryType(t *testing.T) {
	present := make(map[string]bool, len(commonFields))
	for _, field := range commonFields {
		present[field.name] = true
	}
	for txType := range txTemplates {
		if err := checkTemplate(txType, present); err != nil {
			t.Errorf("common fields must be allowed for %s, got: %v", txType, err)
		}
	}
}

// TestCheckTemplate_PseudoTransactions verifies the pseudo-transaction templates
// accept their own fields and reject foreign ones, so pseudo-tx handling is not
// broken by the allowlist.
func TestCheckTemplate_PseudoTransactions(t *testing.T) {
	t.Run("EnableAmendment allowed", func(t *testing.T) {
		present := map[string]bool{
			"TransactionType": true,
			"Account":         true,
			"Sequence":        true,
			"Fee":             true,
			"SigningPubKey":   true,
			"LedgerSequence":  true,
			"Amendment":       true,
		}
		if err := checkTemplate(TypeAmendment, present); err != nil {
			t.Fatalf("EnableAmendment fields must be allowed, got: %v", err)
		}
	})

	t.Run("SetFee rejects foreign field", func(t *testing.T) {
		present := map[string]bool{
			"TransactionType": true,
			"Account":         true,
			"BaseFeeDrops":    true,
			"Amount":          true, // not in SetFee template
		}
		err := checkTemplate(TypeFee, present)
		if err == nil {
			t.Fatal("SetFee carrying Amount must be rejected")
		}
		if re, ok := ter.AsResultError(err); !ok || re.Code != ter.TemMALFORMED {
			t.Fatalf("expected TemMALFORMED, got: %v", err)
		}
	})

	t.Run("UNLModify allowed", func(t *testing.T) {
		present := map[string]bool{
			"TransactionType":    true,
			"Account":            true,
			"UNLModifyDisabling": true,
			"LedgerSequence":     true,
			"UNLModifyValidator": true,
		}
		if err := checkTemplate(TypeUNLModify, present); err != nil {
			t.Fatalf("UNLModify fields must be allowed, got: %v", err)
		}
	})
}

// TestCheckTemplate_UnknownTypeNotEnforced verifies that an unrecognized
// transaction type is passed through without template enforcement (type
// resolution is the registry's responsibility).
func TestCheckTemplate_UnknownTypeNotEnforced(t *testing.T) {
	if err := checkTemplate(TypeInvalid, map[string]bool{"Anything": true}); err != nil {
		t.Fatalf("unknown type must not be template-enforced, got: %v", err)
	}
}

func TestValidateTemplateFieldsRejectsExplicitDefault(t *testing.T) {
	values := map[string]any{
		"Account":         "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59",
		"Amount":          "1",
		"Destination":     "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Fee":             "10",
		"Paths":           []any{},
		"Sequence":        uint32(1),
		"SigningPubKey":   "",
		"TransactionType": "Payment",
	}

	err := ValidateTemplateFields(TypePayment, values)
	if err == nil || err.Error() != "Field 'Paths' may not be explicitly set to default." {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateTemplateFieldsMatchesFormats(t *testing.T) {
	for name, format := range FormatTemplates() {
		t.Run(name, func(t *testing.T) {
			txType, ok := TypeFromName(name)
			if !ok {
				t.Fatalf("unknown format %q", name)
			}
			fields := append(format, FormatCommonFields()...)
			values := make(map[string]any)
			for _, field := range fields {
				if field.Style != int(soeREQUIRED) {
					continue
				}
				want := "Field '" + field.Name + "' is required but missing."
				if err := ValidateTemplateFields(txType, values); err == nil || err.Error() != want {
					t.Fatalf("error = %v, want %q", err, want)
				}
				values[field.Name] = nil
			}
			if err := ValidateTemplateFields(txType, values); err != nil {
				t.Fatalf("required fields present: %v", err)
			}
			for _, field := range fields {
				if field.Style != int(soeREQUIRED) {
					continue
				}
				delete(values, field.Name)
				want := "Field '" + field.Name + "' is required but missing."
				if err := ValidateTemplateFields(txType, values); err == nil || err.Error() != want {
					t.Errorf("error = %v, want %q", err, want)
				}
				values[field.Name] = nil
			}
		})
	}
}

func TestValidateTemplateFieldsErrorPrecedence(t *testing.T) {
	values := map[string]any{
		"Paths":            []any{},
		"NFTokenID":        "00",
		"SponsorSignature": map[string]any{"Amount": "1"},
	}
	for _, name := range []string{"Destination", "Amount", "TransactionType", "Account", "Sequence", "Fee", "SigningPubKey"} {
		if name == "TransactionType" {
			want := "Field 'Paths' may not be explicitly set to default."
			if err := ValidateTemplateFields(TypePayment, values); err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
			delete(values, "Paths")
		}
		want := "Field '" + name + "' is required but missing."
		if err := ValidateTemplateFields(TypePayment, values); err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
		values[name] = nil
	}
	for _, tc := range []struct {
		remove string
		want   string
	}{
		{"NFTokenID", "Field 'NFTokenID' found in disallowed location."},
		{"SponsorSignature", "Field 'SponsorSignature.Amount' found in disallowed location."},
	} {
		if err := ValidateTemplateFields(TypePayment, values); err == nil || err.Error() != tc.want {
			t.Fatalf("error = %v, want %q", err, tc.want)
		}
		delete(values, tc.remove)
	}
	if err := ValidateTemplateFields(TypePayment, values); err != nil {
		t.Fatal(err)
	}
}

func TestParseFromBinaryRequiredFieldOrder(t *testing.T) {
	for _, tc := range []struct {
		txType string
		want   string
	}{
		{"Payment", "Destination"},
		{"Batch", "RawTransactions"},
		{"EnableAmendment", "LedgerSequence"},
		{"UNLModify", "UNLModifyDisabling"},
		{"SetFee", "Sequence"},
	} {
		t.Run(tc.txType, func(t *testing.T) {
			fields := baseCommon(tc.txType)
			delete(fields, "Sequence")
			_, err := ParseFromBinary(encodeTx(t, fields))
			want := "Field '" + tc.want + "' is required but missing."
			result, ok := ter.AsResultError(err)
			if !ok || result.Code != ter.TemMALFORMED {
				t.Fatalf("error = %v, want temMALFORMED", err)
			}
			if err.Error() != "temMALFORMED: "+want {
				t.Fatalf("error = %v, want temMALFORMED: %s", err, want)
			}
		})
	}
}

func TestLegacyArrayWrapperPreservesWire(t *testing.T) {
	fields := baseCommon("AccountSet")
	fields["Memos"] = []any{map[string]any{"TemplateEntry": map[string]any{"MemoData": "AB"}}}
	raw := encodeTx(t, fields)
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	fromJSON, err := ParseJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	fromWire, err := ParseFromBinary(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, transaction := range []Transaction{fromJSON, fromWire} {
		if ArrayElementsValid(transaction) || PassesTransactionLocalChecks(transaction) != ter.TemMALFORMED {
			t.Fatalf("%T accepted a mismatched memo wrapper", transaction)
		}
		if len(transaction.GetCommon().Memos) != 1 || transaction.GetCommon().Memos[0].Memo.MemoData != "AB" {
			t.Fatal("historical projection lost the memo data")
		}
		current, err := serializeCurrentTransaction(transaction)
		if err != nil || !bytes.Equal(raw, current) {
			t.Fatalf("historical wire changed: %X, %v", current, err)
		}
		rendered, err := ToJSON(transaction)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(rendered, &decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded["Memos"], fields["Memos"]) {
			t.Fatalf("JSON round-trip changed the memo wrapper: %v", decoded["Memos"])
		}
		transaction.GetCommon().Memos[0].Memo.MemoData = "CD"
		if !ArrayElementsValid(transaction) {
			t.Fatal("edited memo retained the historical wrapper")
		}
	}
}
