package handlers

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBookChangesReplacement(t *testing.T) {
	const (
		issuer = "r9QxhA9RghPZBbUchA9HkrmLKaWvkLXU29"
		alice  = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
		carol  = "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn"
	)
	usd := func(value string) map[string]any {
		return map[string]any{"currency": "USD", "issuer": issuer, "value": value}
	}
	offer := func(kind, owner string, seq uint32, gets, pays, remainingGets, remainingPays string) map[string]any {
		return map[string]any{kind: map[string]any{
			"LedgerEntryType": "Offer",
			"FinalFields":     map[string]any{"Account": owner, "Sequence": seq, "TakerGets": remainingGets, "TakerPays": usd(remainingPays)},
			"PreviousFields":  map[string]any{"TakerGets": gets, "TakerPays": usd(pays)},
		}}
	}
	row := func(a, b, rate string) []map[string]any {
		return []map[string]any{{
			"currency_a": "XRP_drops", "currency_b": issuer + "/USD", "volume_a": a, "volume_b": b,
			"open": rate, "high": rate, "low": rate, "close": rate,
		}}
	}
	own := map[string]any{"DeletedNode": map[string]any{
		"LedgerEntryType": "Offer", "FinalFields": map[string]any{"Account": validBookChangesTxJSON()["Account"], "Sequence": 5, "TakerGets": "3000000", "TakerPays": usd("6")},
	}}
	full := offer("DeletedNode", alice, 5, "2000000", "2", "0", "0")
	part := offer("ModifiedNode", alice, 5, "2000000", "2", "1000000", "1")
	second := offer("DeletedNode", carol, 4, "10000000", "5", "0", "0")
	for _, tc := range []struct {
		name    string
		replace uint32
		nodes   []any
		want    []map[string]any
	}{
		{"same sequence", 5, []any{own, full}, []map[string]any{}},
		{"missing original", 5, []any{full}, []map[string]any{}},
		{"other sequence", 4, []any{full}, row("2000000", "2", "1000000")},
		{"plain cross", 0, []any{full}, row("2000000", "2", "1000000")},
		{"partial", 5, []any{part, own}, row("1000000", "1", "1000000")},
		{"matching first", 5, []any{full, second}, row("10000000", "5", "2000000")},
		{"matching last", 5, []any{second, full}, row("10000000", "5", "2000000")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := validBookChangesTxJSON()
			tx["TransactionType"] = "OfferCreate"
			tx["Sequence"] = uint32(6)
			tx["TakerGets"], tx["TakerPays"] = usd("10"), "10000000"
			if tc.replace != 0 {
				tx["OfferSequence"] = tc.replace
			}
			meta := map[string]any{"AffectedNodes": tc.nodes}
			blob, err := json.Marshal(StoredTransaction{TxJSON: tx, Meta: meta})
			require.NoError(t, err)
			ledger := mptBookChangesLedger{blob: blob}
			result, err := computeBookChangesContext(t.Context(), ledger)
			require.NoError(t, err)
			require.Equal(t, tc.want, result["changes"])
			stream, err := ComputeBookChangesFromTransactionsStrict(ledger, []BookChangesTransaction{{Transaction: tx, Metadata: meta}})
			require.NoError(t, err)
			require.Equal(t, result, stream)
		})
	}
}
