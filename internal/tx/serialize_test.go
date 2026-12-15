package tx

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/testing/metatest"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func TestEncodeVLRejectsNegativeLength(t *testing.T) {
	prefix, err := EncodeVL(-1)
	if prefix != nil {
		t.Fatalf("EncodeVL(-1) prefix = %x, want nil", prefix)
	}
	if err != ErrLengthPrefixTooLong {
		t.Fatalf("EncodeVL(-1) error = %v, want %v", err, ErrLengthPrefixTooLong)
	}
}

func TestCreateTxWithMetaBlob_TrustedMetadataOverJSONLimit(t *testing.T) {
	const (
		inputOffers   = 500
		deletedNodes  = 962
		affectedNodes = 1027
	)

	offers := make([]any, inputOffers)
	for i := range offers {
		offers[i] = fmt.Sprintf("%064X", i+1)
	}
	txHex, err := binarycodec.Encode(map[string]any{
		"TransactionType": "NFTokenCancelOffer",
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Fee":             "10",
		"Sequence":        uint32(1),
		"SigningPubKey":   "",
		"NFTokenOffers":   offers,
	})
	if err != nil {
		t.Fatalf("encode NFTokenCancelOffer at protocol limit: %v", err)
	}
	txBlob, err := hex.DecodeString(txHex)
	if err != nil {
		t.Fatalf("decode transaction blob: %v", err)
	}

	nodes := make([]AffectedNode, affectedNodes)
	for i := range nodes {
		nodes[i] = metatest.Node(t, "DeletedNode", "NFTokenOffer", fmt.Sprintf("%064X", i+1), nil)
		if i >= deletedNodes {
			nodes[i] = metatest.Node(t, "ModifiedNode", "AccountRoot", fmt.Sprintf("%064X", i+1), nil)
		}
	}

	combined, err := CreateTxWithMetaBlob(txBlob, &Metadata{
		AffectedNodes:     nodes,
		TransactionResult: ter.TesSUCCESS,
	})
	if err != nil {
		t.Fatalf("create tx+meta blob with %d affected nodes: %v", affectedNodes, err)
	}

	gotTx, metaBlob, err := SplitTxWithMetaBlob(combined)
	if err != nil {
		t.Fatalf("split tx+meta blob: %v", err)
	}
	if !bytes.Equal(gotTx, txBlob) {
		t.Fatal("transaction blob changed during combination")
	}
	decoded, err := binarycodec.DecodeBytes(metaBlob)
	if err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	gotNodes, ok := decoded["AffectedNodes"].([]any)
	if !ok {
		t.Fatalf("AffectedNodes type = %T, want []any", decoded["AffectedNodes"])
	}
	if len(gotNodes) != affectedNodes {
		t.Fatalf("AffectedNodes count = %d, want %d", len(gotNodes), affectedNodes)
	}
	canonical, err := CanonicalizeSerializedMetadata(decoded)
	if err != nil {
		t.Fatalf("canonicalize stored metadata: %v", err)
	}
	roundTrip, err := binarycodec.EncodeBytesTrusted(canonical)
	if err != nil || !bytes.Equal(roundTrip, metaBlob) {
		t.Fatalf("metadata round trip changed bytes: %v", err)
	}
	if _, err := binarycodec.EncodeBytes(decoded); err == nil {
		t.Fatal("untrusted JSON encoding accepted an oversized array")
	}
}

func TestTransactionIndexFromMetadata(t *testing.T) {
	metaData, err := SerializeMetadata(&Metadata{TransactionIndex: 37})
	if err != nil {
		t.Fatal(err)
	}

	got, ok := TransactionIndexFromMetadata(metaData)
	if !ok {
		t.Fatal("TransactionIndexFromMetadata rejected canonical metadata")
	}
	if got != 37 {
		t.Fatalf("transaction index = %d, want 37", got)
	}
}

func TestDecodeSerializedMetadataCanonicalizesAndIndexes(t *testing.T) {
	metaData, err := SerializeMetadata(&Metadata{TransactionIndex: 37})
	if err != nil {
		t.Fatal(err)
	}

	decoded, err := DecodeSerializedMetadata(metaData)
	if err != nil {
		t.Fatalf("DecodeSerializedMetadata: %v", err)
	}
	if got, ok := TransactionIndexFromDecodedMetadata(decoded); !ok || got != 37 {
		t.Fatalf("decoded transaction index = %d, %t; want 37, true", got, ok)
	}
}

func TestDecodeSerializedMetadataRejectsMissingRequiredFields(t *testing.T) {
	encoded, err := binarycodec.EncodeBytes(map[string]any{
		"TransactionIndex":  uint32(37),
		"TransactionResult": "tesSUCCESS",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSerializedMetadata(encoded); err == nil {
		t.Fatal("DecodeSerializedMetadata accepted metadata without AffectedNodes")
	}
}

func BenchmarkDecodeSerializedMetadata(b *testing.B) {
	data, err := SerializeMetadata(&Metadata{TransactionIndex: 37})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := DecodeSerializedMetadata(data); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSerializeMetadataIncludesParentBatchID(t *testing.T) {
	parent := [32]byte{1, 2, 3, 4}
	encoded, err := SerializeMetadata(&Metadata{
		TransactionResult: ter.TesSUCCESS,
		TransactionIndex:  7,
		AffectedNodes:     []AffectedNode{},
		ParentBatchID:     &parent,
	})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := binarycodec.Decode(hex.EncodeToString(encoded))
	if err != nil {
		t.Fatal(err)
	}
	want := "01020304" + string(bytes.Repeat([]byte{'0'}, 56))
	if got := decoded["ParentBatchID"]; got != want {
		t.Fatalf("ParentBatchID = %v, want %s", got, want)
	}
}

func TestMetadataRoundTripsLegacyCheckSendMax(t *testing.T) {
	meta := &Metadata{
		TransactionResult: ter.TesSUCCESS,
		TransactionIndex:  7,
		AffectedNodes: []AffectedNode{metatest.Node(t, "CreatedNode", "Check", fmt.Sprintf("%064X", 1),
			map[string]any{"NewFields": map[string]any{"SendMax": map[string]any{
				"mpt_issuance_id": "1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF",
				"value":           binarytypes.RawMPTValue{Magnitude: math.MaxUint64},
			}}})},
	}
	wire, err := SerializeMetadata(meta)
	if err != nil {
		t.Fatal(err)
	}
	if index, ok := TransactionIndexFromMetadata(wire); !ok || index != meta.TransactionIndex {
		t.Fatalf("stored index = %d, %t", index, ok)
	}
	decoded, err := binarycodec.DecodeLedgerFields(wire)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = CanonicalizeSerializedMetadata(decoded)
	if err != nil {
		t.Fatal(err)
	}
	roundtrip, err := binarycodec.EncodeBytesTrusted(decoded)
	if err != nil || !bytes.Equal(wire, roundtrip) {
		t.Fatalf("metadata round trip = %X, %v; want %X", roundtrip, err, wire)
	}
}

func TestTransactionIndexFromTxWithMetaBlob_JSONFallback(t *testing.T) {
	tests := []struct {
		name         string
		value        any
		includeField bool
		want         uint32
		wantOK       bool
	}{
		{name: "zero", value: 0, includeField: true, wantOK: true},
		{name: "integral", value: 19, includeField: true, want: 19, wantOK: true},
		{name: "maximum", value: uint64(math.MaxUint32), includeField: true, want: math.MaxUint32, wantOK: true},
		{name: "fractional", value: 1.5, includeField: true},
		{name: "negative", value: -1, includeField: true},
		{name: "overflow", value: uint64(math.MaxUint32) + 1, includeField: true},
		{name: "string", value: "7", includeField: true},
		{name: "null", value: nil, includeField: true},
		{name: "missing"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]any{}
			if tc.includeField {
				meta["TransactionIndex"] = tc.value
			}
			blob, err := json.Marshal(map[string]any{
				"tx_json": map[string]any{},
				"meta":    meta,
			})
			if err != nil {
				t.Fatal(err)
			}

			got, ok := TransactionIndexFromTxWithMetaBlob(blob)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && got != tc.want {
				t.Fatalf("transaction index = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSplitTxWithMetaBlob_RoundTrip(t *testing.T) {
	txData := []byte("transaction data here")
	metaData := []byte("metadata bytes here")

	// Manually create the blob the same way CreateTxWithMetaBlob does
	vlTx, err := EncodeWithVL(txData)
	if err != nil {
		t.Fatal(err)
	}
	vlMeta, err := EncodeWithVL(metaData)
	if err != nil {
		t.Fatal(err)
	}
	blob := append(vlTx, vlMeta...)

	// Split it back
	gotTx, gotMeta, err := SplitTxWithMetaBlob(blob)
	if err != nil {
		t.Fatalf("SplitTxWithMetaBlob error: %v", err)
	}
	if !bytes.Equal(gotTx, txData) {
		t.Errorf("tx data mismatch: got %q, want %q", gotTx, txData)
	}
	if !bytes.Equal(gotMeta, metaData) {
		t.Errorf("meta data mismatch: got %q, want %q", gotMeta, metaData)
	}
}

func TestSplitTxWithMetaBlob_LargeData(t *testing.T) {
	// Test with data sizes that cross VL prefix boundaries
	sizes := []int{192, 193, 500, 12480}

	for _, txSize := range sizes {
		for _, metaSize := range sizes {
			txData := bytes.Repeat([]byte{0xAB}, txSize)
			metaData := bytes.Repeat([]byte{0xCD}, metaSize)

			vlTx, _ := EncodeWithVL(txData)
			vlMeta, _ := EncodeWithVL(metaData)
			blob := append(vlTx, vlMeta...)

			gotTx, gotMeta, err := SplitTxWithMetaBlob(blob)
			if err != nil {
				t.Fatalf("SplitTxWithMetaBlob(%d,%d) error: %v", txSize, metaSize, err)
			}
			if !bytes.Equal(gotTx, txData) {
				t.Errorf("tx data mismatch for sizes (%d,%d)", txSize, metaSize)
			}
			if !bytes.Equal(gotMeta, metaData) {
				t.Errorf("meta data mismatch for sizes (%d,%d)", txSize, metaSize)
			}
		}
	}
}

func TestSplitTxWithMetaBlob_TxOnly(t *testing.T) {
	txData := []byte("just tx, no meta")
	vlTx, _ := EncodeWithVL(txData)

	gotTx, gotMeta, err := SplitTxWithMetaBlob(vlTx)
	if err != nil {
		t.Fatalf("SplitTxWithMetaBlob error: %v", err)
	}
	if !bytes.Equal(gotTx, txData) {
		t.Errorf("tx data mismatch: got %q, want %q", gotTx, txData)
	}
	if gotMeta != nil {
		t.Errorf("expected nil meta, got %q", gotMeta)
	}
}

func TestSplitTxWithMetaBlob_Errors(t *testing.T) {
	// Empty blob
	_, _, err := SplitTxWithMetaBlob(nil)
	if err == nil {
		t.Error("expected error for nil blob")
	}

	// Truncated tx data (VL says 100 bytes but only 0 follow)
	_, _, err = SplitTxWithMetaBlob([]byte{100})
	if err == nil {
		t.Error("expected error for truncated tx data")
	}
}

func TestSplitTxWithMetaBlobStrict(t *testing.T) {
	txData := []byte{0x12, 0x00}
	metaData := []byte{0x20, 0x1c, 0, 0, 0, 0}
	txField, err := EncodeWithVL(txData)
	if err != nil {
		t.Fatal(err)
	}
	metaField, err := EncodeWithVL(metaData)
	if err != nil {
		t.Fatal(err)
	}
	valid := append(append([]byte(nil), txField...), metaField...)

	gotTx, gotMeta, err := SplitTxWithMetaBlobStrict(valid)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotTx, txData) || !bytes.Equal(gotMeta, metaData) {
		t.Fatalf("split = (%X, %X), want (%X, %X)", gotTx, gotMeta, txData, metaData)
	}

	tests := []struct {
		name string
		blob []byte
	}{
		{name: "nil"},
		{name: "reserved transaction length", blob: []byte{0xff}},
		{name: "truncated transaction length", blob: []byte{193}},
		{name: "truncated transaction", blob: []byte{2, 0x12}},
		{name: "missing metadata", blob: txField},
		{name: "empty metadata", blob: append(append([]byte(nil), txField...), 0)},
		{name: "reserved metadata length", blob: append(append([]byte(nil), txField...), 0xff)},
		{name: "truncated metadata", blob: append(append([]byte(nil), txField...), 2, 0x20)},
		{name: "trailing data", blob: append(append([]byte(nil), valid...), 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := SplitTxWithMetaBlobStrict(tc.blob); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
