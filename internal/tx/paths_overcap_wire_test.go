package tx_test

import (
	"bytes"
	"testing"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
)

// A validated testnet Payment (ledger 193599) carried 5000 one-step paths. The
// 512-element JSON array cap does not apply to binary transactions, so such a
// transaction must parse and keep its exact wire bytes and ID.
func TestTransactionBinaryDecodeAcceptsPathsOverJSONArrayCap(t *testing.T) {
	all.RegisterAll()
	paths := make([]any, 5000)
	for i := range paths {
		paths[i] = []any{map[string]any{"currency": "USD", "issuer": admissionWireAccount}}
	}
	fields := admissionWireFields(map[string]any{
		"currency": "USD",
		"issuer":   admissionWireAccount,
		"value":    "1",
	})
	fields["Paths"] = paths
	wire, err := binarycodec.EncodeBytesTrusted(fields)
	if err != nil {
		t.Fatalf("EncodeBytesTrusted: %v", err)
	}

	parsed, err := tx.ParseFromBinary(wire)
	if err != nil {
		t.Fatalf("ParseFromBinary: %v", err)
	}
	if !bytes.Equal(parsed.GetRawBytes(), wire) {
		t.Fatal("ParseFromBinary did not retain the original wire bytes")
	}
	serialized, err := tx.SerializeTransaction(parsed)
	if err != nil || !bytes.Equal(serialized, wire) {
		t.Fatalf("SerializeTransaction = %d bytes, %v; want original wire", len(serialized), err)
	}
	originalID, err := tx.ComputeTransactionHash(parsed)
	if err != nil {
		t.Fatalf("ComputeTransactionHash: %v", err)
	}
	currentID, err := tx.ComputeCurrentTransactionHash(parsed)
	if err != nil || currentID != originalID {
		t.Fatalf("current transaction ID = %X, %v; want %X", currentID, err, originalID)
	}

	if _, err := binarycodec.EncodeBytes(fields); err == nil {
		t.Fatal("JSON input with 5000 paths must still exceed the array cap")
	}
}
