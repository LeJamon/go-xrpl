package entry

import (
	"bytes"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
)

func historicalCheckMPTFields(value binarytypes.RawMPTValue) map[string]any {
	return map[string]any{
		"LedgerEntryType": "Check",
		"Account":         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Destination":     "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn",
		"SendMax": map[string]any{
			"value":           value,
			"mpt_issuance_id": "1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF",
		},
		"Flags":             uint32(0),
		"Sequence":          uint32(1),
		"OwnerNode":         "1",
		"DestinationNode":   "2",
		"PreviousTxnID":     "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF",
		"PreviousTxnLgrSeq": uint32(7),
	}
}

func TestCheckPreservesHistoricalMPTSendMax(t *testing.T) {
	raw := binarytypes.RawMPTValue{Magnitude: math.MaxUint64}
	wire, err := binarycodec.EncodeDecodedFields(historicalCheckMPTFields(raw))
	if err != nil {
		t.Fatalf("EncodeDecodedFields: %v", err)
	}
	if _, err := binarycodec.DecodeBytes(wire); err == nil {
		t.Fatal("strict public decoding accepted the over-cap MPT amount")
	}

	var check Check
	if err := check.Decode(wire); err != nil {
		t.Fatalf("Check.Decode: %v", err)
	}
	value, err := check.GetSendMax()
	if err != nil {
		t.Fatalf("GetSendMax: %v", err)
	}
	if value.Value != raw.String() || value.MPTIssuanceID != "1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF" {
		t.Fatalf("SendMax = %#v, want raw MPT value and issuance ID", value)
	}

	encoded, err := check.Encode()
	if err != nil {
		t.Fatalf("Check.Encode: %v", err)
	}
	if !bytes.Equal(encoded, wire) {
		t.Fatalf("untouched round trip changed bytes:\nwant %X\n got %X", wire, encoded)
	}

	check.SetSequence(2)
	encoded, err = check.Encode()
	if err != nil {
		t.Fatalf("Check.Encode after sequence update: %v", err)
	}
	var updated Check
	if err := updated.Decode(encoded); err != nil {
		t.Fatalf("updated Check.Decode: %v", err)
	}
	updatedValue, err := updated.GetSendMax()
	if err != nil || updatedValue.Value != raw.String() {
		t.Fatalf("updated SendMax = %#v, err %v", updatedValue, err)
	}

	previous := make(map[string]any)
	updated.EmitPreviousFields(&check, previous)
	if _, ok := previous["SendMax"]; ok {
		t.Fatal("unchanged raw SendMax appeared in PreviousFields")
	}

	deleted := make(map[string]any)
	updated.EmitDeleteFinalFields(deleted)
	if _, ok := deleted["SendMax"]; !ok {
		t.Fatal("SendMax missing from deleted metadata")
	}
	if deleted["PreviousTxnID"] != updated.PreviousTxnID || deleted["PreviousTxnLgrSeq"] != updated.PreviousTxnLgrSeq {
		t.Fatal("deleted metadata lost previous transaction fields")
	}
	created := make(map[string]any)
	check.EmitNewFields(created)
	expected, err := binarycodec.EncodeDecodedFields(map[string]any{"SendMax": historicalCheckMPTFields(raw)["SendMax"]})
	if err != nil {
		t.Fatal(err)
	}
	for name, fields := range map[string]map[string]any{"NewFields": created, "FinalFields": deleted} {
		metadata, err := binarycodec.EncodeDecodedFields(map[string]any{name: fields})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(metadata, expected) {
			t.Fatalf("%s lost the original SendMax bytes", name)
		}
	}
}
