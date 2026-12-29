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
		{
			name:        "quotient above int64 drops a digit",
			gets:        "95000000000000000",
			pays:        "1",
			wantVolumeB: "1",
			wantRate:    "95e15",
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
			require.Equal(t, test.gets, change["volume_a"])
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
	mpt := func(value string) map[string]any {
		return map[string]any{"mpt_issuance_id": rpcMPTID, "value": value}
	}
	transaction := validBookChangesTxJSON()
	metadata := map[string]any{"AffectedNodes": []any{
		modifiedBookOffer(amount("CCC", "4"), amount("DDD", "2"), amount("CCC", "2"), amount("DDD", "1")),
		modifiedBookOffer(amount("CCC", "2e80"), amount("DDD", "2e-81"), amount("CCC", "1e80"), amount("DDD", "1e-81")),
		modifiedBookOffer(mpt("3600000000000000000"), amount("USD", "18"), mpt("1800000000000000000"), amount("USD", "9")),
		modifiedBookOffer(amount("CCC", "3"), amount("DDD", "1"), amount("CCC", "0"), amount("DDD", "0")),
	}}
	blob, err := json.Marshal(StoredTransaction{TxJSON: transaction, Meta: metadata})
	require.NoError(t, err)

	ledger := mptBookChangesLedger{blob: blob}
	result := ComputeBookChanges(ledger)
	require.Equal(t, result, computeBookChangesFromTransactions(ledger, []BookChangesTransaction{{
		Transaction: transaction,
		Metadata:    metadata,
	}}))
	require.Equal(t, []map[string]any{{
		"mpt_issuance_id_a": rpcMPTID,
		"currency_b":        issuer + "/USD",
		"volume_a":          "1800000000000000000",
		"volume_b":          "9",
		"open":              "2e17",
		"high":              "2e17",
		"low":               "2e17",
		"close":             "2e17",
	}, {
		"currency_a": issuer + "/CCC",
		"currency_b": issuer + "/DDD",
		"volume_a":   "5",
		"volume_b":   "2",
		"open":       "2",
		"high":       "3",
		"low":        "2",
		"close":      "3",
	}}, result["changes"])
}

func TestComputeBookChangesCancelFilterMatchesDeletedSequence(t *testing.T) {
	const (
		submitter = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		other     = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
		sequence  = uint32(7)
	)
	usd := func(value string) map[string]any {
		return map[string]any{"currency": "USD", "issuer": submitter, "value": value}
	}
	deletedOffer := func(account string, sequence uint32, gets, pays string) map[string]any {
		return map[string]any{"DeletedNode": map[string]any{
			"LedgerEntryType": "Offer",
			"PreviousFields":  map[string]any{"TakerGets": gets, "TakerPays": usd(pays)},
			"FinalFields": map[string]any{
				"Account": account, "Sequence": sequence, "TakerGets": "0", "TakerPays": usd("0"),
			},
		}}
	}

	for _, txType := range []string{"OfferCreate", "OfferCancel"} {
		t.Run(txType, func(t *testing.T) {
			transaction := validBookChangesTxJSON()
			transaction["TransactionType"] = txType
			transaction["OfferSequence"] = sequence
			if txType == "OfferCreate" {
				transaction["TakerGets"] = usd("5")
				transaction["TakerPays"] = "10"
			}
			metadata := map[string]any{"AffectedNodes": []any{
				deletedOffer(submitter, sequence, "100", "1"),
				deletedOffer(other, sequence, "10", "5"),
				deletedOffer(submitter, sequence+1, "4", "1"),
			}}
			blob, err := json.Marshal(StoredTransaction{TxJSON: transaction, Meta: metadata})
			require.NoError(t, err)

			ledger := mptBookChangesLedger{blob: blob}
			result := ComputeBookChanges(ledger)
			require.Equal(t, []map[string]any{{
				"currency_a": "XRP_drops",
				"currency_b": submitter + "/USD",
				"volume_a":   "4",
				"volume_b":   "1",
				"open":       "4",
				"high":       "4",
				"low":        "4",
				"close":      "4",
			}}, result["changes"])
			stream, err := ComputeBookChangesFromTransactionsStrict(ledger, []BookChangesTransaction{{
				Transaction: transaction, Metadata: metadata,
			}})
			require.NoError(t, err)
			require.Equal(t, result, stream)
		})
	}
}

func modifiedBookOffer(gets, pays, finalGets, finalPays map[string]any) map[string]any {
	return map[string]any{"ModifiedNode": map[string]any{
		"LedgerEntryType": "Offer",
		"PreviousFields":  map[string]any{"TakerGets": gets, "TakerPays": pays},
		"FinalFields":     map[string]any{"TakerGets": finalGets, "TakerPays": finalPays},
	}}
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
	amount := func(currency, value string) map[string]any {
		return map[string]any{"currency": currency, "issuer": issuer, "value": value}
	}
	crossing := func(gets, pays string) map[string]any {
		return modifiedBookOffer(amount("AAA", gets), amount("BBB", pays), amount("AAA", "0"), amount("BBB", "0"))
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

func TestComputeBookChangesSkipsOverflowingMPTVolume(t *testing.T) {
	const secondID = "00000005AE123A8556F3CF91154711376AFB0F894F832B3D"
	const half = "5000000000000000000"
	amount := func(id, value string) map[string]any {
		return map[string]any{"mpt_issuance_id": id, "value": value}
	}
	crossing := func(gets, pays string) map[string]any {
		return modifiedBookOffer(amount(rpcMPTID, gets), amount(secondID, pays), amount(rpcMPTID, "0"), amount(secondID, "0"))
	}
	transaction := validBookChangesTxJSON()
	metadata := map[string]any{"AffectedNodes": []any{crossing(half, half), crossing("1", half)}}
	blob, err := json.Marshal(StoredTransaction{TxJSON: transaction, Meta: metadata})
	require.NoError(t, err)
	ledger := mptBookChangesLedger{blob: blob}

	result := ComputeBookChanges(ledger)
	require.Equal(t, []map[string]any{{
		"mpt_issuance_id_a": rpcMPTID,
		"mpt_issuance_id_b": secondID,
		"volume_a":          half,
		"volume_b":          half,
		"open":              "1",
		"high":              "1",
		"low":               "1",
		"close":             "1",
	}}, result["changes"])
	stream, err := ComputeBookChangesFromTransactionsStrict(ledger, []BookChangesTransaction{{
		Transaction: transaction, Metadata: metadata,
	}})
	require.NoError(t, err)
	require.Equal(t, result, stream)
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
