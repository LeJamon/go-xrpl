package handlers

import (
	"testing"

	binarycodecdefs "github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/internal/tx"
)

func TestFeeEstimateParsesAccountDeleteShorthand(t *testing.T) {
	fields := map[string]any{
		"TransactionType": uint16(tx.TypeAccountDelete),
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Destination":     "f51dfc2a09d62cbba1dfbdd4691dac96ad98b90f",
	}
	estimate := parseFeeEstimate(fields)
	if estimate == nil || estimate.TxType() != tx.TypeAccountDelete {
		t.Fatalf("expected an AccountDelete fee estimate, got %T", estimate)
	}
	if _, ok := fields["Fee"]; ok {
		t.Fatal("fee estimation modified the transaction")
	}
	fields["Destination"] = "invalid"
	if estimate := parseFeeEstimate(fields); estimate != nil {
		t.Fatal("expected the reference fee fallback for an invalid destination")
	}
}

func TestSerializedFieldParseMessageNormalizesNullTypedArrays(t *testing.T) {
	for _, field := range []string{"Memos", "Signers", "CredentialIDs"} {
		t.Run(field, func(t *testing.T) {
			object := map[string]any{field: nil}
			if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != "" {
				t.Fatalf("message = %q, want success", message)
			}
			items, ok := object[field].([]any)
			if !ok || items == nil || len(items) != 0 {
				t.Fatalf("%s = %#v, want a present empty JSON array", field, object[field])
			}
		})
	}

	paths := map[string]any{"Paths": nil}
	if message := serializedFieldParseMessage(paths, "tx_json", binarycodecdefs.Get()); message != "" {
		t.Fatalf("Paths message = %q, want success", message)
	}
	if paths["Paths"] != nil {
		t.Fatalf("Paths = %#v, want null until template validation", paths["Paths"])
	}
}

func TestNullTypedArraysSurviveTransactionFlattening(t *testing.T) {
	fields := map[string]any{
		"TransactionType": "Payment",
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
		"Memos":           nil,
		"CredentialIDs":   nil,
	}
	transaction, rpcErr := preprocessTransaction(fields, transactionPreprocessOptions{mode: transactionPreprocessSign})
	if rpcErr != nil {
		t.Fatalf("preprocess: %v", rpcErr)
	}

	canonical, err := flattenCanonicalTransaction(transaction, fields)
	if err != nil {
		t.Fatalf("flatten: %v", err)
	}
	for _, field := range []string{"Memos", "CredentialIDs"} {
		value, present := canonical[field]
		if !present {
			t.Fatalf("canonical transaction omitted explicitly empty %s", field)
		}
		switch items := value.(type) {
		case []any:
			if items == nil || len(items) != 0 {
				t.Fatalf("canonical %s = %#v, want an empty array", field, value)
			}
		case []string:
			if items == nil || len(items) != 0 {
				t.Fatalf("canonical %s = %#v, want an empty array", field, value)
			}
		default:
			t.Fatalf("canonical %s = %#v, want an empty array", field, value)
		}
	}
	if _, err := encodeCanonicalTransaction(canonical); err != nil {
		t.Fatalf("encode canonical transaction: %v", err)
	}
}

func TestNullPaymentPathsRemainExplicitDefault(t *testing.T) {
	fields := map[string]any{
		"TransactionType": "Payment",
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
		"Paths":           nil,
	}
	_, rpcErr := preprocessTransaction(fields, transactionPreprocessOptions{mode: transactionPreprocessSign})
	if rpcErr == nil || rpcErr.Message != "Field 'Paths' may not be explicitly set to default." {
		t.Fatalf("error = %#v, want explicit default Paths error", rpcErr)
	}
}
