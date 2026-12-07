package invariants

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

// ammBidFloorView holds an XRP(100)/USD(100) pool, so the LPToken balance at
// creation is 100'000 and the floor is 10.
func ammBidFloorView(t *testing.T) mapView {
	t.Helper()
	ammID, err := state.DecodeAccountID(addrHolderA)
	require.NoError(t, err)
	issuerID, err := state.DecodeAccountID(addrIssuer)
	require.NoError(t, err)
	low, high, balance := addrHolderA, addrIssuer, "100"
	if state.CompareAccountIDs(ammID, issuerID) > 0 {
		low, high, balance = addrIssuer, addrHolderA, "-100"
	}
	return mapView{data: map[[32]byte][]byte{
		keylet.Account(ammID).Key: mustSerializeAccount(t, &state.AccountRoot{Account: addrHolderA, Balance: 100_000_000}),
		keylet.Line(ammID, issuerID, "USD").Key: mustEncode(t, map[string]any{
			"LedgerEntryType":   "RippleState",
			"Flags":             uint32(0),
			"Balance":           map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji", "value": balance},
			"LowLimit":          map[string]any{"currency": "USD", "issuer": low, "value": "0"},
			"HighLimit":         map[string]any{"currency": "USD", "issuer": high, "value": "0"},
			"PreviousTxnID":     "0000000000000000000000000000000000000000000000000000000000000000",
			"PreviousTxnLgrSeq": uint32(0),
		}),
	}}
}

// Reference: rippled InvariantsAMM_test.cpp testAMMBidLPTokenFloor
func TestValidAMMBidLPTokenFloor(t *testing.T) {
	view := ammBidFloorView(t)
	tx := ammBidTx{stubTx{txType: protocol.TxTypeAMMBid}}
	for _, fixed := range []bool{true, false} {
		builder := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
		if !fixed {
			builder.Disable(amendment.FeatureFixCleanup3_5_0)
		}
		rules := builder.Build()
		for _, tc := range []struct {
			lpTokens string
			fails    bool
		}{
			{lpTokens: "10"},
			{lpTokens: "9", fails: fixed},
		} {
			t.Run(fmt.Sprintf("fixCleanup3_5_0=%t/lpTokens=%s", fixed, tc.lpTokens), func(t *testing.T) {
				entries := []InvariantEntry{{
					EntryType: entry.TypeAMM,
					Before:    ammSLE(t, addrHolderA, "100000"),
					After:     ammSLE(t, addrHolderA, tc.lpTokens),
				}}
				v := checkValidAMM(tx, TesSUCCESS, entries, view, rules)
				if !tc.fails {
					require.Nil(t, v)
					return
				}
				require.NotNil(t, v)
				require.Equal(t, "ValidAMM", v.Name)
			})
		}
	}
}
