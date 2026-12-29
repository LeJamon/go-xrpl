package handlers

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

type pathSelectionLedger struct{ *pathFindTestLedger }

func (s pathSelectionLedger) GetOpenLedgerView() (types.LedgerStateView, types.LedgerReader, error) {
	return s.view, &pathFindTestReader{sequence: 8}, nil
}

func TestRipplePathFindSelectedLedgerErrors(t *testing.T) {
	hash := [32]byte{0xab}
	closed := map[string]any{"validated": true, "ledger_hash": FormatLedgerHash(hash), "ledger_index": uint32(7)}
	open := map[string]any{"validated": false, "ledger_current_index": uint32(8)}
	for _, sel := range []struct {
		name   string
		args   map[string]any
		fields map[string]any
	}{
		{"default", nil, open},
		{"current", map[string]any{"ledger_index": "current"}, open},
		{"closed", map[string]any{"ledger_index": "closed"}, closed},
		{"validated", map[string]any{"ledger_index": "validated"}, closed},
		{"sequence", map[string]any{"ledger_index": 7}, closed},
		{"hash", map[string]any{"ledger_hash": FormatLedgerHash(hash)}, closed},
		{"network", nil, nil},
		{"unavailable", map[string]any{"ledger_index": 6}, nil},
	} {
		for api := 1; api <= 3; api++ {
			t.Run(fmt.Sprintf("%s/v%d", sel.name, api), func(t *testing.T) {
				info := freshPathFindInfo()
				info.Standalone = sel.name != "network"
				info.ValidatedLedgerSeq = 7
				info.ClosedLedgerHash = hash
				view := &pathFindTestView{}
				ledger := pathSelectionLedger{&pathFindTestLedger{info: info, view: view, reader: &pathFindTestReader{sequence: 7, hash: hash, closed: true, validated: true}}}
				ctx := &types.RpcContext{Context: t.Context(), ApiVersion: api, Services: types.NewTestServiceGraph(&types.ServiceContainer{
					Ledger: ledger, Capabilities: types.RPCCapabilities{PathSearchMax: 3}, ClientLoad: types.NewClientLoadShedder(),
				})}
				checkPathSelectionErrors(t, ctx, view, sel.args, sel.fields)
			})
		}
	}
}

func checkPathSelectionErrors(t *testing.T, ctx *types.RpcContext, view *pathFindTestView, selector, fields map[string]any) {
	t.Helper()
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	amount := func(value string) map[string]any {
		return map[string]any{"currency": "USD", "issuer": account, "value": value}
	}
	for _, tc := range []struct {
		token  string
		code   int
		change map[string]any
	}{
		{"srcActMissing", 66, map[string]any{"source_account": nil}},
		{"dstActMissing", 49, map[string]any{"destination_account": nil}},
		{"dstAmtMissing", 52, map[string]any{"destination_amount": nil}},
		{"srcActMalformed", 65, map[string]any{"source_account": "bad"}},
		{"dstActMalformed", 48, map[string]any{"destination_account": "bad"}},
		{"dstAmtMalformed", 51, map[string]any{"destination_amount": "bad"}},
		{"sendMaxMalformed", 64, map[string]any{"destination_amount": amount("-1"), "send_max": "bad"}},
		{"srcCurMalformed", 69, map[string]any{"source_currencies": []any{}}},
		{"srcIsrMalformed", 70, map[string]any{"source_currencies": []any{map[string]any{"currency": "USD", "issuer": "bad"}}}},
		{"domainMalformed", 97, map[string]any{"domain": "bad"}},
		{"srcActNotFound", 67, nil},
		{"actNotFound", 19, map[string]any{"destination_amount": amount("5")}},
	} {
		t.Run(tc.token, func(t *testing.T) {
			params := map[string]any{"source_account": account, "destination_account": account, "destination_amount": "1000000"}
			maps.Copy(params, selector)
			for k, v := range tc.change {
				if v == nil {
					delete(params, k)
				} else {
					params[k] = v
				}
			}
			calls := 0
			view.existsFn = func() (bool, error) { calls++; return tc.token == "actNotFound" && calls == 1, nil }
			raw, err := json.Marshal(params)
			require.NoError(t, err)
			_, rpcErr := (&ripplePathFindMethod{}).Handle(ctx, raw)
			require.NotNil(t, rpcErr)
			if selector["ledger_index"] == 6 {
				require.Equal(t, "lgrNotFound", rpcErr.ErrorString)
			} else {
				require.Equal(t, tc.token, rpcErr.ErrorString)
				require.Equal(t, tc.code, int(rpcErr.Code))
			}
			require.Equal(t, fields, rpcErr.Extra)
		})
	}
}
