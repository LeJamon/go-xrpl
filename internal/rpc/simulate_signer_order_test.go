package rpc

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/stretchr/testify/require"
)

func TestSimulateRejectsSignersOutOfAccountOrder(t *testing.T) {
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger:       rpcadapter.NewLedgerServiceAdapter(svc),
			Capabilities: types.RPCCapabilities{SigningEnabled: true},
		}),
	}
	call := func(t *testing.T, handler types.MethodHandler, params map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		result, rpcErr := handler.Handle(ctx, raw)
		require.Nil(t, rpcErr)
		raw, err = json.Marshal(result)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		return fields
	}

	owner, unknown := jtx.MasterAccount(), jtx.NewAccount("unknown")
	low, high := jtx.NewAccount("signer-a"), jtx.NewAccount("signer-b")
	if bytes.Compare(low.ID[:], high.ID[:]) > 0 {
		low, high = high, low
	}
	entry := func(signer *jtx.Account) map[string]any {
		return map[string]any{"SignerEntry": map[string]any{"Account": signer.Address, "SignerWeight": 1}}
	}
	submitted := call(t, &handlers.SubmitMethod{}, map[string]any{"secret": "masterpassphrase", "tx_json": map[string]any{
		"TransactionType": "SignerListSet", "Account": owner.Address, "SignerQuorum": 2,
		"SignerEntries": []any{entry(high), entry(low)},
	}})
	require.Equal(t, "tesSUCCESS", submitted["engine_result"])
	_, err = svc.AcceptLedger(t.Context())
	require.NoError(t, err)

	for _, test := range []struct {
		name    string
		signers []*jtx.Account
		want    string
	}{
		{name: "in order", signers: []*jtx.Account{low, high}, want: "tesSUCCESS"},
		{name: "out of order", signers: []*jtx.Account{high, low}, want: "tefBAD_SIGNATURE"},
		{name: "last entry only", signers: []*jtx.Account{high}, want: "tefBAD_QUORUM"},
		{name: "unknown signer", signers: []*jtx.Account{low, unknown}, want: "tefBAD_SIGNATURE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			signers := make([]any, len(test.signers))
			for i, signer := range test.signers {
				signers[i] = map[string]any{"Signer": map[string]any{"Account": signer.Address}}
			}
			result := call(t, &handlers.SimulateMethod{}, map[string]any{"tx_json": map[string]any{
				"TransactionType": "AccountSet", "Account": owner.Address, "Signers": signers,
			}})
			require.Equal(t, test.want, result["engine_result"])
			require.Equal(t, false, result["applied"])
		})
	}
}
