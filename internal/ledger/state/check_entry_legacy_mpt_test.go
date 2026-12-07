package state

import (
	"bytes"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
)

func TestCheckDataPreservesHistoricalMPTSendMax(t *testing.T) {
	const issuanceID = "1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF"
	raw := binarytypes.RawMPTValue{Magnitude: math.MaxUint64, Negative: true}
	check := &CheckData{
		Account:           [20]byte{1},
		DestinationID:     [20]byte{2},
		SendMaxAmount:     NewMPTAmountWithIssuanceID(0, "", issuanceID).WithRawMPTValue(raw),
		Sequence:          7,
		OwnerNode:         3,
		DestinationNode:   4,
		HasDestNode:       true,
		PreviousTxnID:     [32]byte{3},
		PreviousTxnLgrSeq: 9,
	}

	wire, err := SerializeCheckFromData(check)
	if err != nil {
		t.Fatalf("SerializeCheckFromData: %v", err)
	}
	parsed, err := ParseCheck(wire)
	if err != nil {
		t.Fatalf("ParseCheck: %v", err)
	}
	gotRaw, ok := parsed.SendMaxAmount.RawMPTValue()
	if !ok || gotRaw != raw {
		t.Fatalf("parsed SendMax raw = %#v, %v; want %#v, true", gotRaw, ok, raw)
	}

	reencoded, err := SerializeCheckFromData(parsed)
	if err != nil {
		t.Fatalf("SerializeCheckFromData after parse: %v", err)
	}
	if !bytes.Equal(reencoded, wire) {
		t.Fatalf("unchanged round trip changed bytes:\nwant %X\n got %X", wire, reencoded)
	}

	parsed.Sequence++
	modified, err := SerializeCheckFromData(parsed)
	if err != nil {
		t.Fatalf("SerializeCheckFromData after modification: %v", err)
	}
	modifiedCheck, err := ParseCheck(modified)
	if err != nil {
		t.Fatalf("ParseCheck after modification: %v", err)
	}
	modifiedRaw, ok := modifiedCheck.SendMaxAmount.RawMPTValue()
	if !ok || modifiedRaw != raw {
		t.Fatalf("modified SendMax raw = %#v, %v; want %#v, true", modifiedRaw, ok, raw)
	}

	fields, err := binarycodec.DecodeBytes(wire)
	if err == nil {
		t.Fatalf("strict public decoding accepted the over-cap MPT amount: %#v", fields)
	}
}
