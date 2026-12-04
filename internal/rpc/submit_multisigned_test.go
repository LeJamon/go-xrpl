package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/crypto/ed25519"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validMultisignedTxJSON returns a minimal valid multi-signed tx_json for testing.
// Override individual fields to test specific validation failures.
func validMultisignedTxJSON(t *testing.T) map[string]any {
	t.Helper()
	fields := map[string]any{
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"TransactionType": "Payment",
		"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Amount":          "1000000",
		"Fee":             "12",
		"Sequence":        float64(1),
		"SigningPubKey":   "",
		"Signers": []any{
			map[string]any{
				"Signer": map[string]any{
					"Account":       "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
					"SigningPubKey": "0379F17CFA0FFD7518181594BE69FE9A10C2089E0FF0C4AE1DEF230657210000ED",
					"TxnSignature":  "3045022100DEADBEEF",
				},
			},
		},
	}
	signMultisignedTxJSON(t, fields)
	return fields
}

func signMultisignedTxJSON(t *testing.T, fields map[string]any) {
	t.Helper()
	privateKey, publicKey, err := ed25519.Algorithm{}.DeriveKeypair(bytes.Repeat([]byte{0x33}, 16), false)
	require.NoError(t, err)
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	transaction, err := tx.ParseJSON(raw)
	require.NoError(t, err)
	for _, wrapper := range fields["Signers"].([]any) {
		signer := wrapper.(map[string]any)["Signer"].(map[string]any)
		signature, err := sign.SignTransactionForMultiSign(transaction, signer["Account"].(string), privateKey)
		require.NoError(t, err)
		signer["SigningPubKey"] = publicKey
		signer["TxnSignature"] = signature
	}
}

func makeSubmitMultisignedParams(t *testing.T, txJSON map[string]any) json.RawMessage {
	t.Helper()
	request := map[string]any{
		"tx_json": txJSON,
	}
	b, err := json.Marshal(request)
	require.NoError(t, err)
	return b
}

// TestSubmitMultisigned_MissingSequence verifies that the handler returns
// rpcINVALID_PARAMS "Missing field 'tx_json.Sequence'." when Sequence is absent.
// Matches rippled: checkMultiSignFields -> missing_field_error("tx_json.Sequence")
func TestSubmitMultisigned_MissingSequence(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	delete(txJSON, "Sequence")

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Missing field 'tx_json.Sequence'.", rpcErr.Message)
}

// TestSubmitMultisigned_InvalidSequenceType verifies that a non-numeric Sequence is rejected.
func TestSubmitMultisigned_InvalidSequenceType(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Sequence"] = "not_a_number"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "tx_json.Sequence")
}

func TestSubmitMultisigned_FeeNotPresent(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	delete(txJSON, "Fee")

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Missing field 'tx_json.Fee'.", rpcErr.Message)
}

func TestSubmitMultisigned_FeeNumeric(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = 12

	result, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
	response := result.(map[string]any)
	assert.Equal(t, "12", response["tx_json"].(map[string]any)["Fee"])
}

// TestSubmitMultisigned_FeeZero verifies that Fee "0" is rejected.
// Matches rippled: "Invalid Fee field.  Fees must be greater than zero."
func TestSubmitMultisigned_FeeZero(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "0"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Invalid Fee field.  Fees must be greater than zero.", rpcErr.Message)
}

// TestSubmitMultisigned_FeeNegative verifies that a negative Fee is rejected.
func TestSubmitMultisigned_FeeNegative(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "-10"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Invalid Fee field.  Fees must be greater than zero.", rpcErr.Message)
}

// TestSubmitMultisigned_FeeNotNumericString verifies that a non-numeric Fee string is rejected.
func TestSubmitMultisigned_FeeNotNumericString(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "abc"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Field 'tx_json.Fee' has invalid data.", rpcErr.Message)
}

// TestSubmitMultisigned_TxnSignaturePresent verifies that a TxnSignature field on the
// outer tx_json is rejected.
// Matches rippled: rpcError(rpcSIGNING_MALFORMED) -> code 63, "signingMalformed"
func TestSubmitMultisigned_TxnSignaturePresent(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["TxnSignature"] = "DEADBEEF"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSIGNING_MALFORMED, rpcErr.Code)
	assert.Equal(t, "signingMalformed", rpcErr.ErrorString)
	assert.Equal(t, "Signing of transaction is malformed.", rpcErr.Message)
}

// TestSubmitMultisigned_SelfSigning verifies that a signer whose Account matches the
// transaction's Account is rejected.
// Matches rippled sortAndValidateSigners:
// "A Signer may not be the transaction's Account (<addr>)."
func TestSubmitMultisigned_SelfSigning(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txAccount := txJSON["Account"].(string)

	// Replace the signer's Account with the transaction source account.
	signers := txJSON["Signers"].([]any)
	signerWrapper := signers[0].(map[string]any)
	signer := signerWrapper["Signer"].(map[string]any)
	signer["Account"] = txAccount

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "A Signer may not be the transaction's Account")
	assert.Contains(t, rpcErr.Message, txAccount)
}

// TestSubmitMultisigned_DuplicateSigners verifies that duplicate signer accounts are rejected.
// Matches rippled sortAndValidateSigners:
// "Duplicate Signers:Signer:Account entries (<addr>) are not allowed."
func TestSubmitMultisigned_DuplicateSigners(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	dupAccount := "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	txJSON := validMultisignedTxJSON(t)
	txJSON["Signers"] = []any{
		map[string]any{
			"Signer": map[string]any{
				"Account":       dupAccount,
				"SigningPubKey": "0379F17CFA0FFD7518181594BE69FE9A10C2089E0FF0C4AE1DEF230657210000ED",
				"TxnSignature":  "3045022100DEADBEEF",
			},
		},
		map[string]any{
			"Signer": map[string]any{
				"Account":       dupAccount,
				"SigningPubKey": "0279F17CFA0FFD7518181594BE69FE9A10C2089E0FF0C4AE1DEF230657210000EE",
				"TxnSignature":  "3045022100BEEFDEAD",
			},
		},
	}

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "Duplicate Signers:Signer:Account entries")
	assert.Contains(t, rpcErr.Message, dupAccount)
}

// TestSubmitMultisigned_FeeValidPositive verifies that a valid positive Fee passes validation.
// This test proceeds past Fee validation and hits the binary encoding step.
func TestSubmitMultisigned_FeeValidPositive(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Fee"] = "10"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	// Should fail at encoding/submission, not at Fee validation.
	if rpcErr != nil {
		assert.NotContains(t, rpcErr.Message, "Fee")
	}
}

// TestSubmitMultisigned_ValidationOrder_SequenceBeforeTxnSignature verifies that
// Sequence is checked before TxnSignature.
func TestSubmitMultisigned_ValidationOrder_SequenceBeforeTxnSignature(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	// Both Sequence missing AND TxnSignature present -- Sequence error should come first.
	txJSON := validMultisignedTxJSON(t)
	delete(txJSON, "Sequence")
	txJSON["TxnSignature"] = "DEADBEEF"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, "Missing field 'tx_json.Sequence'.", rpcErr.Message)
}

// TestSubmitMultisigned_SrcActMalformed verifies that an unparseable source
// account is rejected with rpcSRC_ACT_MALFORMED.
// Matches rippled checkTxJsonFields: "Invalid field 'tx_json.Account'."
func TestSubmitMultisigned_SrcActMalformed(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Account"] = "not_an_address"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_MALFORMED, rpcErr.Code)
	assert.Equal(t, "srcActMalformed", rpcErr.ErrorString)
	assert.Equal(t, "Invalid field 'tx_json.Account'.", rpcErr.Message)
}

// TestSubmitMultisigned_SrcActNotFound verifies that a source account absent
// from the current ledger is rejected with rpcSRC_ACT_NOT_FOUND.
// Matches rippled transactionSubmitMultiSigned: the account SLE read
// (TransactionSign.cpp:1259-1270).
func TestSubmitMultisigned_SrcActNotFound(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	mock.accountInfoErr = svcerr.ErrAccountNotFound
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, validMultisignedTxJSON(t)))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_NOT_FOUND, rpcErr.Code)
	assert.Equal(t, "srcActNotFound", rpcErr.ErrorString)
	assert.Equal(t, "Source account not found.", rpcErr.Message)
}

// TestSubmitMultisigned_ValidationOrder_SrcActNotFoundBeforeTxnSignature
// verifies that the source-account existence check fires before the
// post-serialization TxnSignature check, matching rippled's order (the SLE
// read at TransactionSign.cpp:1259 precedes the serialized-field checks at
// 1325-1390).
func TestSubmitMultisigned_ValidationOrder_SrcActNotFoundBeforeTxnSignature(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	mock.accountInfoErr = svcerr.ErrAccountNotFound
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["TxnSignature"] = "DEADBEEF"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_NOT_FOUND, rpcErr.Code)
}

// TestSubmitMultisigned_HappyPath submits a well-formed multi-signed
// transaction against a ledger where the source account exists and asserts
// the engine response is surfaced. Signer-list / quorum validation is left
// to the engine (tefNOT_MULTI_SIGNING / tefBAD_QUORUM), so the RPC layer
// accepts the submission.
func TestSubmitMultisigned_HappyPath(t *testing.T) {
	for _, version := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
		t.Run("v"+strconv.Itoa(version), func(t *testing.T) {
			mock := newMockLedgerServiceSubmit()
			mock.submitResult.CurrentLedgerState = &types.SubmitLedgerState{
				ValidatedLedgerIndex: 2, OpenLedgerCost: 12,
				AccountSequenceNext: 7, AccountSequenceAvailable: 9,
			}
			ctx := &types.RpcContext{ApiVersion: version, Services: newSubmitTestServices(mock)}
			result, rpcErr := (&handlers.SubmitMultisignedMethod{}).Handle(
				ctx, makeSubmitMultisignedParams(t, validMultisignedTxJSON(t)),
			)
			require.Nil(t, rpcErr)
			require.Equal(t, 1, mock.submitCalls)
			wire, err := json.Marshal(result)
			require.NoError(t, err)
			var response map[string]any
			require.NoError(t, json.Unmarshal(wire, &response))
			assert.Equal(t, "tesSUCCESS", response["engine_result"])
			assert.Equal(t, float64(0), response["engine_result_code"])
			assert.Equal(t, mock.submitResult.EngineResultMessage, response["engine_result_message"])
			assert.Equal(t, mock.lastTxBlob, response["tx_blob"])
			responseTx, ok := response["tx_json"].(map[string]any)
			require.True(t, ok)
			hash := handlers.CalculateTxHash(mock.lastTxBlob)
			if version == types.ApiVersion1 {
				assert.Equal(t, hash, responseTx["hash"])
				assert.NotContains(t, response, "hash")
			} else {
				assert.Equal(t, hash, response["hash"])
				assert.NotContains(t, responseTx, "hash")
			}
			for _, field := range []string{
				"accepted", "applied", "broadcast", "kept", "queued",
				"account_sequence_next", "account_sequence_available", "open_ledger_cost", "validated_ledger_index",
			} {
				assert.NotContains(t, response, field)
			}
		})
	}
}

type failHardSubmitLedger struct {
	*mockLedgerServiceSubmit
	failHardCalls int
}

func (m *failHardSubmitLedger) SubmitTransactionFailHard(txJSON []byte, txBlobHex string) (*types.SubmitResult, error) {
	m.failHardCalls++
	m.lastTxBlob = txBlobHex
	return m.submitResult, nil
}

func TestSubmitMultisignedFailHardForwardsSuccessfulSubmission(t *testing.T) {
	mock := &failHardSubmitLedger{mockLedgerServiceSubmit: newMockLedgerServiceSubmit()}
	ctx := &types.RpcContext{
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}
	params, err := json.Marshal(map[string]any{
		"tx_json":   validMultisignedTxJSON(t),
		"fail_hard": true,
	})
	require.NoError(t, err)

	result, rpcErr := (&handlers.SubmitMultisignedMethod{}).Handle(ctx, params)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
	assert.Equal(t, 1, mock.failHardCalls)
	assert.Zero(t, mock.submitCalls)
	assert.NotEmpty(t, mock.lastTxBlob)
}

func TestSubmitMultisigned_SubmissionErrorUsesFixedMessage(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	mock.submitError = errors.New("backend submission detail")
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	txJSON := validMultisignedTxJSON(t)
	txJSON["Destination"] = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	signer := txJSON["Signers"].([]any)[0].(map[string]any)["Signer"].(map[string]any)
	signer["Account"] = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"

	result, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))

	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	assert.Equal(t, "internal", rpcErr.ErrorString)
	assert.Equal(t, "Exception occurred during transaction submission.", rpcErr.Message)
	assert.NotContains(t, rpcErr.Message, mock.submitError.Error())
}

// TestSubmitMultisigned_ValidationOrder_TxnSignatureBeforeFee verifies that
// TxnSignature is checked before Fee.
func TestSubmitMultisigned_ValidationOrder_TxnSignatureBeforeFee(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: services}

	// Both TxnSignature present AND Fee invalid -- TxnSignature error should come first.
	txJSON := validMultisignedTxJSON(t)
	txJSON["TxnSignature"] = "DEADBEEF"
	txJSON["Fee"] = "0"

	_, rpcErr := handler.Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSIGNING_MALFORMED, rpcErr.Code)
}

func TestMultisigningParsesNullSigningPubKey(t *testing.T) {
	txJSON := validMultisignedTxJSON(t)
	txJSON["SigningPubKey"] = nil
	ctx := signingEnabledContext(&types.RpcContext{
		ApiVersion: types.ApiVersion1,
		Services:   newSubmitTestServices(newMockLedgerServiceSubmit()),
	})
	_, submitErr := (&handlers.SubmitMultisignedMethod{}).Handle(ctx, makeSubmitMultisignedParams(t, txJSON))
	require.NotNil(t, submitErr)
	require.Equal(t, "Field 'tx_json.SigningPubKey' has bad type.", submitErr.Message)

	request, err := json.Marshal(map[string]any{
		"tx_json": txJSON, "account": validAccountAddress, "offline": true, "secret": "masterpassphrase",
	})
	require.NoError(t, err)
	_, signErr := (&handlers.SignForMethod{}).Handle(ctx, request)
	require.NotNil(t, signErr)
	require.Equal(t, submitErr.Message, signErr.Message)
}

func TestSubmitMultisignedSignatureTargetPresence(t *testing.T) {
	for _, target := range []any{"CounterpartySignature", "SponsorSignature", "", nil, true, 123, map[string]any{}} {
		targetJSON, err := json.Marshal(target)
		require.NoError(t, err)
		t.Run(string(targetJSON), func(t *testing.T) {
			txJSON := validMultisignedTxJSON(t)
			txJSON["SigningPubKey"] = "0379F17CFA0FFD7518181594BE69FE9A10C2089E0FF0C4AE1DEF230657210000ED"
			txJSON["TxnSignature"] = "00"
			request := map[string]any{"tx_json": txJSON}
			handler := &handlers.SubmitMultisignedMethod{}
			ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: newSubmitTestServices(newMockLedgerServiceSubmit())}
			check := func(want string) {
				t.Helper()
				params, err := json.Marshal(request)
				require.NoError(t, err)
				response, rpcErr := handler.Handle(ctx, params)
				require.Nil(t, response)
				require.NotNil(t, rpcErr)
				require.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
				require.Equal(t, want, rpcErr.Message)
			}
			check("When multi-signing 'tx_json.SigningPubKey' must be empty.")
			request["signature_target"] = target
			check("Invalid  SigningPubKey field.  Field must be empty when multi-signing.")
			delete(txJSON, "Fee")
			check("Missing field 'tx_json.Fee'.")
			delete(txJSON, "TransactionType")
			check("Missing field 'tx_json.TransactionType'.")
		})
	}
}

// rippled answers a non-object tx_json with objectFieldError(tx_json):
// "Invalid field 'tx_json', not object." (TransactionSign.cpp:358 for
// submit_multisigned, :1202 for sign_for). A null tx_json counts too.
func TestMultisignNonObjectTxJSON(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Role: types.RoleAdmin, Services: newSubmitTestServices(mock)}
	for _, txJSON := range []string{`"x"`, `null`, `5`, `[]`} {
		t.Run("submit_multisigned "+txJSON, func(t *testing.T) {
			_, rpcErr := (&handlers.SubmitMultisignedMethod{}).Handle(ctx, json.RawMessage(`{"tx_json":`+txJSON+`}`))
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Invalid field 'tx_json', not object.", rpcErr.Message)
		})
		t.Run("sign_for "+txJSON, func(t *testing.T) {
			_, rpcErr := (&handlers.SignForMethod{}).Handle(ctx, json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","secret":"snoPBrXtMeMyMHUVTgbuqAfg1SUTb","tx_json":`+txJSON+`}`))
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Invalid field 'tx_json', not object.", rpcErr.Message)
		})
	}
}

func TestMultisignRequestFieldLookup(t *testing.T) {
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Role: types.RoleAdmin, Services: newSubmitTestServices(newMockLedgerServiceSubmit())}
	for _, method := range []struct {
		name   string
		handle func(*types.RpcContext, json.RawMessage) (any, *rpcerrors.RpcError)
	}{
		{"sign_for", (&handlers.SignForMethod{}).Handle},
		{"submit_multisigned", (&handlers.SubmitMultisignedMethod{}).Handle},
	} {
		for _, tc := range []struct {
			name, fields, message string
		}{
			{"case variant only", `"TX_JSON":false`, "Missing field 'tx_json'."},
			{"exact member before variant", `"tx_json":null,"TX_JSON":{}`, "Invalid field 'tx_json', not object."},
			{"exact member after variant", `"TX_JSON":false,"tx_json":{}`, "Missing field 'tx_json.Sequence'."},
			{"optional fields", `"tx_json":false,"signature_target":{},"fail_hard":1`, "Invalid field 'tx_json', not object."},
		} {
			t.Run(method.name+"/"+tc.name, func(t *testing.T) {
				params := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",` + tc.fields + `}`)
				_, rpcErr := method.handle(ctx, params)
				require.NotNil(t, rpcErr)
				want := map[string]any{"error": "invalidParams", "error_code": rpcerrors.RpcINVALID_PARAMS, "error_message": tc.message}
				if method.name == "sign_for" {
					want["deprecated"] = "This command has been deprecated and will be removed in a future version of the server. Please migrate to a standalone signing tool."
				}
				require.Equal(t, want, rpcErr.ResponseFields())
			})
		}
	}
}

func TestSignForFieldConversionOrder(t *testing.T) {
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Role: types.RoleAdmin, Services: newSubmitTestServices(newMockLedgerServiceSubmit())}
	for _, tc := range []struct {
		name, fields, message string
		code                  int
		deprecated            bool
	}{
		{"missing account", `"ACCOUNT":"","tx_json":false`, "Missing field 'account'.", rpcerrors.RpcINVALID_PARAMS, true},
		{"null account", `"account":null,"tx_json":false`, "Invalid field 'account'.", rpcerrors.RpcSRC_ACT_MALFORMED, true},
		{"account conversion exception", `"account":[],"tx_json":false`, rpcerrors.RpcErrorInternal().Message, rpcerrors.RpcINTERNAL, false},
		{"target conversion exception", `"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","signature_target":{},"tx_json":{"Sequence":1}`, rpcerrors.RpcErrorInternal().Message, rpcerrors.RpcINTERNAL, false},
		{"unknown target field", `"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","signature_target":true,"tx_json":{"Sequence":1}`, "", rpcerrors.RpcINVALID_PARAMS, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := json.RawMessage(`{"secret":"masterpassphrase",` + tc.fields + `}`)
			_, rpcErr := (&handlers.SignForMethod{}).Handle(ctx, params)
			require.NotNil(t, rpcErr)
			fields := rpcErr.ResponseFields()
			require.Equal(t, tc.code, fields["error_code"])
			require.Equal(t, tc.message, fields["error_message"])
			_, deprecated := fields["deprecated"]
			require.Equal(t, tc.deprecated, deprecated)
		})
	}
}
