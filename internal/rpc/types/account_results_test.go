package types

import (
	"encoding/json"
	"reflect"
	"testing"

	accountresult "github.com/LeJamon/go-xrpl/internal/ledger/query/result"
	"github.com/stretchr/testify/require"
)

func TestAccountResultAliasesRemainSharedAcrossLayers(t *testing.T) {
	for _, test := range []struct {
		name  string
		rpc   any
		query any
	}{
		{name: "trust line", rpc: TrustLine{}, query: accountresult.TrustLine{}},
		{name: "account lines", rpc: AccountLinesResult{}, query: accountresult.AccountLinesResult{}},
		{name: "account offer", rpc: AccountOffer{}, query: accountresult.AccountOffer{}},
		{name: "account offers", rpc: AccountOffersResult{}, query: accountresult.AccountOffersResult{}},
		{name: "account channel", rpc: AccountChannel{}, query: accountresult.AccountChannel{}},
		{name: "account channels", rpc: AccountChannelsResult{}, query: accountresult.AccountChannelsResult{}},
		{name: "account object", rpc: AccountObjectItem{}, query: accountresult.AccountObjectItem{}},
		{name: "account objects", rpc: AccountObjectsResult{}, query: accountresult.AccountObjectsResult{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, reflect.TypeOf(test.query), reflect.TypeOf(test.rpc))
		})
	}
}

func TestAccountResultJSONRetainsZeroValuesAndOmissions(t *testing.T) {
	result := AccountLinesResult{
		Account: "rAccount",
		Lines: []TrustLine{{
			Account:   "rPeer",
			Balance:   "0",
			Currency:  "USD",
			Limit:     "0",
			LimitPeer: "0",
		}},
	}

	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(encoded, &wire))
	require.Equal(t, "rAccount", wire["account"])
	require.Equal(t, []any{map[string]any{
		"account":    "rPeer",
		"balance":    "0",
		"currency":   "USD",
		"limit":      "0",
		"limit_peer": "0",
	}}, wire["lines"])
	require.NotContains(t, wire, "marker")
}

func TestAccountResultAliasesRetainSliceBackingStorage(t *testing.T) {
	source := &accountresult.AccountObjectsResult{
		AccountObjects: []accountresult.AccountObjectItem{{
			Index: "index",
			Data:  []byte{1},
		}},
	}
	exposed := (*AccountObjectsResult)(source)

	require.Same(t, &source.AccountObjects[0], &exposed.AccountObjects[0])
	exposed.AccountObjects[0].Data[0] = 2
	require.Equal(t, byte(2), source.AccountObjects[0].Data[0])
}
