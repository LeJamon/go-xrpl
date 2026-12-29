package rpc

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestGetAggregatePriceReporterAccount(t *testing.T) {
	method := &handlers.GetAggregatePriceMethod{}
	ctx := &types.RpcContext{Context: t.Context(), Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: newAggregatePriceLedgerService()})}
	for _, version := range []int{1, 2, 3} {
		ctx.ApiVersion = version
		for _, view := range []string{"current", "validated"} {
			fields := map[string]any{"ledger_current_index": uint32(3), "validated": false}
			if view == "validated" {
				fields = map[string]any{"ledger_index": uint32(2), "ledger_hash": handlers.FormatLedgerHash([32]byte{2}), "validated": true}
			}
			check := func(ledger any, account, document any, want *rpcerrors.RpcError) {
				t.Helper()
				reporter := map[string]any{"account": account}
				if document != nil {
					reporter["oracle_document_id"] = document
				}
				params, err := json.Marshal(map[string]any{"base_asset": "XRP", "quote_asset": "USD", "ledger_index": ledger, "oracles": []any{reporter}})
				require.NoError(t, err)
				result, rpcErr := method.Handle(ctx, params)
				require.Nil(t, result)
				require.NotNil(t, rpcErr)
				require.Equal(t, want.ResponseFields(), rpcErr.ResponseFields(), "api %d, params %s", version, params)
				require.Equal(t, want.IsHandlerException(), rpcErr.IsHandlerException())
			}
			for _, account := range []any{nil, true, 1, "bad"} {
				check(view, account, 1, rpcerrors.RpcErrorInvalidParams("Invalid parameters.").WithExtra(fields))
			}
			for _, account := range []any{[]any{}, map[string]any{}} {
				check(view, account, nil, rpcerrors.RpcErrorOracleMalformed().WithExtra(fields))
				check(99, account, 1, rpcerrors.RpcErrorLgrNotFound("ledgerNotFound"))
				check(view, account, 1, rpcerrors.RpcErrorHandlerException())
				check(view, account, "bad", rpcerrors.RpcErrorHandlerException())
			}
		}
	}
}
