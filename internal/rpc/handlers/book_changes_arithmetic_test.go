package handlers

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/stretchr/testify/require"
)

func TestComputeBookChangesCanonicalArithmeticAndRendering(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	tests := []struct {
		name        string
		gets, pays  string
		wantVolumeB string
		wantRate    string
	}{
		{
			name:        "divide rounds one third like STAmount",
			gets:        "1",
			pays:        "3",
			wantVolumeB: "3",
			wantRate:    "0.3333333333333334",
		},
		{
			name:        "scientific output uses IOU Number formatting",
			gets:        "1",
			pays:        "1000000000000000e5",
			wantVolumeB: "1e20",
			wantRate:    "1e-20",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			amount := func(value string) map[string]any {
				return map[string]any{"currency": "USD", "issuer": issuer, "value": value}
			}
			transaction := validBookChangesTxJSON()
			metadata := map[string]any{"AffectedNodes": []any{
				map[string]any{"ModifiedNode": map[string]any{
					"LedgerEntryType": "Offer",
					"PreviousFields": map[string]any{
						"TakerGets": test.gets,
						"TakerPays": amount(test.pays),
					},
					"FinalFields": map[string]any{
						"TakerGets": "0",
						"TakerPays": amount("0"),
					},
				}},
			}}
			blob, err := json.Marshal(StoredTransaction{TxJSON: transaction, Meta: metadata})
			require.NoError(t, err)

			ledger := mptBookChangesLedger{blob: blob}
			result := ComputeBookChanges(ledger)
			predecoded := computeBookChangesFromTransactions(ledger, []BookChangesTransaction{{
				Transaction: transaction,
				Metadata:    metadata,
			}})
			require.Equal(t, result, predecoded)
			changes := result["changes"].([]map[string]any)
			require.Len(t, changes, 1)
			change := changes[0]
			require.Equal(t, "1", change["volume_a"])
			require.Equal(t, test.wantVolumeB, change["volume_b"])
			for _, field := range []string{"high", "low", "open", "close"} {
				require.Equal(t, test.wantRate, change[field], field)
			}
		})
	}
}

func TestComputeBookChangesFromTransactionsStrict(t *testing.T) {
	ledger := mptBookChangesLedger{}

	result, err := ComputeBookChangesFromTransactionsStrict(ledger, nil)
	require.NoError(t, err)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	require.NotEqual(t, "null", string(encoded))
	require.Equal(t, []map[string]any{}, result["changes"])

	for _, test := range []struct {
		name         string
		ledger       BookChangesHeader
		transactions []BookChangesTransaction
	}{
		{name: "nil ledger header"},
		{
			name:   "nil transaction projection",
			ledger: ledger,
			transactions: []BookChangesTransaction{{
				Metadata: map[string]any{"AffectedNodes": []any{}},
			}},
		},
		{
			name:   "nil metadata projection",
			ledger: ledger,
			transactions: []BookChangesTransaction{{
				Transaction: validBookChangesTxJSON(),
			}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := ComputeBookChangesFromTransactionsStrict(test.ledger, test.transactions)
			require.Error(t, err)
			require.Nil(t, result)
		})
	}
}

func validBookChangesTxJSON() map[string]any {
	return map[string]any{
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Fee":             "10",
		"Sequence":        uint32(1),
		"SigningPubKey":   "",
		"TransactionType": "AccountSet",
	}
}

func TestComputeBookChangesSkipsOverflowingRate(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	amount := func(currency, value string) map[string]any {
		return map[string]any{"currency": currency, "issuer": issuer, "value": value}
	}
	offer := func(gets, pays map[string]any, finalGets, finalPays map[string]any) map[string]any {
		return map[string]any{"ModifiedNode": map[string]any{
			"LedgerEntryType": "Offer",
			"PreviousFields":  map[string]any{"TakerGets": gets, "TakerPays": pays},
			"FinalFields":     map[string]any{"TakerGets": finalGets, "TakerPays": finalPays},
		}}
	}
	transaction := validBookChangesTxJSON()
	metadata := map[string]any{"AffectedNodes": []any{
		offer(amount("AAA", "2e80"), amount("BBB", "2e-81"), amount("AAA", "1e80"), amount("BBB", "1e-81")),
		offer(amount("CCC", "4"), amount("DDD", "2"), amount("CCC", "2"), amount("DDD", "1")),
	}}
	blob, err := json.Marshal(StoredTransaction{TxJSON: transaction, Meta: metadata})
	require.NoError(t, err)

	ledger := mptBookChangesLedger{blob: blob}
	result := ComputeBookChanges(ledger)
	require.Equal(t, result, computeBookChangesFromTransactions(ledger, []BookChangesTransaction{{
		Transaction: transaction,
		Metadata:    metadata,
	}}))
	changes := result["changes"].([]map[string]any)
	require.Len(t, changes, 1)
	require.Equal(t, issuer+"/CCC", changes[0]["currency_a"])
	require.Equal(t, issuer+"/DDD", changes[0]["currency_b"])
	require.Equal(t, "2", changes[0]["close"])
}

func TestBookChangeRatePropagatesNonOverflowPanics(t *testing.T) {
	one, err := state.NewIssuedAmountFromDecimalString("1", "USD", "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh")
	require.NoError(t, err)
	zero, err := state.NewIssuedAmountFromDecimalString("0", "USD", "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh")
	require.NoError(t, err)
	require.PanicsWithValue(t, "division by zero", func() { bookChangeRate(one, zero) })
}

func TestComputeBookChangesSkipsOverflowingIOUVolume(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	fields := func(gets, pays string) map[string]any {
		return map[string]any{
			"TakerGets": map[string]any{"currency": "AAA", "issuer": issuer, "value": gets},
			"TakerPays": map[string]any{"currency": "BBB", "issuer": issuer, "value": pays},
		}
	}
	crossing := func(gets, pays string) map[string]any {
		return map[string]any{"ModifiedNode": map[string]any{
			"LedgerEntryType": "Offer",
			"PreviousFields":  fields(gets, pays),
			"FinalFields":     fields("0", "0"),
		}}
	}
	for _, tc := range []struct {
		name, gets, pays string
	}{
		{"volume A overflows", "6e95", "1e95"},
		{"volume B overflows", "1e95", "6e95"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := validBookChangesTxJSON()
			meta := map[string]any{"AffectedNodes": []any{
				crossing("5e95", "5e95"),
				crossing(tc.gets, tc.pays),
				crossing("1e95", "1e95"),
			}}
			blob, err := json.Marshal(StoredTransaction{TxJSON: tx, Meta: meta})
			require.NoError(t, err)
			ledger := mptBookChangesLedger{blob: blob}

			result := ComputeBookChanges(ledger)
			want := []map[string]any{{
				"currency_a": issuer + "/AAA",
				"currency_b": issuer + "/BBB",
				"volume_a":   "6e95",
				"volume_b":   "6e95",
				"open":       "1",
				"high":       "1",
				"low":        "1",
				"close":      "1",
			}}
			require.Equal(t, want, result["changes"])
			stream, err := ComputeBookChangesFromTransactionsStrict(ledger, []BookChangesTransaction{{
				Transaction: tx, Metadata: meta,
			}})
			require.NoError(t, err)
			require.Equal(t, result, stream)
		})
	}
}

func TestBookChangeRejectsOverflowingMPTVolume(t *testing.T) {
	const half = 5_000_000_000_000_000_000
	volume := state.NewMPTAmountWithIssuanceID(half, "", rpcMPTID)
	change := bookChange{VolumeA: state.NewXRPAmountFromInt(1), VolumeB: volume}
	require.False(t, change.addVolume(state.NewXRPAmountFromInt(1), volume))
	require.Equal(t, int64(1), change.VolumeA.Drops())
	require.Equal(t, volume, change.VolumeB)
}

func TestBookChangeXRPVolumeAtInt64Limit(t *testing.T) {
	oneDrop := state.NewXRPAmountFromInt(1)
	token := state.NewMPTAmountWithIssuanceID(1, "", rpcMPTID)
	change := bookChange{VolumeA: state.NewXRPAmountFromInt(math.MaxInt64 - 1), VolumeB: token}
	require.True(t, change.addVolume(oneDrop, token))
	require.Equal(t, int64(math.MaxInt64), change.VolumeA.Drops())
	before := change
	require.False(t, change.addVolume(oneDrop, token))
	require.Equal(t, before, change)
}
