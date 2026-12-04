package rpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestMultisigningRequiresTransactionObject(t *testing.T) {
	ctx := signingEnabledContext(&types.RpcContext{
		Context: context.Background(), ApiVersion: types.ApiVersion1,
		Services: newSubmitTestServices(newMockLedgerServiceSubmit()),
	})
	for _, value := range []any{nil, "Payment", []any{}} {
		params, err := json.Marshal(map[string]any{"account": validAccountAddress, "tx_json": value})
		require.NoError(t, err)
		for _, handler := range []types.MethodHandler{&handlers.SignForMethod{}, &handlers.SubmitMultisignedMethod{}} {
			_, rpcErr := handler.Handle(ctx, params)
			require.NotNil(t, rpcErr)
			require.Equal(t, "Invalid field 'tx_json', not object.", rpcErr.Message)
		}
	}
}

func TestMultiSigningArrayOrObjectSigningPubKeyReturnsInternal(t *testing.T) {
	for name, value := range map[string]any{
		"array":  []any{},
		"object": map[string]any{},
	} {
		for _, target := range []struct {
			name    string
			present bool
		}{
			{name: "without target"},
			{name: "with target", present: true},
		} {
			t.Run(name+"/"+target.name, func(t *testing.T) {
				txJSON := validMultisignedTxJSON(t)
				txJSON["SigningPubKey"] = value

				submitParams := map[string]any{"tx_json": txJSON}
				if target.present {
					submitParams["signature_target"] = "CounterpartySignature"
				}
				submitRequest, err := json.Marshal(submitParams)
				require.NoError(t, err)
				submitContext := signingEnabledContext(&types.RpcContext{
					Context:    context.Background(),
					ApiVersion: types.ApiVersion1,
					Services:   newSubmitTestServices(newMockLedgerServiceSubmit()),
				})
				_, submitErr := (&handlers.SubmitMultisignedMethod{}).Handle(submitContext, submitRequest)
				require.NotNil(t, submitErr)
				if target.present {
					require.Equal(t, rpcerrors.RpcINVALID_PARAMS, submitErr.Code)
					require.Equal(t, "Field 'tx_json.SigningPubKey' has bad type.", submitErr.Message)
				} else {
					require.Equal(t, rpcerrors.RpcINTERNAL, submitErr.Code)
					require.Equal(t, "internal", submitErr.ErrorString)
					require.Equal(t, "Internal error.", submitErr.Message)
				}

				signParams := map[string]any{
					"account":    "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
					"tx_json":    txJSON,
					"passphrase": "masterpassphrase",
					"key_type":   "secp256k1",
				}
				if target.present {
					signParams["signature_target"] = "CounterpartySignature"
				}
				params, err := json.Marshal(signParams)
				require.NoError(t, err)
				signContext := signingEnabledContext(&types.RpcContext{
					Context:    context.Background(),
					ApiVersion: types.ApiVersion1,
				})
				_, signErr := (&handlers.SignForMethod{}).Handle(signContext, params)
				require.NotNil(t, signErr)
				if target.present {
					require.Equal(t, rpcerrors.RpcINVALID_PARAMS, signErr.Code)
					require.Equal(t, "Field 'tx_json.SigningPubKey' has bad type.", signErr.Message)
				} else {
					require.Equal(t, rpcerrors.RpcINTERNAL, signErr.Code)
					require.Equal(t, "internal", signErr.ErrorString)
					require.Equal(t, "Internal error.", signErr.Message)
				}
			})
		}
	}
}
