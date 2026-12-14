package rpcenv

import (
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestLedgerRequestUnknownHashInStandalone(t *testing.T) {
	env := New(t)
	hash := strings.Repeat("1", 64)
	progress := map[string]any{"hash": hash, "have_header": false, "peers": 0, "timeouts": 0}
	for range 2 {
		result, rpcErr := env.RPC("ledger_request", map[string]string{"ledger_hash": hash})
		require.Nil(t, rpcErr)
		require.Equal(t, progress, result)
	}
	result, rpcErr := env.RPC("fetch_info", nil)
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{"info": map[string]any{hash: progress}}, result)
	result, rpcErr = env.RPC("fetch_info", map[string]bool{"clear": true})
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{"clear": true, "info": map[string]any{}}, result)
}

func TestLedgerRequestValidatedAgeUsesEnvClock(t *testing.T) {
	env := New(t)
	env.Close()
	seq := env.LastClosedLedger().Sequence()
	env.Close()
	params := map[string]any{"ledger_index": seq}
	env.SetTime(env.LastClosedLedger().CloseTime().Add(120 * time.Second))
	result, rpcErr := env.RPCAs("ledger_request", params, types.RoleAdmin, types.ApiVersion2)
	require.Nil(t, rpcErr)
	require.Equal(t, seq, result.(map[string]any)["ledger_index"])

	env.AdvanceTime(time.Second)
	_, rpcErr = env.RPCAs("ledger_request", params, types.RoleAdmin, types.ApiVersion2)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcNOT_SYNCED, rpcErr.Code)
}
