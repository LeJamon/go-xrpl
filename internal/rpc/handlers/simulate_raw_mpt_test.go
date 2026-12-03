package handlers

import (
	"encoding/json"
	"math"
	"testing"

	binarycodecdefs "github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	binarycodectypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
)

func TestSimulationDisplayValuesPreserveNestedAmountErrors(t *testing.T) {
	const issuanceID = "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	fields := map[string]any{
		"Amount": map[string]any{
			"mpt_issuance_id": issuanceID,
			"value":           binarycodectypes.RawMPTValue{Negative: true},
		},
		"RawTransactions": []any{map[string]any{
			"RawTransaction": map[string]any{
				"Amount": map[string]any{
					"mpt_issuance_id": issuanceID,
					"value":           binarycodectypes.RawMPTValue{Magnitude: math.MaxUint64},
				},
			},
		}},
	}

	display, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(display, &object); err != nil {
		t.Fatal(err)
	}
	wantMessage := "Error at 'tx_json.RawTransactions.[0].RawTransaction'. Field 'tx_json.RawTransactions.[0].RawTransaction.Amount' has invalid data."
	if message := serializedFieldParseMessage(object, "tx_json", binarycodecdefs.Get()); message != wantMessage {
		t.Fatalf("nested amount parse error = %q, want %q", message, wantMessage)
	}
	if got := object["Amount"].(map[string]any)["value"]; got != "0" {
		t.Fatalf("negative zero = %#v, want %q", got, "0")
	}
}
