package state

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
)

func TestFeeSettingsModernZeroValues(t *testing.T) {
	data, err := SerializeFeeSettings(&FeeSettings{XRPFeesMode: true})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := ParseFeeSettings(data)
	if err != nil {
		t.Fatal(err)
	}
	if !settings.IsUsingModernFees() {
		t.Fatal("zero-valued modern fee fields were parsed as legacy fees")
	}
	if got := settings.GetBaseFee(); got != 0 {
		t.Fatalf("base fee = %d, want 0", got)
	}
	if got := settings.GetReserveBase(); got != 0 {
		t.Fatalf("reserve base = %d, want 0", got)
	}
	if got := settings.GetReserveIncrement(); got != 0 {
		t.Fatalf("reserve increment = %d, want 0", got)
	}
	decoded, err := binarycodec.Decode(hex.EncodeToString(data))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"BaseFeeDrops", "ReserveBaseDrops", "ReserveIncrementDrops"} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("serialized modern FeeSettings omitted %s", field)
		}
	}
	for _, field := range []string{"BaseFee", "ReferenceFeeUnits", "ReserveBase", "ReserveIncrement"} {
		if _, ok := decoded[field]; ok {
			t.Fatalf("serialized modern FeeSettings retained legacy field %s", field)
		}
	}
}

func TestFeeSettingsSignedModernValuesRoundTrip(t *testing.T) {
	want := drops.Fees{Base: -15, Reserve: 0, Increment: 20}
	data, err := binarycodec.EncodeBytes(map[string]any{
		"LedgerEntryType":       "FeeSettings",
		"Flags":                 uint32(0),
		"BaseFeeDrops":          "-15",
		"ReserveBaseDrops":      "0",
		"ReserveIncrementDrops": "20",
	})
	if err != nil {
		t.Fatal(err)
	}

	settings, err := ParseFeeSettings(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := settings.Fees(); got != want {
		t.Fatalf("parsed fees = %+v, want %+v", got, want)
	}
	if got := settings.GetBaseFee(); got != want.Base {
		t.Fatalf("parsed base fee = %d, want %d", got, want.Base)
	}

	serialized, err := SerializeFeeSettings(settings)
	if err != nil {
		t.Fatal(err)
	}
	roundTripped, err := ParseFeeSettings(serialized)
	if err != nil {
		t.Fatal(err)
	}
	if got := roundTripped.Fees(); got != want {
		t.Fatalf("round-tripped fees = %+v, want %+v", got, want)
	}
	decoded, err := binarycodec.Decode(hex.EncodeToString(serialized))
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded["BaseFeeDrops"]; got != "-15" {
		t.Fatalf("round-tripped BaseFeeDrops = %v, want -15", got)
	}
}

func TestParseFeeSettingsRejectsMixedFieldSets(t *testing.T) {
	data, err := binarycodec.EncodeBytes(map[string]any{
		"LedgerEntryType": "FeeSettings",
		"Flags":           uint32(0),
		"BaseFee":         "a",
		"BaseFeeDrops":    "10",
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = ParseFeeSettings(data)
	if err == nil || !strings.Contains(err.Error(), "mixes legacy and XRPFees fields") {
		t.Fatalf("ParseFeeSettings error = %v, want mixed-field rejection", err)
	}
	if !errors.Is(err, ErrInvalidFeeSettings) {
		t.Fatalf("ParseFeeSettings error = %v, want ErrInvalidFeeSettings", err)
	}
}

func TestFeeSettingsInheritsIssuedAndMissingFields(t *testing.T) {
	data, err := binarycodec.EncodeBytes(map[string]any{
		"LedgerEntryType": "FeeSettings",
		"Flags":           uint32(0),
		"BaseFeeDrops": map[string]any{
			"value":    "10",
			"currency": "USD",
			"issuer":   "rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	settings, err := ParseFeeSettings(data)
	if err != nil {
		t.Fatal(err)
	}
	prior := drops.Fees{Base: 23, Reserve: 45, Increment: 67}
	if !settings.IsUsingModernFees() || !settings.HasNonNativeFees() || settings.ApplyTo(prior) != prior {
		t.Fatalf("issued fee failed to inherit from parent: %+v", settings)
	}
	roundTrip, err := SerializeFeeSettings(settings)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(roundTrip, data) {
		t.Fatalf("round-tripped FeeSettings = %x, want %x", roundTrip, data)
	}
	settings.SetFeeAmounts(NewXRPAmountFromInt(0), NewXRPAmountFromInt(1), NewXRPAmountFromInt(2))
	updated, err := SerializeFeeSettings(settings)
	if err != nil {
		t.Fatal(err)
	}
	settings, err = ParseFeeSettings(updated)
	if err != nil {
		t.Fatal(err)
	}
	if settings.HasNonNativeFees() || settings.ApplyTo(prior) != (drops.Fees{Reserve: 1, Increment: 2}) {
		t.Fatalf("native update failed to replace issued and missing fields: %+v", settings)
	}
}

func TestParseFeeSettingsKeepsMalformedDataDistinct(t *testing.T) {
	_, err := ParseFeeSettings([]byte{1, 2, 3})
	if err == nil {
		t.Fatal("ParseFeeSettings error = nil, want malformed-data rejection")
	}
	if errors.Is(err, ErrInvalidFeeSettings) {
		t.Fatalf("ParseFeeSettings error = %v, malformed data must remain an internal error", err)
	}
}

func TestFeeSettingsLegacyZeroValues(t *testing.T) {
	data, err := SerializeFeeSettings(&FeeSettings{})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := ParseFeeSettings(data)
	if err != nil {
		t.Fatal(err)
	}
	if settings.IsUsingModernFees() {
		t.Fatal("zero-valued legacy fee fields were parsed as modern fees")
	}
	if got := settings.GetBaseFee(); got != 0 {
		t.Fatalf("base fee = %d, want 0", got)
	}
	if got := settings.GetReserveBase(); got != 0 {
		t.Fatalf("reserve base = %d, want 0", got)
	}
	if got := settings.GetReserveIncrement(); got != 0 {
		t.Fatalf("reserve increment = %d, want 0", got)
	}
	decoded, err := binarycodec.Decode(hex.EncodeToString(data))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"BaseFee", "ReferenceFeeUnits", "ReserveBase", "ReserveIncrement"} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("serialized legacy FeeSettings omitted %s", field)
		}
	}
	for _, field := range []string{"BaseFeeDrops", "ReserveBaseDrops", "ReserveIncrementDrops"} {
		if _, ok := decoded[field]; ok {
			t.Fatalf("serialized legacy FeeSettings retained modern field %s", field)
		}
	}
}
