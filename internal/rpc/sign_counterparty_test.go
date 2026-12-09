package rpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
)

// signOffline runs the sign handler in offline mode and returns the response map.
func signOffline(t *testing.T, params json.RawMessage) map[string]any {
	t.Helper()
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	result, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
	return result.(map[string]any)
}

// TestSign_SignatureTarget_HappyPath signs a transaction normally and then
// attaches a counterparty signature via signature_target=CounterpartySignature.
// The nested object is populated, the top-level signature is preserved, and both
// signatures verify.
func TestSign_SignatureTarget_HappyPath(t *testing.T) {
	// Primary signs (masterpassphrase → rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh).
	primary := signOffline(t, json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"Memos": []
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`))
	primaryTx := primary["tx_json"].(map[string]any)
	require.NotEmpty(t, primaryTx["SigningPubKey"])
	require.NotEmpty(t, primaryTx["TxnSignature"])
	// Strip response-only aliases the codec cannot serialize on the re-sign.
	delete(primaryTx, "hash")
	delete(primaryTx, "DeliverMax")
	primaryPubKey := primaryTx["SigningPubKey"].(string)

	// Counterparty signs into the nested object with a different key.
	params := map[string]any{
		"tx_json":          primaryTx,
		"passphrase":       "counterparty phrase",
		"key_type":         "secp256k1",
		"offline":          true,
		"signature_target": "CounterpartySignature",
	}
	req, err := json.Marshal(params)
	require.NoError(t, err)
	res := signOffline(t, req)

	server := newHardeningServer(t, time.Second, "sign", &handlers.SignMethod{})
	server.services = types.NewTestServiceGraphFrom(server.services, func(services *types.ServiceContainer) {
		services.Capabilities.SigningEnabled = true
	})
	params["signature_target"] = "CounterpartySignature\x00tail"
	body, err := json.Marshal(map[string]any{"method": "sign", "params": []any{params}})
	require.NoError(t, err)
	reply := postTransportRegressionRequest(t, server, string(body))
	require.Equal(t, res["tx_blob"], decodeEnvelope(t, reply.Body.Bytes())["tx_blob"])

	resTx := res["tx_json"].(map[string]any)
	// Top-level primary signature is untouched.
	assert.Equal(t, primaryPubKey, resTx["SigningPubKey"])
	assert.Equal(t, primaryTx["TxnSignature"], resTx["TxnSignature"])

	// The nested object carries the counterparty's key + signature.
	cpObj, ok := resTx["CounterpartySignature"].(map[string]any)
	require.True(t, ok, "response tx_json missing CounterpartySignature: %v", resTx)
	assert.NotEmpty(t, cpObj["SigningPubKey"])
	assert.NotEmpty(t, cpObj["TxnSignature"])
	assert.NotEqual(t, primaryPubKey, cpObj["SigningPubKey"], "counterparty key must differ from primary")

	// Reconstruct the transaction and verify both signatures.
	blob := res["tx_blob"].(string)
	txBytes, err := hex.DecodeString(blob)
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(txBytes)
	require.NoError(t, err)
	require.True(t, parsed.GetCommon().HasField("Memos"))
	require.Empty(t, parsed.GetCommon().Memos)

	require.NoError(t, sign.VerifySignature(parsed, false), "top-level signature must verify")
	cp := parsed.GetCommon().CounterpartySignature
	require.NotNil(t, cp)
	require.NoError(t, sign.VerifyCounterpartySignature(parsed, cp, false), "counterparty signature must verify")
}

func TestSignSponsorSignatureTarget(t *testing.T) {
	primary := signOffline(t, json.RawMessage(`{
		"tx_json":{"TransactionType":"AccountSet","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Sequence":1,"Fee":"10","Sponsor":"rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f","SponsorFlags":1},
		"secret":"masterpassphrase","offline":true
	}`))
	txJSON := primary["tx_json"].(map[string]any)
	delete(txJSON, "hash")
	params, err := json.Marshal(map[string]any{
		"tx_json": txJSON, "signature_target": "SponsorSignature", "secret": "0", "offline": true,
	})
	require.NoError(t, err)
	response := signOffline(t, params)
	blob, err := hex.DecodeString(response["tx_blob"].(string))
	require.NoError(t, err)
	transaction, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	sponsor := transaction.GetCommon().SponsorSignature
	require.NotNil(t, sponsor)
	require.NoError(t, sign.VerifySponsorSignature(transaction, sponsor, false))
	require.NoError(t, sign.VerifySignature(transaction, false))
}

func TestSign_SignatureTarget_Invalid(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := signingEnabledContext(&types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1})
	for _, tc := range []struct{ target, message string }{
		{"Account", "Account"},
		{"Account\x00suffix", "Account"},
		{"NotAValidField", ""},
		{"Invalid", ""},
		{"ObjectEndMarker", ""},
		{"ArrayEndMarker", ""},
		{"taker_gets_funded", ""},
		{"taker_pays_funded", ""},
	} {
		t.Run(tc.target, func(t *testing.T) {
			params, err := json.Marshal(map[string]string{"passphrase": "masterpassphrase", "key_type": "secp256k1", "signature_target": tc.target})
			require.NoError(t, err)
			_, rpcErr := handler.Handle(ctx, params)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, tc.message, rpcErr.ResponseFields()["error_message"])
		})
	}
}

func TestSign_SignatureTarget_RequiresTopLevelSigningPubKey(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1
		},
		"passphrase": "counterparty phrase",
		"key_type": "secp256k1",
		"offline": true,
		"signature_target": "CounterpartySignature"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "SigningPubKey")
}

func TestSign_SignatureTarget_DisallowedForTransaction(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": ""
		},
		"passphrase": "counterparty phrase",
		"key_type": "secp256k1",
		"offline": true,
		"signature_target": "CounterpartySignature"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "disallowed location")
}

func TestSignFor_SignatureTarget(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}

	primary := signOffline(t, json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rHSXa2gvfegaC7767QZGFZjebqkWKMCkTf",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1
		},
		"passphrase": "primary signer phrase",
		"key_type": "secp256k1",
		"offline": true
	}`))
	primaryTx := primary["tx_json"].(map[string]any)
	primaryPubKey := primaryTx["SigningPubKey"]
	require.NotEmpty(t, primaryPubKey)
	delete(primaryTx, "hash")
	delete(primaryTx, "DeliverMax")

	request := map[string]any{
		"account":          "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json":          primaryTx,
		"passphrase":       "masterpassphrase",
		"key_type":         "secp256k1",
		"signature_target": "CounterpartySignature",
	}
	for _, targetKey := range []any{"", primaryPubKey} {
		primaryTx["CounterpartySignature"] = map[string]any{"SigningPubKey": targetKey}
		params, err := json.Marshal(request)
		require.NoError(t, err)
		result, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
		require.Nil(t, rpcErr)
		response := result.(map[string]any)
		fields := response["tx_json"].(map[string]any)
		require.Equal(t, primaryPubKey, fields["SigningPubKey"])
		target := fields["CounterpartySignature"].(map[string]any)
		require.NotContains(t, target, "SigningPubKey")
		require.Len(t, target["Signers"], 1)

		raw, err := hex.DecodeString(response["tx_blob"].(string))
		require.NoError(t, err)
		parsed, err := txcore.ParseFromBinary(raw)
		require.NoError(t, err)
		counterparty := parsed.GetCommon().CounterpartySignature
		require.NotNil(t, counterparty)
		require.False(t, counterparty.HasField("SigningPubKey"))
		require.Len(t, counterparty.Signers, 1)
	}
	delete(primaryTx, "CounterpartySignature")
	delete(primaryTx, "TxnSignature")

	params, err := json.Marshal(request)
	require.NoError(t, err)
	result, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	require.Equal(t, "Invalid signature.", rpcErr.Message)
	ctx.Services = newSubmitTestServices(newMockLedgerServiceSubmit())
	result, rpcErr = handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	require.Equal(t, "Invalid signature.", rpcErr.Message)
}

func TestSignFor_SignatureTarget_DisallowedForTransaction(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	params := json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "disallowed location")
}

func TestSignFor_SignatureTarget_Invalid(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	params := json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "Memo"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "Memo")
}

func TestSignatureTarget_ExplicitEmptyRejected(t *testing.T) {
	t.Run("sign", func(t *testing.T) {
		handler := &handlers.SignMethod{}
		ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
		_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
			"tx_json": {
				"TransactionType": "LoanSet",
				"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
				"PrincipalRequested": "1",
				"Fee": "10",
				"Sequence": 1
			},
			"passphrase": "masterpassphrase",
			"key_type": "secp256k1",
			"offline": true,
			"signature_target": ""
		}`))
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Empty(t, rpcErr.Message)
	})

	t.Run("sign_for", func(t *testing.T) {
		handler := &handlers.SignForMethod{}
		ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
		_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
			"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"tx_json": {
				"TransactionType": "Payment",
				"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"Amount": "1",
				"Fee": "10",
				"Sequence": 1
			},
			"passphrase": "masterpassphrase",
			"key_type": "secp256k1",
			"signature_target": ""
		}`))
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Empty(t, rpcErr.Message)
	})
}

func TestSignatureTargetCredentialPrecedenceAndJsonCppCoercion(t *testing.T) {
	baseTx := `"tx_json":{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":"1","Fee":"10","Sequence":1,"SigningPubKey":""}`

	t.Run("sign missing secret precedes boolean target parsing", func(t *testing.T) {
		params := json.RawMessage(`{"signature_target":true,` + baseTx + `}`)
		_, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(&types.RpcContext{
			Context: context.Background(), ApiVersion: types.ApiVersion1,
		}), params)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Missing field 'secret'.", rpcErr.Message)
	})

	t.Run("case variant leaves signature_target absent", func(t *testing.T) {
		params := json.RawMessage(`{"SIGNATURE_TARGET":true,"passphrase":"masterpassphrase","key_type":"secp256k1","offline":true}`)
		_, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(&types.RpcContext{
			Context: context.Background(), ApiVersion: types.ApiVersion1,
		}), params)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Missing field 'tx_json'.", rpcErr.Message)
	})

	t.Run("sign coerces boolean target before SField lookup", func(t *testing.T) {
		params := json.RawMessage(`{"signature_target":true,"passphrase":"masterpassphrase","key_type":"secp256k1","offline":true,` + baseTx + `}`)
		_, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(&types.RpcContext{
			Context: context.Background(), ApiVersion: types.ApiVersion1,
		}), params)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Empty(t, rpcErr.Message)
	})

	for _, target := range []string{"[]", "{}"} {
		t.Run("sign non-string target reports internal error ("+target+")", func(t *testing.T) {
			params := json.RawMessage(`{"signature_target":` + target + `,"passphrase":"masterpassphrase","key_type":"secp256k1","offline":true,` + baseTx + `}`)
			_, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(&types.RpcContext{
				Context: context.Background(), ApiVersion: types.ApiVersion1,
			}), params)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
			assert.Equal(t, "Internal error.", rpcErr.Message)
			assert.NotContains(t, rpcErr.Extra, "deprecated")
		})
	}

	t.Run("sign_for checks transaction object before target and credentials", func(t *testing.T) {
		params := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","signature_target":true,"tx_json":[]}`)
		_, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(&types.RpcContext{
			Context: context.Background(), ApiVersion: types.ApiVersion1,
		}), params)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Invalid field 'tx_json', not object.", rpcErr.Message)
	})

	t.Run("sign_for missing secret precedes boolean target parsing", func(t *testing.T) {
		params := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","signature_target":true,` + baseTx + `}`)
		_, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(&types.RpcContext{
			Context: context.Background(), ApiVersion: types.ApiVersion1,
		}), params)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Missing field 'secret'.", rpcErr.Message)
	})
}

func TestSignForSigningPubKeyConversion(t *testing.T) {
	for _, test := range []struct {
		value   string
		message string
	}{
		{`null`, "Missing field 'secret'."},
		{`"\u0000suffix"`, "Missing field 'secret'."},
		{`true`, "When multi-signing 'tx_json.SigningPubKey' must be empty."},
		{`[]`, "Internal error."},
		{`{}`, "Internal error."},
	} {
		t.Run(test.value, func(t *testing.T) {
			params := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","tx_json":{"Sequence":1,"SigningPubKey":` + test.value + `}}`)
			_, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(&types.RpcContext{
				Context: context.Background(), ApiVersion: types.ApiVersion1,
			}), params)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.message, rpcErr.Message)
		})
	}
}

func TestSignFor_TargetSignatureChecksOnlyTargetTxnSignature(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": "03EE83BB432547885C219634A1BC407A9DB0474145D69737D09CCDC63E1DEE7FE3",
			"TxnSignature": "AA"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	// A top-level signature belongs to the primary signer and does not conflict
	// with a signature targeted at the counterparty object. The deliberately
	// malformed value still fails the later transaction-signature validation.
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
}

func TestSignFor_TxnSignatureDoesNotMaskMissingAccount(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "LoanSet",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": "03EE83BB432547885C219634A1BC407A9DB0474145D69737D09CCDC63E1DEE7FE3",
			"TxnSignature": "AA"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_MISSING, rpcErr.Code)
	assert.Equal(t, "Missing field 'tx_json.Account'.", rpcErr.Message)
}

func TestSignFor_TxnSignatureDoesNotMaskMissingSequence(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"SigningPubKey": "03EE83BB432547885C219634A1BC407A9DB0474145D69737D09CCDC63E1DEE7FE3",
			"TxnSignature": "AA"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Missing field 'tx_json.Sequence'.", rpcErr.Message)
}

func TestSignFor_MissingSequencePrecedesLaterValidation(t *testing.T) {
	tests := []struct {
		name   string
		extra  string
		fields string
	}{
		{
			name:   "invalid signature target",
			extra:  `,"passphrase":"masterpassphrase","key_type":"secp256k1","signature_target":"Memo"`,
			fields: `"Account":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"`,
		},
		{
			name:   "missing credentials",
			extra:  `,"signature_target":"CounterpartySignature"`,
			fields: `"Account":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"`,
		},
		{
			name:  "missing transaction account",
			extra: `,"passphrase":"masterpassphrase","key_type":"secp256k1","signature_target":"CounterpartySignature"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fields := test.fields
			if fields != "" {
				fields += ","
			}
			params := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","tx_json":{` +
				fields + `"TransactionType":"LoanSet","LoanBrokerID":"` +
				`0000000000000000000000000000000000000000000000000000000000000000",` +
				`"PrincipalRequested":"1","Fee":"10"}` + test.extra + `}`)
			handler := &handlers.SignForMethod{}
			ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
			_, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Missing field 'tx_json.Sequence'.", rpcErr.Message)
		})
	}
}

func TestSignFor_TxnSignatureDoesNotMaskNonEmptySigningPubKey(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Amount": "1",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": "03EE83BB432547885C219634A1BC407A9DB0474145D69737D09CCDC63E1DEE7FE3",
			"TxnSignature": "AA"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "When multi-signing 'tx_json.SigningPubKey' must be empty.", rpcErr.Message)
}

func TestSignFor_TopLevelTxnSignatureDoesNotMaskTargetValidation(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Amount": "1",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": "",
			"TxnSignature": "AA"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
}

func TestSignFor_MissingFeePrecedesTxnSignature(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Amount": "1",
			"Sequence": 1,
			"SigningPubKey": "",
			"TxnSignature": "AA"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Missing field 'tx_json.Fee'.", rpcErr.Message)
}

func TestSignFor_PreConflictFieldOrder(t *testing.T) {
	tests := []struct {
		name         string
		txJSON       map[string]any
		expectedCode int
		expectedMsg  string
	}{
		{
			name: "transaction type precedes account",
			txJSON: map[string]any{
				"Fee": "10", "Sequence": 1, "SigningPubKey": "", "TxnSignature": "AA",
			},
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
			expectedMsg:  "Missing field 'tx_json.TransactionType'.",
		},
		{
			name: "malformed account precedes fee",
			txJSON: map[string]any{
				"TransactionType": "LoanSet", "Account": "not-an-account",
				"Sequence": 1, "SigningPubKey": "", "TxnSignature": "AA",
			},
			expectedCode: rpcerrors.RpcSRC_ACT_MALFORMED,
			expectedMsg:  "Invalid field 'tx_json.Account'.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rpcErr := callTargetSignFor(t, test.txJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.expectedCode, rpcErr.Code)
			assert.Equal(t, test.expectedMsg, rpcErr.Message)
		})
	}
}

func TestSignFor_TargetTxnSignatureDoesNotMaskFullTransactionParsing(t *testing.T) {
	tests := []struct {
		name   string
		txJSON map[string]any
	}{
		{
			name: "codec-invalid fee",
			txJSON: map[string]any{
				"TransactionType":    "LoanSet",
				"Account":            "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				"LoanBrokerID":       "0000000000000000000000000000000000000000000000000000000000000000",
				"PrincipalRequested": "1",
				"Fee":                "not-a-fee",
				"Sequence":           1,
				"SigningPubKey":      "",
				"TxnSignature":       "AA",
			},
		},
		{
			name: "codec-invalid non-payment field",
			txJSON: map[string]any{
				"TransactionType":    "LoanSet",
				"Account":            "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				"LoanBrokerID":       "not-a-hash",
				"PrincipalRequested": "1",
				"Fee":                "10",
				"Sequence":           1,
				"SigningPubKey":      "",
				"TxnSignature":       "AA",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rpcErr := callTargetSignFor(t, test.txJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		})
	}
}

func TestSignFor_PaymentFieldsPrecedeTxnSignature(t *testing.T) {
	base := map[string]any{
		"TransactionType": "Payment",
		"Account":         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
		"TxnSignature":    "AA",
	}
	tests := []struct {
		name        string
		fields      map[string]any
		expectedMsg string
	}{
		{name: "missing amount", fields: map[string]any{
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		}, expectedMsg: "Missing field 'tx_json.Amount'."},
		{name: "invalid amount precedes destination", fields: map[string]any{
			"Amount": "not-an-amount",
		}, expectedMsg: "Invalid field 'tx_json.Amount'."},
		{name: "missing destination", fields: map[string]any{
			"Amount": "1",
		}, expectedMsg: "Missing field 'tx_json.Destination'."},
		{name: "invalid destination", fields: map[string]any{
			"Amount": "1", "Destination": "not-an-account",
		}, expectedMsg: "Invalid field 'tx_json.Destination'."},
		{name: "differing deliver max", fields: map[string]any{
			"Amount": "1", "DeliverMax": "2",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		}, expectedMsg: "Cannot specify differing 'Amount' and 'DeliverMax'"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			txJSON := make(map[string]any, len(base)+len(test.fields))
			for key, value := range base {
				txJSON[key] = value
			}
			for key, value := range test.fields {
				txJSON[key] = value
			}
			rpcErr := callTargetSignFor(t, txJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, test.expectedMsg, rpcErr.Message)
		})
	}
}

func TestSign_SignatureTargetChecksOnlyTargetSigners(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"Signers": []
		},
		"passphrase": "counterparty phrase",
		"key_type": "secp256k1",
		"offline": true,
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
}

func TestSign_SignersDoesNotMaskInvalidAccount(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "not-an-account",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": []
		},
		"passphrase": "counterparty phrase",
		"key_type": "secp256k1",
		"offline": true,
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_MALFORMED, rpcErr.Code)
	assert.Equal(t, "Invalid field 'tx_json.Account'.", rpcErr.Message)
}

func TestSignFor_SortsSignersByAccountIDBytes(t *testing.T) {
	const signerAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	otherAccount := accountWithOppositeStringOrder(t, signerAccount)
	txJSON := map[string]any{
		"TransactionType": "Payment",
		"Account":         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Destination":     signerAccount,
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
	}
	mock := newMockLedgerServiceSubmit()
	mock.standalone = false
	mock.accountInfo = &types.AccountInfo{Account: otherAccount, RegularKey: signerAccount}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1, Services: newSubmitTestServices(mock)}
	firstResult, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(ctx), signingRulesRequest(t, map[string]any{
		"account": otherAccount, "tx_json": txJSON, "passphrase": "masterpassphrase", "key_type": "secp256k1",
	}))
	require.Nil(t, rpcErr)
	txJSON = firstResult.(map[string]any)["tx_json"].(map[string]any)
	delete(txJSON, "hash")
	delete(txJSON, "DeliverMax")

	result, rpcErr := callSignFor(t, txJSON, signerAccount)
	require.Nil(t, rpcErr)
	signers := result["tx_json"].(map[string]any)["Signers"].([]map[string]any)
	require.Len(t, signers, 2)
	first := signers[0]["Signer"].(map[string]any)["Account"].(string)
	second := signers[1]["Signer"].(map[string]any)["Account"].(string)
	_, firstID, err := addresscodec.DecodeClassicAddressToAccountID(first)
	require.NoError(t, err)
	_, secondID, err := addresscodec.DecodeClassicAddressToAccountID(second)
	require.NoError(t, err)
	assert.Less(t, bytes.Compare(firstID, secondID), 0)
}

func TestSignFor_RejectsDuplicateExistingSigners(t *testing.T) {
	const signerAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	duplicate := accountWithOppositeStringOrder(t, signerAccount)
	txJSON := map[string]any{
		"TransactionType": "Payment",
		"Account":         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Destination":     signerAccount,
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
		"Signers": []any{
			testSignerWrapper(duplicate),
			testSignerWrapper(duplicate),
		},
	}

	_, rpcErr := callSignFor(t, txJSON, signerAccount)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "Duplicate Signers:Signer:Account entries")
}

func TestSignFor_RejectsFeePayerSigner(t *testing.T) {
	const signerAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	txJSON := map[string]any{
		"TransactionType": "Payment",
		"Account":         signerAccount,
		"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
	}

	_, rpcErr := callSignFor(t, txJSON, signerAccount)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "A Signer may not be the transaction's Account")
}

func TestSignFor_DuplicateSignerPrecedesSelfSigner(t *testing.T) {
	const signerAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	txJSON := map[string]any{
		"TransactionType": "Payment",
		"Account":         signerAccount,
		"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
		"Signers":         []any{testSignerWrapper(signerAccount)},
	}

	_, rpcErr := callSignFor(t, txJSON, signerAccount)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t,
		"Duplicate Signers:Signer:Account entries ("+signerAccount+") are not allowed.",
		rpcErr.Message)
}

func callSignFor(t *testing.T, txJSON map[string]any, account string) (map[string]any, *rpcerrors.RpcError) {
	t.Helper()
	params, err := json.Marshal(map[string]any{
		"account":    account,
		"tx_json":    txJSON,
		"passphrase": "masterpassphrase",
		"key_type":   "secp256k1",
	})
	require.NoError(t, err)
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	result, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return result.(map[string]any), nil
}

func callTargetSignFor(t *testing.T, txJSON map[string]any) *rpcerrors.RpcError {
	t.Helper()
	params, err := json.Marshal(map[string]any{
		"account":          "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json":          txJSON,
		"passphrase":       "masterpassphrase",
		"key_type":         "secp256k1",
		"signature_target": "CounterpartySignature",
	})
	require.NoError(t, err)
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
	return rpcErr
}

func testSignerWrapper(account string) map[string]any {
	return map[string]any{
		"Signer": map[string]any{
			"Account":       account,
			"SigningPubKey": "03EE83BB432547885C219634A1BC407A9DB0474145D69737D09CCDC63E1DEE7FE3",
			"TxnSignature":  "AA",
		},
	}
}

func accountWithOppositeStringOrder(t *testing.T, reference string) string {
	t.Helper()
	_, referenceID, err := addresscodec.DecodeClassicAddressToAccountID(reference)
	require.NoError(t, err)
	for first := 0; first <= 255; first++ {
		for second := 0; second <= 255; second++ {
			candidateID := make([]byte, 20)
			candidateID[0] = byte(first)
			candidateID[1] = byte(second)
			candidateID[19] = 0x42
			candidate, encodeErr := addresscodec.EncodeAccountIDToClassicAddress(candidateID)
			require.NoError(t, encodeErr)
			if bytes.Equal(candidateID, referenceID) {
				continue
			}
			if (bytes.Compare(candidateID, referenceID) < 0) != (candidate < reference) {
				return candidate
			}
		}
	}
	t.Fatal("failed to find AccountID whose byte and base58 orders differ")
	return ""
}

// sign_for with a signature_target rejects a TxnSignature in the target object.
// Reference: rippled TransactionSign.cpp:587-595 (sigJson is the target).
func TestSignForRejectsTargetTxnSignature(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"SigningPubKey": "03EE83BB432547885C219634A1BC407A9DB0474145D69737D09CCDC63E1DEE7FE3",
			"CounterpartySignature": {"TxnSignature": "AA"}
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcALREADY_SINGLE_SIG, rpcErr.Code)
}

// sign with a signature_target rejects Signers in the target object.
// Reference: rippled TransactionSign.cpp:587-601 (sigJson is the target).
func TestSignRejectsTargetSigners(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	_, rpcErr := handler.Handle(signingEnabledContext(ctx), json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1,
			"CounterpartySignature": {"Signers": []}
		},
		"passphrase": "counterparty phrase",
		"key_type": "secp256k1",
		"offline": true,
		"signature_target": "CounterpartySignature"
	}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcALREADY_MULTISIG, rpcErr.Code)
}

func signedLoanSetForTarget(t *testing.T) map[string]any {
	t.Helper()
	primary := signOffline(t, json.RawMessage(`{
		"tx_json": {
			"TransactionType": "LoanSet",
			"Account": "rHSXa2gvfegaC7767QZGFZjebqkWKMCkTf",
			"LoanBrokerID": "0000000000000000000000000000000000000000000000000000000000000000",
			"PrincipalRequested": "1",
			"Fee": "10",
			"Sequence": 1
		},
		"passphrase": "primary signer phrase",
		"key_type": "secp256k1",
		"offline": true
	}`))
	txJSON := primary["tx_json"].(map[string]any)
	delete(txJSON, "hash")
	return txJSON
}

// A single-signed transaction gets a multi-signed counterparty signature from
// sign_for. The top-level TxnSignature is kept, the target has no
// SigningPubKey, and the target signature verifies from the blob.
// Reference: rippled TransactionSign.cpp:587-595 and 678-680.
func TestSignForTargetIgnoresTopLevelTxnSignature(t *testing.T) {
	txJSON := signedLoanSetForTarget(t)
	require.NotEmpty(t, txJSON["TxnSignature"])
	params, err := json.Marshal(map[string]any{
		"account":          "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json":          txJSON,
		"passphrase":       "masterpassphrase",
		"key_type":         "secp256k1",
		"signature_target": "CounterpartySignature",
	})
	require.NoError(t, err)
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	result, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(ctx), params)
	require.Nil(t, rpcErr)
	resTx := result.(map[string]any)["tx_json"].(map[string]any)
	assert.Equal(t, txJSON["TxnSignature"], resTx["TxnSignature"])
	counterparty, ok := resTx["CounterpartySignature"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, counterparty, "SigningPubKey")
	assert.NotContains(t, counterparty, "TxnSignature")
	signers, ok := counterparty["Signers"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, signers, 1)

	blob, err := hex.DecodeString(result.(map[string]any)["tx_blob"].(string))
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	cp := parsed.GetCommon().CounterpartySignature
	require.NotNil(t, cp)
	assert.False(t, cp.HasField("SigningPubKey"))
	require.NoError(t, sign.VerifyCounterpartySignature(parsed, cp, false))
}

// A multi-signed transaction gets a single-signed counterparty signature from
// sign. The top-level Signers are kept and the target is signed.
// Reference: rippled TransactionSign.cpp:587-601.
func TestSignTargetIgnoresTopLevelSigners(t *testing.T) {
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	unsigned := signedLoanSetForTarget(t)
	delete(unsigned, "TxnSignature")
	unsigned["SigningPubKey"] = ""
	forParams, err := json.Marshal(map[string]any{
		"account":    "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json":    unsigned,
		"passphrase": "masterpassphrase",
		"key_type":   "secp256k1",
	})
	require.NoError(t, err)
	multi, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(ctx), forParams)
	require.Nil(t, rpcErr)
	txJSON := multi.(map[string]any)["tx_json"].(map[string]any)
	delete(txJSON, "hash")
	require.NotEmpty(t, txJSON["Signers"])
	params, err := json.Marshal(map[string]any{
		"tx_json":          txJSON,
		"passphrase":       "counterparty phrase",
		"key_type":         "secp256k1",
		"offline":          true,
		"signature_target": "CounterpartySignature",
	})
	require.NoError(t, err)
	result, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(ctx), params)
	require.Nil(t, rpcErr)
	resTx := result.(map[string]any)["tx_json"].(map[string]any)
	assert.Equal(t, txJSON["Signers"], resTx["Signers"])
	counterparty, ok := resTx["CounterpartySignature"].(map[string]any)
	require.True(t, ok)
	assert.NotEmpty(t, counterparty["SigningPubKey"])
	assert.NotEmpty(t, counterparty["TxnSignature"])

	blob, err := hex.DecodeString(result.(map[string]any)["tx_blob"].(string))
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	cp := parsed.GetCommon().CounterpartySignature
	require.NotNil(t, cp)
	require.NoError(t, sign.VerifyCounterpartySignature(parsed, cp, false))
}

// sign_for with a signature_target always removes the target's SigningPubKey,
// even when the caller supplied an empty one.
// Reference: rippled TransactionSign.cpp:678-680 (makeFieldAbsent).
func TestSignForTargetDropsCallerEmptySigningPubKey(t *testing.T) {
	txJSON := signedLoanSetForTarget(t)
	txJSON["CounterpartySignature"] = map[string]any{"SigningPubKey": ""}
	params, err := json.Marshal(map[string]any{
		"account":          "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json":          txJSON,
		"passphrase":       "masterpassphrase",
		"key_type":         "secp256k1",
		"signature_target": "CounterpartySignature",
	})
	require.NoError(t, err)
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}
	result, rpcErr := (&handlers.SignForMethod{}).Handle(signingEnabledContext(ctx), params)
	require.Nil(t, rpcErr)
	counterparty := result.(map[string]any)["tx_json"].(map[string]any)["CounterpartySignature"].(map[string]any)
	assert.NotContains(t, counterparty, "SigningPubKey")
	blob, err := hex.DecodeString(result.(map[string]any)["tx_blob"].(string))
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	assert.False(t, parsed.GetCommon().CounterpartySignature.HasField("SigningPubKey"))
}
