package rpc

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestAMMInfoSelectedLedgerErrors(t *testing.T) {
	method := &handlers.AMMInfoMethod{}
	ctx := &types.RpcContext{Context: t.Context(), Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: newMockLedgerService()})}
	hash := handlers.FormatLedgerHash([32]byte{2})
	validated := map[string]any{"ledger_hash": hash, "ledger_index": uint32(2), "validated": true}
	history := map[string]any{"ledger_hash": handlers.FormatLedgerHash([32]byte{1}), "ledger_index": uint32(1), "validated": true}
	current := map[string]any{"ledger_current_index": uint32(3), "validated": false}
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const pair = `"asset":{"currency":"XRP"},"asset2":{"currency":"USD","issuer":"` + account + `"}`
	invalid := rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	malformed := rpcerrors.RpcErrorActMalformed("Account malformed.")
	for _, tc := range []struct {
		name    string
		version int
		params  string
		want    *rpcerrors.RpcError
		fields  map[string]any
	}{
		{"missing identifiers", 1, `{}`, invalid, current},
		{"both modes", 2, `{"ledger_index":"validated","amm_account":"bad",` + pair + `}`, invalid, validated},
		{"account checked first", 3, `{"ledger_index":"validated","amm_account":"bad",` + pair + `}`, malformed, validated},
		{"issue checked first", 3, `{"ledger_hash":"` + hash + `","asset":{}}`, rpcerrors.RpcErrorIssueMalformed(), validated},
		{"absent LP", 2, `{"ledger_index":"current","account":"` + account + `",` + pair + `}`, malformed, current},
		{"missing pool", 2, `{"ledger_index":1,` + pair + `}`, rpcerrors.RpcErrorActNotFound("Account not found."), history},
		{"unknown ledger", 3, `{"ledger_index":99}`, rpcerrors.RpcErrorLgrNotFound("ledgerNotFound"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx.ApiVersion = tc.version
			result, err := method.Handle(ctx, json.RawMessage(tc.params))
			require.Nil(t, result)
			require.NotNil(t, err)
			require.Equal(t, tc.want.WithExtra(tc.fields).ResponseFields(), err.ResponseFields())
		})
	}
}
