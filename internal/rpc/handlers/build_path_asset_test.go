package handlers

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
)

// With build_path, an Amount or SendMax asset path finding cannot use is invalid.
func TestBuildPathRejectsInvalidAsset(t *testing.T) {
	ctx := signingAuthorizationContext(&signingAuthorizationLedger{})
	const valid = `{"currency":"USD","issuer":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","value":"1"}`
	for name, amount := range map[string]string{
		"zero issuer":  `{"currency":"USD","issuer":"rrrrrrrrrrrrrrrrrrrrrhoLvTp","value":"1"}`,
		"bad currency": `{"currency":"0000000000000000000000005852500000000000","issuer":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","value":"1"}`,
	} {
		for _, field := range []string{"Amount", "SendMax"} {
			t.Run(name+"/"+field, func(t *testing.T) {
				txMap := map[string]any{
					"TransactionType": "Payment",
					"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
					"Destination":     "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
					"Amount":          json.RawMessage(valid),
				}
				txMap[field] = json.RawMessage(amount)
				rpcErr := checkPaymentWithRules(txMap, json.RawMessage(`{"build_path":true}`), true, ctx, nil)
				require.NotNil(t, rpcErr)
				require.Equal(t, map[string]any{
					"error":         "invalidParams",
					"error_code":    rpcerrors.RpcINVALID_PARAMS,
					"error_message": "Invalid field 'tx_json." + field + "'.",
				}, rpcErr.ResponseFields())
			})
		}
	}

	t.Run("valid assets", func(t *testing.T) {
		txMap := map[string]any{
			"TransactionType": "Payment",
			"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination":     "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
			"Amount":          json.RawMessage(valid),
			"SendMax":         json.RawMessage(valid),
		}
		rpcErr := checkPaymentWithRules(txMap, json.RawMessage(`{"build_path":true}`), true, ctx, nil)
		require.NotNil(t, rpcErr)
		require.NotEqual(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	})
}
