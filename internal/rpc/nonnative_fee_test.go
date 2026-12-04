package rpc

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestSubmitMultisignedNonnativeFeeCountsAsHandlerException(t *testing.T) {
	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "1/USD/rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"

	ledger := newMockLedgerServiceSubmit()
	ledger.serverInfo.ServerState = "full"
	diagnostics := NewRPCDiagnostics()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion1,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger:         ledger,
			RPCDiagnostics: diagnostics,
		}),
	}
	const method = "submit_multisigned"
	resolution := methodResolution{handler: &handlers.SubmitMultisignedMethod{}, resolved: true}
	_, rpcErr := dispatchResolvedMethod(ctx.Services, ctx, method, makeSubmitMultisignedParams(t, txJSON), resolution, rpcLog())
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	require.Equal(t, "Internal error.", rpcErr.Message)
	stats := diagnostics.Snapshot().Methods[method]
	require.Equal(t, uint64(1), stats.Errored)
	require.Zero(t, stats.Finished)
}

func TestSubmitMultisignedNonnativeFeeDoesNotMaskTxnSignature(t *testing.T) {
	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "1/USD/rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	txJSON["TxnSignature"] = "DEADBEEF"

	ctx := signingEnabledContext(&types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   newSubmitTestServices(newMockLedgerServiceSubmit()),
	})
	_, rpcErr := (&handlers.SubmitMultisignedMethod{}).Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcSIGNING_MALFORMED, rpcErr.Code)
}
