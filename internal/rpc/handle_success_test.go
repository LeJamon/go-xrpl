package rpc

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func handleSuccess(t *testing.T, method types.MethodHandler, ctx *types.RpcContext, params any) any {
	t.Helper()
	data, err := json.Marshal(params)
	require.NoError(t, err)
	result, rpcErr := method.Handle(ctx, data)
	require.Nil(t, rpcErr)
	return result
}
