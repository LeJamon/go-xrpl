package rpc

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestSubmitMultisignedNonnativeFeeUsesTypedValidation(t *testing.T) {
	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "1/USD/rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"

	ctx := signingEnabledContext(&types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   newSubmitTestServices(newMockLedgerServiceSubmit()),
	})
	_, rpcErr := (&handlers.SubmitMultisignedMethod{}).Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	require.Equal(t, "Invalid Fee field.  Fees must be specified in XRP.", rpcErr.Message)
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
