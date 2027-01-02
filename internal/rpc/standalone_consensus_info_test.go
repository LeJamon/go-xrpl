package rpc

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestConsensusInfoStandalone(t *testing.T) {
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	config := genesis.DefaultConfig()
	config.CloseTimeResolution = 20
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: config})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	ledger := adapter.NewLedgerServiceAdapter(svc)
	services := types.NewServiceContainer(ledger)
	services.BetaRPCAPI = true
	query := func(api int) map[string]any {
		t.Helper()
		graph := types.NewTestServiceGraph(services)
		ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: api, Services: graph}
		params := json.RawMessage(`{"full":false}`)
		result, rpcErr := dispatchMethod(reg, nil, graph, ctx, "consensus_info", params, rpcerrors.RpcErrorForbidden, rpcLog())
		require.Nil(t, rpcErr)
		return result.(map[string]any)["info"].(map[string]any)
	}

	for _, version := range []int{1, 2, 3} {
		info, err := json.Marshal(query(version))
		require.NoError(t, err)
		require.JSONEq(t, `{
			"phase":"open", "validating":false, "proposing":false, "synched":true,
			"proposers":0, "ledger_seq":3, "close_granularity":20, "close_resolution":20,
			"converge_percent":0, "have_time_consensus":false,
			"previous_proposers":0, "previous_mseconds":15000
		}`, string(info), "API v%d", version)
	}
	_, err = ledger.AcceptLedger(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint32(4), query(2)["ledger_seq"])

	live := map[string]any{"phase": "establish", "validating": true}
	services.ConsensusInfo = func(full bool) map[string]any {
		require.True(t, full)
		return live
	}
	require.Equal(t, live, query(2))
}
