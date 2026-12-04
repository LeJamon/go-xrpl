package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestSignDelegateSetPermissionsUsesNamesAndPreservesUnknownValues(t *testing.T) {
	const unknownPermission uint32 = 4294967295

	request := map[string]any{
		"offline":    true,
		"passphrase": "masterpassphrase",
		"key_type":   "secp256k1",
		"tx_json": map[string]any{
			"TransactionType": "DelegateSet",
			"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Authorize":       "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Permissions": []any{
				map[string]any{"Permission": map[string]any{"PermissionValue": "Payment"}},
				map[string]any{"Permission": map[string]any{"PermissionValue": "PaymentMint"}},
				map[string]any{"Permission": map[string]any{"PermissionValue": unknownPermission}},
			},
			"Fee":      "10",
			"Sequence": uint32(1),
		},
	}
	params, err := json.Marshal(request)
	require.NoError(t, err)

	ctx := signingEnabledContext(&types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	})
	result, rpcErr := (&handlers.SignMethod{}).Handle(ctx, params)
	require.Nil(t, rpcErr)
	resultMap := result.(map[string]any)

	txJSON := resultMap["tx_json"].(map[string]any)
	permissions := txJSON["Permissions"].([]any)
	require.Len(t, permissions, 3)
	require.Equal(t, "Payment", permissionValue(t, permissions[0]))
	require.Equal(t, "PaymentMint", permissionValue(t, permissions[1]))
	require.IsType(t, uint32(0), permissionValue(t, permissions[2]))
	require.Equal(t, unknownPermission, permissionValue(t, permissions[2]))

	blob, err := hex.DecodeString(resultMap["tx_blob"].(string))
	require.NoError(t, err)
	decoded, err := binarycodec.DecodeBytesGeneric(blob)
	require.NoError(t, err)
	decodedPermissions := decoded["Permissions"].([]any)
	require.Len(t, decodedPermissions, 3)
	require.Equal(t, "Payment", permissionValue(t, decodedPermissions[0]))
	require.Equal(t, "PaymentMint", permissionValue(t, decodedPermissions[1]))
	require.IsType(t, uint32(0), permissionValue(t, decodedPermissions[2]))
	require.Equal(t, unknownPermission, permissionValue(t, decodedPermissions[2]))
}

func permissionValue(t *testing.T, permission any) any {
	t.Helper()
	permissionObject := permission.(map[string]any)["Permission"].(map[string]any)
	return permissionObject["PermissionValue"]
}
