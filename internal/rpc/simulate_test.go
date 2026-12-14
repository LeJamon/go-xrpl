package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/amendment"
	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	binarycodectypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/testutil/metatest"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txall "github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// The simulate handler parses the concrete transaction type before applying
// its STTx structural template. Register all types so tests use the same
// concrete parsing path as production.
func init() {
	txall.RegisterAll()
}

// mockLedgerServiceSimulate extends mockLedgerService with simulate-specific behavior.
type mockLedgerServiceSimulate struct {
	*mockLedgerService
	simulateResult       *types.SubmitResult
	simulateError        error
	autofillSeq          uint32
	autofillFeeErr       error
	autofillSeqErr       error
	currentNetworkFee    uint64
	lastSeqHasTicket     bool
	lastFeeTransaction   tx.Transaction
	feeAutofillCallCount int
	seqAutofillCallCount int
	transactionRules     *amendment.Rules
}

func newMockLedgerServiceSimulate() *mockLedgerServiceSimulate {
	return &mockLedgerServiceSimulate{
		mockLedgerService: newMockLedgerService(),
		simulateResult: &types.SubmitResult{
			EngineResult:        "tesSUCCESS",
			EngineResultCode:    0,
			EngineResultMessage: "The simulated transaction would have been applied.",
			Applied:             false,
			CurrentLedger:       3,
		},
		autofillSeq:       1,
		currentNetworkFee: 10,
		transactionRules:  amendment.EmptyRules(),
	}
}

func (m *mockLedgerServiceSimulate) TransactionRules() *amendment.Rules {
	return m.transactionRules
}

func (m *mockLedgerServiceSimulate) SimulateTransaction(_ tx.Transaction) (*types.SubmitResult, error) {
	if m.simulateError != nil {
		return nil, m.simulateError
	}
	return m.simulateResult, nil
}

func (m *mockLedgerServiceSimulate) GetAutofillFee(transaction tx.Transaction, unlimited bool, mult, div int) (uint64, error) {
	m.feeAutofillCallCount++
	m.lastFeeTransaction = transaction
	if m.autofillFeeErr != nil {
		return 0, m.autofillFeeErr
	}
	return m.currentNetworkFee, nil
}

func (m *mockLedgerServiceSimulate) GetAutofillSequence(account string, hasTicketSequence bool) (uint32, error) {
	m.seqAutofillCallCount++
	m.lastSeqHasTicket = hasTicketSequence
	// Mirror the real service's address validation so handler tests that
	// expect SrcActMalformed on a bad Account still receive ErrAccountMalformed
	// from the service path, not a canned success.
	if _, _, decodeErr := addresscodec.DecodeClassicAddressToAccountID(account); decodeErr != nil {
		return 0, fmt.Errorf("%w: %v", svcerr.ErrAccountMalformed, decodeErr)
	}
	if m.autofillSeqErr != nil {
		return 0, m.autofillSeqErr
	}
	if hasTicketSequence {
		return 0, nil
	}
	return m.autofillSeq, nil
}

func newSimulateTestServices(mock *mockLedgerServiceSimulate) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{
		Ledger: mock,
	})
}

// validAccountAddress is a well-known XRPL genesis account used in tests.
const validAccountAddress = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func TestSimulateMethod_ParamErrors(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	services := newSimulateTestServices(mock)

	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	tests := []struct {
		name         string
		params       any
		expectedMsg  string
		expectedCode int
	}{
		{
			name:         "No params — neither tx_blob nor tx_json",
			params:       map[string]any{},
			expectedMsg:  "Neither `tx_blob` nor `tx_json` included.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Both tx_blob and tx_json",
			params: map[string]any{
				"tx_blob": "1200",
				"tx_json": map[string]any{},
			},
			expectedMsg:  "Can only include one of `tx_blob` and `tx_json`.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "binary is not a boolean",
			params: map[string]any{
				"tx_blob": "1200",
				"binary":  "100",
			},
			expectedMsg:  "Invalid field 'binary'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "binary is an integer",
			params: map[string]any{
				"tx_blob": "1200",
				"binary":  1,
			},
			expectedMsg:  "Invalid field 'binary'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "secret field included",
			params: map[string]any{
				"secret": "doesnt_matter",
				"tx_json": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         validAccountAddress,
				},
			},
			expectedMsg:  "Invalid field 'secret'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "seed field included",
			params: map[string]any{
				"seed": "doesnt_matter",
				"tx_json": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         validAccountAddress,
				},
			},
			expectedMsg:  "Invalid field 'seed'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "seed_hex field included",
			params: map[string]any{
				"seed_hex": "doesnt_matter",
				"tx_json": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         validAccountAddress,
				},
			},
			expectedMsg:  "Invalid field 'seed_hex'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "passphrase field included",
			params: map[string]any{
				"passphrase": "doesnt_matter",
				"tx_json": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         validAccountAddress,
				},
			},
			expectedMsg:  "Invalid field 'passphrase'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Empty tx_json — missing TransactionType",
			params: map[string]any{
				"tx_json": map[string]any{},
			},
			expectedMsg:  "Missing field 'tx.TransactionType'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Missing Account field",
			params: map[string]any{
				"tx_json": map[string]any{
					"TransactionType": "Payment",
				},
			},
			expectedMsg:  "Missing field 'tx.Account'.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Bad Account address",
			params: map[string]any{
				"tx_json": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         "badAccount",
				},
			},
			expectedMsg:  "Invalid field 'tx.Account'.",
			expectedCode: rpcerrors.RpcSRC_ACT_MALFORMED,
		},
		{
			name: "tx_json is not an object (string)",
			params: map[string]any{
				"tx_json": "not_an_object",
			},
			expectedMsg:  "Invalid field 'tx_json', not object.",
			expectedCode: rpcerrors.RpcINVALID_PARAMS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr, "Expected an error but got nil")
			assert.Equal(t, tc.expectedCode, rpcErr.Code, "Error code mismatch")
			assert.Equal(t, tc.expectedMsg, rpcErr.Message, "Error message mismatch")
		})
	}
}

func TestSimulateMethod_TxnSignature(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	services := newSimulateTestServices(mock)

	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	t.Run("Signed transaction — non-empty TxnSignature", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"TxnSignature":    "1200ABCD",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTX_SIGNED, rpcErr.Code)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString)
		assert.Equal(t, "Transaction should not be signed.", rpcErr.Message)
	})

	t.Run("Present non-string TxnSignature is signed", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"TxnSignature":    true,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTX_SIGNED, rpcErr.Code)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString)
	})

	t.Run("Empty TxnSignature — allowed", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"TxnSignature":    "",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, rpcErr, "Empty TxnSignature should be allowed")
		assert.NotNil(t, result)
	})

	t.Run("Missing TxnSignature — autofilled to empty", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, rpcErr, "Missing TxnSignature should be autofilled")
		require.NotNil(t, result)

		resp, ok := result.(map[string]any)
		require.True(t, ok)
		txJSON, ok := resp["tx_json"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "", txJSON["TxnSignature"], "TxnSignature should be autofilled to empty string")
		assert.Equal(t, "", txJSON["SigningPubKey"], "SigningPubKey should be autofilled to empty string")
	})
}

func TestSimulateMethod_SignedMultisig(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	services := newSimulateTestServices(mock)

	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	t.Run("Signed multisig transaction — non-empty signer TxnSignature", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers": []any{
					map[string]any{
						"Signer": map[string]any{
							"Account":       validAccountAddress,
							"SigningPubKey": validAccountAddress,
							"TxnSignature":  "1200ABCD",
						},
					},
				},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTX_SIGNED, rpcErr.Code)
		assert.Equal(t, "Transaction should not be signed.", rpcErr.Message)
	})

	t.Run("Present non-string signer TxnSignature is signed", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers": []any{
					map[string]any{
						"Signer": map[string]any{
							"Account":      validAccountAddress,
							"TxnSignature": 1,
						},
					},
				},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTX_SIGNED, rpcErr.Code)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString)
	})

	t.Run("Invalid Signers field — not an array", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers":         "1",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'tx.Signers'.", rpcErr.Message)
	})

	t.Run("Null Signers field — not an array", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers":         nil,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'tx.Signers'.", rpcErr.Message)
	})

	t.Run("Invalid Signers entry — not an object", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers":         []any{"1"},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'tx.Signers[0]'.", rpcErr.Message)
	})

	t.Run("Signers autofill — missing SigningPubKey and TxnSignature", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers": []any{
					map[string]any{
						"Signer": map[string]any{
							"Account": validAccountAddress,
						},
					},
				},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, rpcErr, "Valid signers without TxnSignature should pass")
		require.NotNil(t, result)

		resp, ok := result.(map[string]any)
		require.True(t, ok)
		txJSON, ok := resp["tx_json"].(map[string]any)
		require.True(t, ok)

		signers, ok := txJSON["Signers"].([]any)
		require.True(t, ok)
		require.Len(t, signers, 1)

		entry, ok := signers[0].(map[string]any)
		require.True(t, ok)
		signer, ok := entry["Signer"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "", signer["SigningPubKey"], "Signer SigningPubKey should be autofilled")
		assert.Equal(t, "", signer["TxnSignature"], "Signer TxnSignature should be autofilled")
	})

	t.Run("Non-object SponsorSignature is rejected", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType":  "AccountSet",
				"Account":          validAccountAddress,
				"SponsorSignature": "",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'SponsorSignature', not object.", rpcErr.Message)
	})

	t.Run("SponsorSignature Signers errors use nested field path", func(t *testing.T) {
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType":  "AccountSet",
				"Account":          validAccountAddress,
				"SponsorSignature": map[string]any{"Signers": nil},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'tx.SponsorSignature.Signers'.", rpcErr.Message)
	})

	t.Run("SponsorSignature autofill populates nested signing fields", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.serverInfo = types.LedgerServerInfo{NetworkID: 1025}
		sponsorCtx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleUser,
			ApiVersion: types.ApiVersion2,
			Services:   newSimulateTestServices(mock),
		}
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": uint16(tx.TypeAccountSet),
				"Account":         validAccountAddress,
				"Sponsor":         validAccountAddress,
				"SponsorFlags":    1,
				"SponsorSignature": map[string]any{
					"Signers": []any{
						map[string]any{
							"Signer": map[string]any{"Account": validAccountAddress},
						},
					},
				},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(sponsorCtx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, mock.lastFeeTransaction)
		assert.Equal(t, tx.TypeAccountSet, mock.lastFeeTransaction.TxType())
		feeProbe := mock.lastFeeTransaction.GetCommon()
		assert.Equal(t, uint32(1), feeProbe.GetSequence())
		require.NotNil(t, feeProbe.NetworkID)
		assert.Equal(t, uint32(1025), *feeProbe.NetworkID)
		assert.Equal(t, "0", feeProbe.Fee)
		assert.True(t, feeProbe.HasField("SigningPubKey"))
		assert.True(t, feeProbe.HasField("TxnSignature"))
		require.NotNil(t, feeProbe.SponsorSignature)
		assert.False(t, feeProbe.SponsorSignature.HasField("SigningPubKey"),
			"SponsorSignature with Signers must not be autofilled with SigningPubKey")
		assert.True(t, feeProbe.SponsorSignature.HasField("TxnSignature"))
		require.Len(t, feeProbe.SponsorSignature.Signers, 1)
		assert.Equal(t, validAccountAddress, feeProbe.SponsorSignature.Signers[0].Signer.Account)
		response := result.(map[string]any)
		txJSON := response["tx_json"].(map[string]any)
		sponsor, ok := txJSON["SponsorSignature"].(map[string]any)
		require.True(t, ok)
		assert.NotContains(t, sponsor, "SigningPubKey",
			"SponsorSignature with Signers must not be autofilled with SigningPubKey")
		assert.Equal(t, "", sponsor["TxnSignature"])
		signers, ok := sponsor["Signers"].([]any)
		require.True(t, ok)
		require.Len(t, signers, 1)
		signer := signers[0].(map[string]any)["Signer"].(map[string]any)
		assert.Equal(t, "", signer["SigningPubKey"])
		assert.Equal(t, "", signer["TxnSignature"])
	})
}

func TestSimulateMethod_BatchRejection(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	services := newSimulateTestServices(mock)

	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "Batch",
			"Account":         validAccountAddress,
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	_, rpcErr := method.Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "invalidTransaction", rpcErr.ErrorString)
	assert.NotEmpty(t, rpcErr.ErrorException)

	batch := func(transactionType any) map[string]any {
		inner := func(sequence int) map[string]any {
			return map[string]any{
				"RawTransaction": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         validAccountAddress,
					"Fee":             "10",
					"Sequence":        sequence,
					"SigningPubKey":   "",
				},
			}
		}
		return map[string]any{
			"TransactionType": transactionType,
			"Account":         validAccountAddress,
			"Fee":             "10",
			"Sequence":        1,
			"SigningPubKey":   "",
			"Flags":           0x00080000,
			"RawTransactions": []any{inner(1), inner(2)},
		}
	}
	for _, transactionType := range []any{"Batch", 71} {
		t.Run(fmt.Sprint(transactionType), func(t *testing.T) {
			params := map[string]any{"tx_json": batch(transactionType)}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)
			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcNOT_IMPL, rpcErr.Code)
			assert.Equal(t, "notImpl", rpcErr.ErrorString)
			assert.Equal(t, "Not implemented.", rpcErr.Message)
		})
	}
}

func TestSimulateMethod_InnerBatchFlagRejected(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}

	txJSON := map[string]any{
		"TransactionType": "AccountSet",
		"Account":         validAccountAddress,
		"Flags":           0x40000000,
	}
	txBlob, err := binarycodec.Encode(txJSON)
	require.NoError(t, err)

	for name, params := range map[string]map[string]any{
		"tx_json": {"tx_json": txJSON},
		"tx_blob": {"tx_blob": txBlob},
	} {
		t.Run(name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "invalidParams", rpcErr.ErrorString)
			assert.Equal(t, "tfInnerBatchTxn flag is not allowed on top-level transactions.", rpcErr.Message)
		})
	}
}

// rippled 3.5.0-rc1 (#8568) lets only admins simulate a transaction carrying
// Bytecode or Gas, since simulate cannot charge for running WASM.
func TestSimulateMethod_WasmFieldsRequireAdmin(t *testing.T) {
	escrowCreate := func() map[string]any {
		return map[string]any{
			"TransactionType": "EscrowCreate",
			"Account":         validAccountAddress,
			"Destination":     validAccountAddress,
			"Amount":          "1000000",
			"CancelAfter":     1_000_000_000,
		}
	}
	escrowFinish := func() map[string]any {
		return map[string]any{
			"TransactionType": "EscrowFinish",
			"Account":         validAccountAddress,
			"Owner":           validAccountAddress,
			"OfferSequence":   1,
		}
	}
	withField := func(build func() map[string]any, field string, value any) func() map[string]any {
		return func() map[string]any {
			tx := build()
			tx[field] = value
			return tx
		}
	}
	wasmTxs := map[string]func() map[string]any{
		"bytecode":         withField(escrowCreate, "Bytecode", "0061736D01000000"),
		"invalid_bytecode": withField(escrowCreate, "Bytecode", "DEADBEEF"),
		"gas":              withField(escrowFinish, "Gas", 10_000),
	}
	simulate := func(role types.Role, txJSON map[string]any) *rpcerrors.RpcError {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       role,
			ApiVersion: types.ApiVersion2,
			Services:   newSimulateTestServices(newMockLedgerServiceSimulate()),
		}
		paramsJSON, err := json.Marshal(map[string]any{"tx_json": txJSON})
		require.NoError(t, err)
		_, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
		return rpcErr
	}

	for name, txJSON := range wasmTxs {
		t.Run(name, func(t *testing.T) {
			for _, role := range []types.Role{types.RoleGuest, types.RoleUser, types.RoleIdentified, types.RoleProxy} {
				rpcErr := simulate(role, txJSON())
				require.NotNil(t, rpcErr)
				assert.Equal(t, rpcerrors.RpcNO_PERMISSION, rpcErr.Code)
				assert.Equal(t, "noPermission", rpcErr.ErrorString)
				assert.Equal(t, "WASM transactions are only supported in admin mode.", rpcErr.Message)
			}
			assert.Nil(t, simulate(types.RoleAdmin, txJSON()))
		})
	}

	// Without these fields, simulate runs as usual.
	assert.Nil(t, simulate(types.RoleUser, escrowCreate()))
	assert.Nil(t, simulate(types.RoleUser, escrowFinish()))
}

func TestSimulateMethod_SuccessfulSimulation(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	services := newSimulateTestServices(mock)

	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "AccountSet",
			"Account":         validAccountAddress,
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	assert.Nil(t, rpcErr, "Expected no error for valid simulation")
	require.NotNil(t, result)

	resp, ok := result.(map[string]any)
	require.True(t, ok)

	assert.Equal(t, "tesSUCCESS", resp["engine_result"])
	assert.Equal(t, 0, resp["engine_result_code"])
	assert.Equal(t, "The simulated transaction would have been applied.", resp["engine_result_message"])
	assert.Equal(t, false, resp["applied"])
	assert.Equal(t, uint32(3), resp["ledger_index"])

	// Verify tx_json is returned with autofilled fields
	txJSON, ok := resp["tx_json"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "AccountSet", txJSON["TransactionType"])
	assert.Equal(t, validAccountAddress, txJSON["Account"])
	assert.Equal(t, "", txJSON["SigningPubKey"])
	assert.Equal(t, "", txJSON["TxnSignature"])
}

func TestSimulatePreservesParsedZeroPathElement(t *testing.T) {
	ctx := &types.RpcContext{
		Context: context.Background(), ApiVersion: types.ApiVersion1,
		Services: newSimulateTestServices(newMockLedgerServiceSimulate()),
	}
	fields := map[string]any{
		"TransactionType": "Payment", "Account": validAccountAddress, "Sequence": 1, "Fee": "10",
		"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "Amount": "100",
		"InvoiceID": strings.Repeat("ab", 32),
		"SendMax": map[string]any{
			"value": "1", "issuer": validAccountAddress, "currency": "0000000000000000000000004555520000000000",
		},
		"Paths": []any{[]any{
			map[string]any{"account": "0"},
			map[string]any{"mpt_issuance_id": strings.Repeat("ab", 24)},
			map[string]any{"currency": "0000000000000000000000005553440000000000"},
		}},
	}
	params, err := json.Marshal(map[string]any{"tx_json": fields})
	require.NoError(t, err)
	response, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, params)
	require.Nil(t, rpcErr)
	txJSON := response.(map[string]any)["tx_json"].(map[string]any)
	assert.Equal(t, strings.Repeat("AB", 32), txJSON["InvoiceID"])
	assert.Equal(t, "EUR", txJSON["SendMax"].(map[string]any)["currency"])
	paths, err := json.Marshal(txJSON["Paths"])
	require.NoError(t, err)
	assert.JSONEq(t, `[[{"type":0},{"type":64,"mpt_issuance_id":"`+strings.Repeat("AB", 24)+`"},{"type":16,"currency":"USD"}]]`, string(paths))
}

func TestSimulateMethodCanonicalBlobAndHashProjection(t *testing.T) {
	baseTx := map[string]any{
		"TransactionType": "AccountSet",
		"Account":         validAccountAddress,
		"Fee":             "10",
		"Sequence":        1,
		"SigningPubKey":   "",
		"TxnSignature":    "",
	}
	blob, err := binarycodec.Encode(baseTx)
	require.NoError(t, err)

	for _, test := range []struct {
		name   string
		api    int
		binary bool
		params map[string]any
	}{
		{
			name:   "binary blob",
			api:    types.ApiVersion2,
			binary: true,
			params: map[string]any{"tx_blob": strings.ToLower(blob), "binary": true},
		},
		{
			name:   "json v1",
			api:    types.ApiVersion1,
			params: map[string]any{"tx_json": baseTx},
		},
		{
			name:   "json v2",
			api:    types.ApiVersion2,
			params: map[string]any{"tx_json": baseTx},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mock := newMockLedgerServiceSimulate()
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleUser,
				ApiVersion: test.api,
				Services:   newSimulateTestServices(mock),
			}
			paramsJSON, err := json.Marshal(test.params)
			require.NoError(t, err)

			result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			response, ok := result.(map[string]any)
			require.True(t, ok)

			assert.NotContains(t, response, "hash")

			if test.binary {
				canonicalBlob, ok := response["tx_blob"].(string)
				require.True(t, ok)
				decoded, err := hex.DecodeString(canonicalBlob)
				require.NoError(t, err)
				assert.NotEmpty(t, decoded)
				return
			}

			txJSON, ok := response["tx_json"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "AccountSet", txJSON["TransactionType"])
			assert.Equal(t, "", txJSON["SigningPubKey"])
			assert.Equal(t, "", txJSON["TxnSignature"])
			assert.Equal(t, handlers.CalculateTxHash(blob), txJSON["hash"])
		})
	}
}

func TestSimulateMethodReparsesReservedCurrencyDisplayText(t *testing.T) {
	const noCurrency = "0000000000000000000000000000000000000001"

	baseTx := map[string]any{
		"TransactionType": "Payment",
		"Account":         validAccountAddress,
		"Destination":     validAccountAddress,
		"Amount": map[string]any{
			"currency": noCurrency,
			"issuer":   validAccountAddress,
			"value":    "1",
		},
		"Paths": []any{
			[]any{
				map[string]any{
					"currency": noCurrency,
					"issuer":   validAccountAddress,
				},
			},
		},
		"Fee":           "10",
		"Sequence":      uint32(1),
		"SigningPubKey": "",
		"TxnSignature":  "",
	}
	blob, err := binarycodec.Encode(baseTx)
	require.NoError(t, err)

	mock := newMockLedgerServiceSimulate()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}
	paramsJSON, err := json.Marshal(map[string]any{
		"tx_blob": strings.ToLower(blob),
		"binary":  true,
	})
	require.NoError(t, err)

	checkAmountError := func(params json.RawMessage) {
		t.Helper()
		result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, params)
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Field 'tx_json.Amount' has invalid data.", rpcErr.Message)
	}
	checkAmountError(paramsJSON)

	textualCurrency, err := binarycodec.Decode(blob)
	require.NoError(t, err)
	paramsJSON, err = json.Marshal(map[string]any{"tx_json": textualCurrency})
	require.NoError(t, err)
	checkAmountError(paramsJSON)
}

func TestSimulateMethodBinaryRejectsInvalidPathElement(t *testing.T) {
	const zeroIssuerMPT = "000000010000000000000000000000000000000000000000"
	const mismatchedIssuerMPT = "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8"

	for _, test := range []struct {
		name    string
		step    map[string]any
		message string
	}{
		{
			name:    "zero-only path element",
			step:    map[string]any{"account": "rrrrrrrrrrrrrrrrrrrrrhoLvTp"},
			message: "Field 'tx_json.Paths[0][0]' has invalid data.",
		},
		{
			name:    "zero embedded issuer",
			step:    map[string]any{"mpt_issuance_id": zeroIssuerMPT},
			message: "Field 'tx_json.Paths[0][0].account' has invalid data.",
		},
		{
			name: "explicit issuer mismatch",
			step: map[string]any{
				"mpt_issuance_id": mismatchedIssuerMPT,
				"issuer":          "r4bbzCamAis69rNoRdSaMSmPb1kDUHXcAL",
			},
			message: "Field 'tx_json.Paths[0][0].issuer' has invalid data.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			baseTx := map[string]any{
				"TransactionType": "Payment",
				"Account":         validAccountAddress,
				"Destination":     validAccountAddress,
				"Amount":          "1",
				"Paths":           []any{[]any{test.step}},
				"Fee":             "10",
				"Sequence":        uint32(1),
				"SigningPubKey":   "",
				"TxnSignature":    "",
			}
			blob, err := binarycodec.Encode(baseTx)
			require.NoError(t, err)

			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleUser,
				ApiVersion: types.ApiVersion2,
				Services:   newSimulateTestServices(newMockLedgerServiceSimulate()),
			}
			paramsJSON, err := json.Marshal(map[string]any{"tx_blob": strings.ToLower(blob)})
			require.NoError(t, err)
			_, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, test.message, rpcErr.Message)
		})
	}
}

// A tx_blob is decoded as a generic STObject, which rejects a top-level
// end-of-object marker (STObject.cpp:229-235, Simulate.cpp:208-216).
func TestSimulateMethodBinaryRejectsTopLevelObjectEndMarker(t *testing.T) {
	blob, err := binarycodec.Encode(map[string]any{
		"TransactionType": "AccountSet",
		"Account":         validAccountAddress,
		"Fee":             "10",
		"Sequence":        uint32(1),
		"SigningPubKey":   "",
		"TxnSignature":    "",
	})
	require.NoError(t, err)

	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(newMockLedgerServiceSimulate()),
	}
	paramsJSON, err := json.Marshal(map[string]any{"tx_blob": blob + "E1"})
	require.NoError(t, err)

	result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Invalid field 'tx_blob'.", rpcErr.Message)
}

func TestSimulateUnknownNumericTransactionType(t *testing.T) {
	fields := map[string]any{
		"TransactionType": "AccountSet",
		"Account":         validAccountAddress,
		"Fee":             "10", "Sequence": 1,
	}
	blob, err := binarycodec.Encode(fields)
	require.NoError(t, err)
	body, ok := strings.CutPrefix(blob, "120003")
	require.True(t, ok)
	fields["TransactionType"] = 32767
	ctx := &types.RpcContext{
		Context: context.Background(), ApiVersion: types.ApiVersion2,
		Services: newSimulateTestServices(newMockLedgerServiceSimulate()),
	}
	for _, params := range []map[string]any{{"tx_blob": "127FFF" + body}, {"tx_json": fields}} {
		request, err := json.Marshal(params)
		require.NoError(t, err)
		_, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, request)
		require.NotNil(t, rpcErr)
		require.Equal(t, "invalidTransaction", rpcErr.ErrorString)
		require.Equal(t, "Invalid transaction type 32767", rpcErr.ErrorException)
	}
}

const simulateMPTIssuanceID = "000000010000000000000000000000000000000000000001"

func simulateMPTPaymentFields(value any, txnSignature string) map[string]any {
	return map[string]any{
		"TransactionType": "Payment",
		"Account":         validAccountAddress,
		"Destination":     validAccountAddress,
		"Amount": map[string]any{
			"value":           value,
			"mpt_issuance_id": simulateMPTIssuanceID,
		},
		"Fee":           "10",
		"Sequence":      uint32(1),
		"SigningPubKey": "",
		"TxnSignature":  txnSignature,
	}
}

func encodeSimulateMPTBlob(t *testing.T, value any, txnSignature string) string {
	t.Helper()
	blob, err := binarycodec.EncodeDecodedFields(simulateMPTPaymentFields(value, txnSignature))
	require.NoError(t, err)
	return strings.ToUpper(hex.EncodeToString(blob))
}

func TestSimulateMethod_MPTNegativeZeroCanonicalizesPublicProjection(t *testing.T) {
	negativeZeroBlob := encodeSimulateMPTBlob(t, binarycodectypes.RawMPTValue{Negative: true}, "")
	positiveZeroBlob := encodeSimulateMPTBlob(t, "0", "")

	decodedBlob, err := hex.DecodeString(negativeZeroBlob)
	require.NoError(t, err)
	decoded, err := binarycodec.DecodeBytesAllowOverCap(decodedBlob)
	require.NoError(t, err)
	amount, ok := decoded["Amount"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, binarycodectypes.RawMPTValue{Negative: true}, amount["value"])

	for _, binaryOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("binary=%t", binaryOutput), func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleUser,
				ApiVersion: types.ApiVersion2,
				Services:   newSimulateTestServices(newMockLedgerServiceSimulate()),
			}
			paramsJSON, err := json.Marshal(map[string]any{
				"tx_blob": strings.ToLower(negativeZeroBlob),
				"binary":  binaryOutput,
			})
			require.NoError(t, err)

			result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			response, ok := result.(map[string]any)
			require.True(t, ok)

			if binaryOutput {
				assert.Equal(t, positiveZeroBlob, response["tx_blob"])
				return
			}

			txJSON, ok := response["tx_json"].(map[string]any)
			require.True(t, ok)
			amount, ok := txJSON["Amount"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "0", amount["value"])
			assert.Equal(t, strings.ToUpper(simulateMPTIssuanceID), amount["mpt_issuance_id"])
		})
	}
}

func TestSimulateMethod_MPTOverCapAmountBlobReturnsInvalidParams(t *testing.T) {
	paramsJSON, err := json.Marshal(map[string]any{
		"tx_blob": encodeSimulateMPTBlob(t, binarycodectypes.RawMPTValue{Magnitude: 1 << 63}, ""),
	})
	require.NoError(t, err)

	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(newMockLedgerServiceSimulate()),
	}
	_, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Field 'tx_json.Amount' has invalid data.", rpcErr.Message)
}

func TestSimulateMethod_SignedMPTOverCapBlobWinsAutofill(t *testing.T) {
	paramsJSON, err := json.Marshal(map[string]any{
		"tx_blob": encodeSimulateMPTBlob(t, binarycodectypes.RawMPTValue{Magnitude: 1 << 63}, "ABCD"),
	})
	require.NoError(t, err)

	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(newMockLedgerServiceSimulate()),
	}
	_, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTX_SIGNED, rpcErr.Code)
	assert.Equal(t, "transactionSigned", rpcErr.ErrorString)
	assert.Equal(t, "Transaction should not be signed.", rpcErr.Message)
}

func TestSimulateMethod_MPTokensV2UsesCurrentRules(t *testing.T) {
	const (
		amountID  = "000000010000000000000000000000000000000000000001"
		sendMaxID = "000000020000000000000000000000000000000000000002"
	)

	mock := newMockLedgerServiceSimulate()
	mock.transactionRules = amendment.NewRulesBuilder().
		FromPreset(amendment.PresetAllSupported).
		Enable(amendment.FeatureMPTokensV1).
		Enable(amendment.FeatureMPTokensV2).
		Build()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}
	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "Payment",
			"Account":         validAccountAddress,
			"Destination":     "r4bbzCamAis69rNoRdSaMSmPb1kDUHXcAL",
			"Amount": map[string]any{
				"mpt_issuance_id": amountID,
				"value":           "10",
			},
			"SendMax": map[string]any{
				"mpt_issuance_id": sendMaxID,
				"value":           "20",
			},
			"Paths": []any{
				[]any{map[string]any{"mpt_issuance_id": amountID}},
			},
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
}

func TestSimulateMethod_TypeSpecificPreflightTERIsSimulationResult(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	mock.simulateResult = &types.SubmitResult{
		EngineResult:        "temBAD_AMOUNT",
		EngineResultCode:    -298,
		EngineResultMessage: "Malformed: Bad amount.",
		Applied:             false,
		CurrentLedger:       3,
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}
	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "Payment",
			"Account":         validAccountAddress,
			"Destination":     "r4bbzCamAis69rNoRdSaMSmPb1kDUHXcAL",
			"Amount":          "0",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	response := result.(map[string]any)
	assert.Equal(t, "temBAD_AMOUNT", response["engine_result"])
	assert.Equal(t, -298, response["engine_result_code"])
	assert.Equal(t, "Malformed: Bad amount.", response["engine_result_message"])
}

func TestSimulateMethod_SrcActMalformed(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	services := newSimulateTestServices(mock)

	method := &handlers.SimulateMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "AccountSet",
			"Account":         "badAccount",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	_, rpcErr := method.Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_MALFORMED, rpcErr.Code)
	assert.Equal(t, "srcActMalformed", rpcErr.ErrorString)
	assert.Equal(t, "Invalid field 'tx.Account'.", rpcErr.Message)
}

func TestSimulateMethod_SequenceFeeAutofill(t *testing.T) {
	method := &handlers.SimulateMethod{}

	makeCtx := func(mock *mockLedgerServiceSimulate) *types.RpcContext {
		return &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleUser,
			ApiVersion: types.ApiVersion2,
			Services:   newSimulateTestServices(mock),
		}
	}

	t.Run("Sequence and Fee autofilled from ledger service", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.autofillSeq = 42
		mock.currentNetworkFee = 15

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)
		txJSON := resp["tx_json"].(map[string]any)

		assert.Equal(t, uint32(42), txJSON["Sequence"])
		assert.Equal(t, "15", txJSON["Fee"])
		assert.Equal(t, 1, mock.feeAutofillCallCount, "GetAutofillFee invoked once")
		assert.Equal(t, 1, mock.seqAutofillCallCount, "GetAutofillSequence invoked once")
	})

	t.Run("Pre-set Sequence and Fee are preserved", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.autofillSeq = 99
		mock.currentNetworkFee = 99

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Sequence":        7,
				"Fee":             "12",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)
		txJSON := resp["tx_json"].(map[string]any)

		assert.EqualValues(t, 7, txJSON["Sequence"])
		assert.Equal(t, "12", txJSON["Fee"])
		assert.Equal(t, 0, mock.feeAutofillCallCount,
			"GetAutofillFee must not run when Fee is supplied")
		assert.Equal(t, 0, mock.seqAutofillCallCount,
			"GetAutofillSequence must not run when Sequence is supplied")
	})

	t.Run("Sequence supplied accepts a hex Account without a lookup", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.currentNetworkFee = 17

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         "B5F762798A53D543A014CAF8B297CFF8F2F937E8",
				"Sequence":        9,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)
		txJSON := resp["tx_json"].(map[string]any)

		assert.EqualValues(t, 9, txJSON["Sequence"], "caller-supplied Sequence preserved")
		assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", txJSON["Account"])
		assert.Equal(t, "17", txJSON["Fee"], "Fee still autofilled")
		assert.Equal(t, 1, mock.feeAutofillCallCount, "GetAutofillFee invoked once")
		assert.Equal(t, 0, mock.seqAutofillCallCount,
			"GetAutofillSequence must not run when Sequence is supplied")
	})

	t.Run("Sequence absent invokes GetAutofillSequence", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		assert.Equal(t, 1, mock.seqAutofillCallCount,
			"GetAutofillSequence must run when Sequence is absent")
		assert.False(t, mock.lastSeqHasTicket)
	})

	t.Run("TicketSequence writes Sequence=0 and propagates hasTicket", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.autofillSeq = 99

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"TicketSequence":  5,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)
		txJSON := resp["tx_json"].(map[string]any)

		assert.Equal(t, uint32(0), txJSON["Sequence"],
			"rippled Simulate.cpp:75,150-156 writes Sequence=0 when TicketSequence is set")
		assert.True(t, mock.lastSeqHasTicket, "hasTicketSequence must propagate to the service")
		assert.Equal(t, uint32(5), txJSON["TicketSequence"],
			"caller-supplied TicketSequence is normalized to uint32 for downstream consumers")
	})

	t.Run("Source account not found maps to srcActNotFound", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.autofillSeqErr = svcerr.ErrAccountNotFound

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcSRC_ACT_NOT_FOUND, rpcErr.Code)
		assert.Equal(t, "srcActNotFound", rpcErr.ErrorString,
			"rippled ErrorCodes.cpp:109 maps rpcSRC_ACT_NOT_FOUND to token 'srcActNotFound'")
		assert.Equal(t, "Source account not found.", rpcErr.Message)
	})

	t.Run("HighFeeError maps to rpcHIGH_FEE with rippled-format message", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.autofillFeeErr = &svcerr.HighFeeError{Fee: 5000, Limit: 100}

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "highFee", rpcErr.ErrorString)
		assert.Equal(t, "Fee of 5000 exceeds the requested tx limit of 100", rpcErr.Message,
			"rippled TransactionSign.cpp:870-873 emits the 'Fee of X exceeds…' message verbatim")
	})

	t.Run("HighFeeError via wrapped sentinel still errors.As-extracts", func(t *testing.T) {
		// Defence-in-depth: a service that wraps the typed error via fmt.Errorf
		// "%w" must still be recoverable by errors.As in the handler.
		mock := newMockLedgerServiceSimulate()
		mock.autofillFeeErr = fmt.Errorf("autofill: %w", &svcerr.HighFeeError{Fee: 5000, Limit: 100})

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "highFee", rpcErr.ErrorString)
		assert.Equal(t, "Fee of 5000 exceeds the requested tx limit of 100", rpcErr.Message)
	})

	t.Run("txSigned precedes highFee when both inputs conflict", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.autofillFeeErr = &svcerr.HighFeeError{Fee: 5000, Limit: 100}

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"TxnSignature":    "DEADBEEF",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString,
			"rippled autofillTx normalizes signatures before Fee (Simulate.cpp:137-179)")
		assert.Equal(t, 0, mock.feeAutofillCallCount,
			"GetAutofillFee must not run after the signed-check rejects")
		assert.Equal(t, 0, mock.seqAutofillCallCount,
			"GetAutofillSequence must not run after the signed-check rejects")
	})

	t.Run("txSigned precedes srcActNotFound (signed-check before Sequence autofill)", func(t *testing.T) {
		// rippled autofillTx runs the top-level TxnSignature signed-check at
		// Simulate.cpp:121-130, BEFORE the Sequence autofill at 150-156. So a
		// request with a non-empty TxnSignature and a missing source account
		// must surface rpcTX_SIGNED, not rpcSRC_ACT_NOT_FOUND.
		mock := newMockLedgerServiceSimulate()
		mock.autofillSeqErr = svcerr.ErrAccountNotFound

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"TxnSignature":    "DEADBEEF",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString,
			"signed-check fires before Sequence autofill — rippled Simulate.cpp:121-156")
		assert.Equal(t, 0, mock.seqAutofillCallCount,
			"GetAutofillSequence must not run once the signed-check has rejected")
	})

	t.Run("Signers signed-check precedes later signer's structural error", func(t *testing.T) {
		// rippled's autofillTx Signers loop interleaves structural and
		// signed-checks per-iteration (Simulate.cpp:87-118), so a signed
		// TxnSignature on signers[0] fires rpcTX_SIGNED before signers[2]'s
		// structural error is reached.
		mock := newMockLedgerServiceSimulate()

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
				"Signers": []any{
					map[string]any{
						"Signer": map[string]any{
							"Account":      validAccountAddress,
							"TxnSignature": "DEADBEEF",
						},
					},
					"not-an-object",
				},
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString,
			"signers[0] signed-check must fire before signers[1] structural error")
	})

	t.Run("txSigned precedes srcActMalformed (Account check deferred to Sequence step)", func(t *testing.T) {
		// rippled checks Account validity inside getAutofillSequence
		// (Simulate.cpp:46-75), AFTER the top-level TxnSignature signed-check
		// at 121-130. A bad Account combined with a non-empty TxnSignature
		// must therefore surface rpcTX_SIGNED, not rpcSRC_ACT_MALFORMED.
		mock := newMockLedgerServiceSimulate()

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         "badAccount",
				"TxnSignature":    "DEADBEEF",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "transactionSigned", rpcErr.ErrorString,
			"signed-check fires before Account format check — rippled Simulate.cpp:121-130 vs 46-75")
	})

	t.Run("Sequence supplied reports the serialized Account error", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         "badAccount",
				"Sequence":        7,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Field 'tx_json.Account' has invalid data.", rpcErr.Message)
		assert.Equal(t, 0, mock.seqAutofillCallCount,
			"GetAutofillSequence must be skipped when Sequence is supplied")
	})

	t.Run("unsupported wide JSON Sequence has bad type", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()

		// STParsedJSON only accepts JSON integer categories supported by JsonCpp.
		paramsJSON := []byte(`{"tx_json":{"TransactionType":"AccountSet","Account":"` +
			validAccountAddress + `","Sequence":8589934592}}`)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Field 'tx_json.Sequence' has bad type.", rpcErr.Message)
	})

	t.Run("fractional Sequence has bad type", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()

		paramsJSON := []byte(`{"tx_json":{"TransactionType":"AccountSet","Account":"` +
			validAccountAddress + `","Sequence":7.5}}`)

		_, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Field 'tx_json.Sequence' has bad type.", rpcErr.Message)
	})

	t.Run("Custom NetworkID > 1024 is autofilled", func(t *testing.T) {
		// rippled Simulate.cpp:158-163: NetworkID is autofilled only when
		// the server's NETWORK_ID exceeds 1024.
		mock := newMockLedgerServiceSimulate()
		mock.serverInfo = types.LedgerServerInfo{NetworkID: 1025}

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		txJSON := result.(map[string]any)["tx_json"].(map[string]any)
		assert.Equal(t, uint32(1025), txJSON["NetworkID"])
	})

	t.Run("Custom NetworkID > 1024 is autofilled for tx_blob", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.serverInfo = types.LedgerServerInfo{NetworkID: 1025}
		blob, err := binarycodec.Encode(map[string]any{
			"TransactionType": "AccountSet",
			"Account":         validAccountAddress,
			"Fee":             "10",
			"Sequence":        uint32(1),
			"SigningPubKey":   "",
			"TxnSignature":    "",
		})
		require.NoError(t, err)
		paramsJSON, err := json.Marshal(map[string]any{"tx_blob": blob})
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		txJSON := result.(map[string]any)["tx_json"].(map[string]any)
		assert.Equal(t, uint32(1025), txJSON["NetworkID"])
		assert.Equal(t, 0, mock.feeAutofillCallCount,
			"Fee supplied by the blob must not invoke fee autofill")
		assert.Equal(t, 0, mock.seqAutofillCallCount,
			"Sequence supplied by the blob must not invoke sequence autofill")
	})

	t.Run("NetworkID <= 1024 is not autofilled", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.serverInfo = types.LedgerServerInfo{NetworkID: 1024}

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		txJSON := result.(map[string]any)["tx_json"].(map[string]any)
		_, has := txJSON["NetworkID"]
		assert.False(t, has, "NetworkID must be absent when server NetworkID <= 1024")
	})

	t.Run("non-tesSUCCESS engine_result_message passes through unchanged", func(t *testing.T) {
		// rippled only overrides the message for tesSUCCESS
		// (Simulate.cpp:258-262); other TER messages from transResultInfo
		// must be returned verbatim.
		mock := newMockLedgerServiceSimulate()
		mock.simulateResult = &types.SubmitResult{
			EngineResult:        "temBAD_AMOUNT",
			EngineResultCode:    -298,
			EngineResultMessage: "Malformed: Bad amount.",
			Applied:             false,
			CurrentLedger:       3,
		}

		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(makeCtx(mock), paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)
		assert.Equal(t, "Malformed: Bad amount.", resp["engine_result_message"],
			"non-tesSUCCESS messages must not be clobbered by the success override")
	})
}

func TestSimulateMethod_MetaInResponse(t *testing.T) {
	method := &handlers.SimulateMethod{}

	t.Run("meta field present when binary=false", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		metaJSON := map[string]any{
			"AffectedNodes":     []any{},
			"TransactionIndex":  uint32(0),
			"TransactionResult": "tesSUCCESS",
		}
		mock.simulateResult = &types.SubmitResult{
			EngineResult:        "tesSUCCESS",
			EngineResultCode:    0,
			EngineResultMessage: "ignored",
			Applied:             false,
			CurrentLedger:       3,
			Metadata:            &types.SubmitMetadata{JSON: metaJSON, Blob: []byte{0xAB, 0xCD}},
		}

		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleUser,
			ApiVersion: types.ApiVersion2,
			Services:   newSimulateTestServices(mock),
		}
		params := map[string]any{
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)

		assert.Equal(t, metaJSON, resp["meta"])
		_, hasBlob := resp["meta_blob"]
		assert.False(t, hasBlob, "meta_blob must not appear when binary=false")
		assert.Equal(t, "The simulated transaction would have been applied.", resp["engine_result_message"])
	})

	t.Run("nil Metadata omits both meta and meta_blob", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.simulateResult = &types.SubmitResult{
			EngineResult:        "temBAD_AMOUNT",
			EngineResultCode:    -298,
			EngineResultMessage: "Malformed: Bad amount.",
			Applied:             false,
			CurrentLedger:       3,
			Metadata:            nil,
		}

		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleUser,
			ApiVersion: types.ApiVersion2,
			Services:   newSimulateTestServices(mock),
		}
		for _, binary := range []bool{false, true} {
			params := map[string]any{
				"binary": binary,
				"tx_json": map[string]any{
					"TransactionType": "AccountSet",
					"Account":         validAccountAddress,
				},
			}
			paramsJSON, _ := json.Marshal(params)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			resp := result.(map[string]any)

			_, hasMeta := resp["meta"]
			_, hasBlob := resp["meta_blob"]
			assert.False(t, hasMeta, "binary=%v: meta must be absent when Metadata is nil "+
				"(rippled Simulate.cpp:264 gates emit on result.metadata)", binary)
			assert.False(t, hasBlob, "binary=%v: meta_blob must be absent when Metadata is nil", binary)
		}
	})

	t.Run("meta_blob field present when binary=true", func(t *testing.T) {
		mock := newMockLedgerServiceSimulate()
		mock.simulateResult = &types.SubmitResult{
			EngineResult:        "tesSUCCESS",
			EngineResultCode:    0,
			EngineResultMessage: "ignored",
			Applied:             false,
			CurrentLedger:       3,
			Metadata:            &types.SubmitMetadata{Blob: []byte{0xDE, 0xAD, 0xBE, 0xEF}},
		}

		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleUser,
			ApiVersion: types.ApiVersion2,
			Services:   newSimulateTestServices(mock),
		}
		params := map[string]any{
			"binary": true,
			"tx_json": map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			},
		}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		resp := result.(map[string]any)

		assert.Equal(t, "DEADBEEF", resp["meta_blob"])
		_, hasMeta := resp["meta"]
		assert.False(t, hasMeta, "meta must not appear when binary=true")
	})
}

// TestSimulateMethod_RealMetadataShape exercises the wire shape produced by
// tx.Metadata.MarshalJSON when SubmitMetadata.JSON carries the real engine
// metadata struct (as the production LedgerServiceAdapter does), not a
// hand-rolled map. Mirrors the field-paths rippled validates in
// Simulate_test.cpp:527-549.
func TestSimulateMethod_RealMetadataShape(t *testing.T) {
	method := &handlers.SimulateMethod{}
	mock := newMockLedgerServiceSimulate()

	realMeta := &tx.Metadata{
		AffectedNodes: []tx.AffectedNode{
			metatest.Node(t, "ModifiedNode", "AccountRoot",
				"ABCDEF1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF1234567890",
				map[string]any{"FinalFields": map[string]any{"Domain": "123ABC"}}),
		},
		TransactionIndex:  0,
		TransactionResult: ter.TesSUCCESS,
	}
	mock.simulateResult = &types.SubmitResult{
		EngineResult:        "tesSUCCESS",
		EngineResultCode:    0,
		EngineResultMessage: "ignored",
		Applied:             false,
		CurrentLedger:       3,
		Metadata:            &types.SubmitMetadata{JSON: realMeta, Blob: []byte{0x00}},
	}

	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}
	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "AccountSet",
			"Account":         validAccountAddress,
		},
	}
	paramsJSON, _ := json.Marshal(params)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)

	wire, err := json.Marshal(result)
	require.NoError(t, err)
	var roundTrip map[string]any
	require.NoError(t, json.Unmarshal(wire, &roundTrip))

	meta, ok := roundTrip["meta"].(map[string]any)
	require.True(t, ok, "meta must be a JSON object on the wire")
	assert.Equal(t, "tesSUCCESS", meta["TransactionResult"])
	assert.EqualValues(t, 0, meta["TransactionIndex"])

	nodes, ok := meta["AffectedNodes"].([]any)
	require.True(t, ok)
	require.Len(t, nodes, 1)
	mod, ok := nodes[0].(map[string]any)["ModifiedNode"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "AccountRoot", mod["LedgerEntryType"])
	final, ok := mod["FinalFields"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "123ABC", final["Domain"])
}

// TestSimulateMethod_UnknownField mirrors rippled Simulate_test.cpp:372-384.
// An unknown top-level tx_json key must surface as
// `error_message: "Field 'tx_json.<key>' is unknown."`, produced by
// rippled's STParsedJSONObject (Simulate.cpp:328-330). The handler
// short-circuits before the engine runs, so the mock simulate result
// must never be observed.
func TestSimulateMethod_UnknownField(t *testing.T) {
	method := &handlers.SimulateMethod{}
	mock := newMockLedgerServiceSimulate()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}

	tests := []struct {
		name    string
		fields  map[string]any
		message string
	}{
		{
			name:    "top-level keys use JsonCpp lexical order",
			fields:  map[string]any{"zBogus": true, "aBogus": true},
			message: "Field 'tx_json.aBogus' is unknown.",
		},
		{
			name: "nested STObject",
			fields: map[string]any{
				"Signer": map[string]any{"Bogus": true},
			},
			message: "Field 'tx_json.Signer.Bogus' is unknown.",
		},
		{
			name: "nested STArray object",
			fields: map[string]any{
				"Signers": []any{
					map[string]any{
						"Signer": map[string]any{
							"Account": validAccountAddress,
							"Bogus":   true,
						},
					},
				},
			},
			message: "Error at 'tx_json.Signers.[0].Signer'. Field 'tx_json.Signers.[0].Signer.Bogus' is unknown.",
		},
		{
			name: "STArray entry has multiple keys",
			fields: map[string]any{
				"Memos": []any{
					map[string]any{
						"Memo":   map[string]any{},
						"Signer": map[string]any{},
					},
				},
			},
			message: "Field 'tx_json.Memos[0]' must be an object with a single key/object value.",
		},
		{
			name: "STArray wrapper value is not an object",
			fields: map[string]any{
				"Memos": []any{map[string]any{"Memo": "not-an-object"}},
			},
			message: "Field 'tx_json.Memos[0]' must be an object with a single key/object value.",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			txJSON := map[string]any{
				"TransactionType": "AccountSet",
				"Account":         validAccountAddress,
			}
			for name, value := range test.fields {
				txJSON[name] = value
			}
			paramsJSON, err := json.Marshal(map[string]any{"tx_json": txJSON})
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, test.message, rpcErr.Message)
		})
	}
}

// TestSimulateMethod_MissingRequiredField mirrors rippled
// TestSimulateMethod_MetaSyntheticFields verifies the rippled 3.0.0 synthetic
// metadata enrichment (Simulate.cpp:277-288): a simulated Payment's meta gains
// a delivered_amount derived from the transaction Amount when the engine did
// not record one. Mirrors Simulate_test.cpp testSuccessfulTransactionAdditionalMetadata.
func TestSimulateMethod_MetaSyntheticFields(t *testing.T) {
	method := &handlers.SimulateMethod{}
	mock := newMockLedgerServiceSimulate()
	mock.simulateResult = &types.SubmitResult{
		EngineResult:     "tesSUCCESS",
		EngineResultCode: 0,
		Applied:          false,
		CurrentLedger:    4_594_095,
		Metadata: &types.SubmitMetadata{
			JSON: map[string]any{
				"AffectedNodes":     []any{},
				"TransactionIndex":  uint32(0),
				"TransactionResult": "tesSUCCESS",
			},
			Blob: []byte{0xAB},
		},
	}

	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}
	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "Payment",
			"Account":         validAccountAddress,
			"Destination":     "r4bbzCamAis69rNoRdSaMSmPb1kDUHXcAL",
			"Amount":          "100",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	resp := result.(map[string]any)

	meta, ok := resp["meta"].(map[string]any)
	require.True(t, ok, "meta must be a JSON object")
	assert.Equal(t, "100", meta["delivered_amount"],
		"a Payment's simulated meta must carry delivered_amount")
}

func TestSimulateMethod_MetaSyntheticNFTFields(t *testing.T) {
	const tokenID = "000800001234567890ABCDEF1234567890ABCDEF1234567890ABCDEF00000001"

	metadata := map[string]any{
		"AffectedNodes": []any{map[string]any{"CreatedNode": map[string]any{
			"LedgerEntryType": "NFTokenPage",
			"NewFields": map[string]any{
				"NFTokens": []any{map[string]any{"NFToken": map[string]any{"NFTokenID": tokenID}}},
			},
		}}},
		"TransactionIndex":  uint32(0),
		"TransactionResult": "tesSUCCESS",
	}
	mock := newMockLedgerServiceSimulate()
	mock.simulateResult = &types.SubmitResult{
		EngineResult:     "tesSUCCESS",
		EngineResultCode: 0,
		Applied:          false,
		CurrentLedger:    4_594_095,
		Metadata:         &types.SubmitMetadata{JSON: metadata, Blob: []byte{0xAB}},
	}
	ctx := &types.RpcContext{
		Context:  context.Background(),
		Role:     types.RoleUser,
		Services: newSimulateTestServices(mock),
	}
	for _, apiVersion := range []int{types.ApiVersion2, types.ApiVersion3} {
		ctx.ApiVersion = apiVersion
		paramsJSON, err := json.Marshal(map[string]any{"tx_json": map[string]any{
			"TransactionType": "NFTokenMint",
			"Account":         validAccountAddress,
			"NFTokenTaxon":    0,
		}})
		require.NoError(t, err)

		result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		response := result.(map[string]any)
		meta := response["meta"].(map[string]any)
		assert.Equal(t, tokenID, meta["nftoken_id"])
	}

	ctx.ApiVersion = types.ApiVersion1
	paramsJSON, err := json.Marshal(map[string]any{
		"binary": true,
		"tx_json": map[string]any{
			"TransactionType": "NFTokenMint",
			"Account":         validAccountAddress,
			"NFTokenTaxon":    0,
		},
	})
	require.NoError(t, err)
	result, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	response := result.(map[string]any)
	assert.Contains(t, response, "meta_blob")
	assert.NotContains(t, response, "meta")
}

// Simulate_test.cpp:300-312. A Payment without Destination must surface
// as `error: "invalidTransaction"` + `error_exception: <reason>`, the
// envelope and exact exception rippled emits when STTx construction throws
// (Simulate.cpp:338-342).
func TestSimulateMethod_MissingRequiredField(t *testing.T) {
	method := &handlers.SimulateMethod{}
	mock := newMockLedgerServiceSimulate()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}

	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "Payment",
			"Account":         validAccountAddress,
			// Destination omitted intentionally
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	_, rpcErr := method.Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, "invalidTransaction", rpcErr.ErrorString,
		"rippled Simulate.cpp:340 hard-codes error=invalidTransaction")
	assert.Equal(t, "Field 'Destination' is required but missing.", rpcErr.ErrorException)
	assert.Empty(t, rpcErr.Message,
		"error_message must be empty when error_exception is populated — "+
			"matches rippled Simulate.cpp:338-342 where only error_exception is set")
}

func TestSimulateMethod_DisallowedTemplateField(t *testing.T) {
	mock := newMockLedgerServiceSimulate()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleUser,
		ApiVersion: types.ApiVersion2,
		Services:   newSimulateTestServices(mock),
	}
	params := map[string]any{
		"tx_json": map[string]any{
			"TransactionType": "AccountSet",
			"Account":         validAccountAddress,
			"Amount":          "1",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	_, rpcErr := (&handlers.SimulateMethod{}).Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, "invalidTransaction", rpcErr.ErrorString)
	assert.Equal(t, "Field 'Amount' found in disallowed location.", rpcErr.ErrorException)
	assert.Empty(t, rpcErr.Message)
}

func TestSimulateMethod_RequiredRole(t *testing.T) {
	method := &handlers.SimulateMethod{}
	assert.Equal(t, types.RoleGuest, method.RequiredRole())
}

func TestSimulateMethod_RequiredCondition(t *testing.T) {
	method := &handlers.SimulateMethod{}
	assert.Equal(t, types.NeedsCurrentLedger, method.RequiredCondition())
}

func TestSimulateMethod_SupportedApiVersions(t *testing.T) {
	method := &handlers.SimulateMethod{}
	versions := method.SupportedApiVersions()
	assert.Contains(t, versions, types.ApiVersion1)
	assert.Contains(t, versions, types.ApiVersion2)
	assert.Contains(t, versions, types.ApiVersion3)
}
