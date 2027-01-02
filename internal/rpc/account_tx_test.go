package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accountTxMock wraps mockLedgerService and overrides GetAccountTransactions
type accountTxMock struct {
	*mockLedgerService
	getAccountTransactionsFn             func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error)
	getAccountTransactionsWithDelegateFn func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool, delegate *types.AccountTxDelegateFilter) (*types.AccountTxResult, error)
	getLedgerBySequenceFn                func(uint32) (types.LedgerReader, error)
	getLedgerByHashFn                    func([32]byte) (types.LedgerReader, error)
}

func (m *accountTxMock) GetAccountTransactionsWithDelegate(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool, delegate *types.AccountTxDelegateFilter) (*types.AccountTxResult, error) {
	if m.getAccountTransactionsWithDelegateFn != nil {
		return m.getAccountTransactionsWithDelegateFn(ctx, account, ledgerMin, ledgerMax, limit, marker, forward, delegate)
	}
	return nil, errors.New("not implemented")
}

func newAccountTxMock() *accountTxMock {
	mock := newMockLedgerService()
	mock.serverInfo.HaveValidatedRange = true
	mock.serverInfo.ValidatedRangeMin = 1
	mock.serverInfo.ValidatedRangeMax = 2
	return &accountTxMock{mockLedgerService: mock}
}

func (m *accountTxMock) GetAccountTransactions(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
	if m.getAccountTransactionsFn != nil {
		return m.getAccountTransactionsFn(ctx, account, ledgerMin, ledgerMax, limit, marker, forward)
	}
	return nil, errors.New("not implemented")
}

func (m *accountTxMock) GetLedgerBySequence(seq uint32) (types.LedgerReader, error) {
	if m.getLedgerBySequenceFn != nil {
		return m.getLedgerBySequenceFn(seq)
	}
	return m.mockLedgerService.GetLedgerBySequence(seq)
}

func (m *accountTxMock) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	if m.getLedgerByHashFn != nil {
		return m.getLedgerByHashFn(hash)
	}
	return m.mockLedgerService.GetLedgerByHash(hash)
}

// newTestServicesAccountTx builds a *types.ServiceContainer wrapping the mock.
func newTestServicesAccountTx(mock *accountTxMock) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
}

func TestAccountTxMarkerConversionAndLoadCost(t *testing.T) {
	const prefix = `{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",`
	mock := newAccountTxMock()
	var calls int
	mock.getAccountTransactionsFn = func(_ context.Context, account string, _, _ int64, limit uint32, marker *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
		calls++
		require.Equal(t, &types.AccountTxMarker{LedgerSeq: 2, TxnSeq: 0}, marker)
		return &types.AccountTxResult{Account: account, Limit: limit, Validated: true}, nil
	}
	reference := uint32(resource.FeeReferenceRPC().Cost())
	medium := uint32(resource.FeeMediumBurdenRPC().Cost())
	for _, tc := range []struct {
		params string
		code   int
		cost   uint32
	}{
		{`"marker":{"ledger":2,"seq":1e-17}`, 0, medium},
		{`"marker":{"ledger":2,"seq":0.9999999999999999}`, 0, medium},
		{`"marker":{"ledger":2,"seq":2.220446049250313e-16}`, rpcerrors.RpcINVALID_PARAMS, reference},
		{`"ledger_index_min":2,"ledger_index_max":1`, rpcerrors.RpcINVALID_LGR_RANGE, medium},
	} {
		t.Run(tc.params, func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    t.Context(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newTestServicesAccountTx(mock),
				LoadCost:   reference,
			}
			before := calls
			_, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(prefix+tc.params+`}`))
			require.Equal(t, tc.cost, ctx.LoadCost)
			if tc.code == 0 {
				require.Nil(t, rpcErr)
				require.Equal(t, before+1, calls)
			} else {
				require.NotNil(t, rpcErr)
				require.Equal(t, tc.code, rpcErr.Code)
				require.Equal(t, before, calls)
			}
		})
	}
}

func TestAccountTxDeliveredAmountHistoricalContext(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	txBlob := encodeSyntheticRPCObject(t, map[string]any{
		"Account":         account,
		"Amount":          "100",
		"Destination":     "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
		"Fee":             "10",
		"Sequence":        uint32(1),
		"SigningPubKey":   "",
		"TransactionType": "Payment",
	})
	tests := []struct {
		name              string
		ledgerSequence    uint32
		closeTime         int64
		open              bool
		serializedAmount  string
		expectedDelivered string
	}{
		{
			name:              "pre-cutoff ledger and close time",
			ledgerSequence:    4_594_094,
			closeTime:         446_000_000,
			expectedDelivered: "unavailable",
		},
		{
			name:              "ledger sequence cutoff",
			ledgerSequence:    4_594_095,
			expectedDelivered: "100",
		},
		{
			name:              "post-cutoff close time",
			ledgerSequence:    4_594_094,
			closeTime:         446_000_001,
			expectedDelivered: "100",
		},
		{
			name:              "open ledger at the historical sequence",
			ledgerSequence:    4_594_094,
			closeTime:         446_000_001,
			open:              true,
			expectedDelivered: "unavailable",
		},
		{
			name:              "serialized amount before cutoffs",
			ledgerSequence:    4_594_094,
			closeTime:         446_000_000,
			serializedAmount:  "40",
			expectedDelivered: "40",
		},
	}

	for _, tc := range tests {
		for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
			apiName := "api_v1"
			if apiVersion == types.ApiVersion2 {
				apiName = "api_v2"
			}
			t.Run(tc.name+"/"+apiName, func(t *testing.T) {
				meta := map[string]any{
					"AffectedNodes":     []any{},
					"TransactionIndex":  uint32(0),
					"TransactionResult": "tesSUCCESS",
				}
				if tc.serializedAmount != "" {
					meta["DeliveredAmount"] = tc.serializedAmount
				}
				metaBlob := encodeSyntheticRPCObject(t, meta)

				mock := newAccountTxMock()
				mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
					return &types.AccountTxResult{
						Account: account,
						Transactions: []types.AccountTransaction{{
							Hash:        [32]byte{1},
							LedgerIndex: tc.ledgerSequence,
							TxBlob:      txBlob,
							Meta:        metaBlob,
						}},
						Validated: true,
					}, nil
				}
				mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
					require.Equal(t, tc.ledgerSequence, seq)
					return &mockLedgerReader{
						seq:       seq,
						closeTime: tc.closeTime,
						closed:    !tc.open,
						validated: !tc.open,
					}, nil
				}
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: apiVersion,
					Services:   newTestServicesAccountTx(mock),
				}

				result, rpcErr := (&handlers.AccountTxMethod{}).Handle(
					ctx,
					json.RawMessage(`{"account":"`+account+`"}`),
				)
				require.Nil(t, rpcErr)
				response := resultToMapData(t, result)
				entry := response["transactions"].([]any)[0].(map[string]any)
				if tc.open {
					require.NotContains(t, entry, "close_time_iso")
				}
				responseMeta := entry["meta"].(map[string]any)
				require.Equal(t, tc.expectedDelivered, responseMeta["delivered_amount"])
			})
		}
	}
}

// Error Validation Tests
// Based on rippled AccountTx_test.cpp testParameters()

// TestAccountTxErrorValidation tests error handling for invalid inputs
func TestAccountTxErrorValidation(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		params        any
		expectedError string
		expectedCode  int
		setupMock     func()
	}{
		{
			name:          "Missing account field - empty params",
			params:        map[string]any{},
			expectedError: "Missing field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Missing account field - nil params",
			params:        nil,
			expectedError: "Missing field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Malformed account address - hex format",
			params: map[string]any{
				"account": "0xDEADBEEF",
			},
			expectedError: "Account malformed.",
			expectedCode:  35, // actMalformed (address validation)
		},
		{
			name: "Malformed account address - bad checksum",
			params: map[string]any{
				"account": "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9",
			},
			expectedError: "Account malformed.",
			expectedCode:  35, // actMalformed (address validation)
		},
		{
			name: "Account not found - valid format but not in ledger",
			params: map[string]any{
				"account": "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
			},
			expectedError: "Account not found.",
			expectedCode:  19, // actNotFound
			setupMock: func() {
				mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
					return nil, svcerr.ErrAccountNotFound
				}
			},
		},
		{
			name: "Invalid account type - integer",
			params: map[string]any{
				"account": 12345,
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Invalid account type - boolean",
			params: map[string]any{
				"account": true,
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Invalid account type - null",
			params: map[string]any{
				"account": nil,
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Invalid account type - object",
			params: map[string]any{
				"account": map[string]any{"nested": "value"},
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Invalid account type - array",
			params: map[string]any{
				"account": []string{"value1", "value2"},
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "Invalid account type - float",
			params: map[string]any{
				"account": 1.1,
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Reset mock
			mock.getAccountTransactionsFn = nil

			if tc.setupMock != nil {
				tc.setupMock()
			}

			var paramsJSON json.RawMessage
			if tc.params != nil {
				var err error
				paramsJSON, err = json.Marshal(tc.params)
				require.NoError(t, err)
			}

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for error case")
			require.NotNil(t, rpcErr, "Expected RPC error")
			assert.Contains(t, rpcErr.Message, tc.expectedError,
				"Error message should contain expected text")
			assert.Equal(t, tc.expectedCode, rpcErr.Code,
				"Error code should match expected")
		})
	}
}

func TestAccountTxValidationOrder(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	tests := []struct {
		name    string
		params  string
		message string
		code    int
	}{
		{
			name:    "binary type precedes forward limit and account",
			params:  `{"binary":"true","forward":"true","limit":0}`,
			message: "Invalid field 'binary'.",
			code:    rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:    "forward type precedes limit and account",
			params:  `{"binary":false,"forward":"true","limit":0}`,
			message: "Invalid field 'forward'.",
			code:    rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:    "limit precedes account",
			params:  `{"binary":false,"forward":false,"limit":0}`,
			message: "Invalid field 'limit'.",
			code:    rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:    "account presence precedes ledger and marker",
			params:  `{"ledger_index":"2","marker":{}}`,
			message: "Missing field 'account'.",
			code:    rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:    "account type precedes ledger and marker",
			params:  `{"account":null,"ledger_index":"2","marker":{}}`,
			message: "Invalid field 'account'.",
			code:    rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:    "account base58 precedes ledger and marker",
			params:  `{"account":"bad","ledger_index":"2","marker":{}}`,
			message: "Account malformed.",
			code:    rpcerrors.RpcACT_MALFORMED,
		},
		{
			name:    "ledger arguments precede marker",
			params:  `{"account":"` + account + `","ledger_index":"2","marker":{}}`,
			message: "ledger_index string malformed",
			code:    rpcerrors.RpcINVALID_PARAMS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newTestServicesAccountTx(newAccountTxMock()),
			}
			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(tc.params))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.code, rpcErr.Code)
			assert.Equal(t, tc.message, rpcErr.Message)
		})
	}
}

func TestAccountTxUsesIndexedRangeWhileTipSaveIsPending(t *testing.T) {
	mock := newAccountTxMock()
	mock.serverInfo.CompleteLedgers = "510-513"
	mock.serverInfo.ValidatedRangeMin = 510
	mock.serverInfo.ValidatedRangeMax = 512
	mock.getAccountTransactionsFn = func(_ context.Context, account string, min, max int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
		require.EqualValues(t, 513, min)
		require.EqualValues(t, 513, max)
		return &types.AccountTxResult{Account: account, LedgerMin: 513, LedgerMax: 513, Validated: true}, nil
	}
	ctx := &types.RpcContext{Context: t.Context(), ApiVersion: types.ApiVersion2, Services: newTestServicesAccountTx(mock)}
	params := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","ledger_index_min":513,"ledger_index_max":513}`)
	method := &handlers.AccountTxMethod{}
	result, rpcErr := method.Handle(ctx, params)
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcLGR_IDX_MALFORMED, rpcErr.Code)

	mock.serverInfo.ValidatedRangeMax = 513
	result, rpcErr = method.Handle(ctx, params)
	require.Nil(t, rpcErr)
	response := result.(map[string]any)
	require.Equal(t, uint32(513), response["ledger_index_min"])
	require.Equal(t, uint32(513), response["ledger_index_max"])

	mock.serverInfo.ValidatedRangeMin = 0
	mock.serverInfo.ValidatedRangeMax = 0
	mock.getAccountTransactionsFn = func(_ context.Context, account string, min, max int64, limit uint32, marker *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
		require.Zero(t, min)
		require.Zero(t, max)
		require.Nil(t, marker)
		return &types.AccountTxResult{Account: account, Limit: limit, Validated: true}, nil
	}
	result, rpcErr = method.Handle(ctx, json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","limit":10}`))
	require.Nil(t, rpcErr)
	body, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, `{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","ledger_index_min":0,"ledger_index_max":0,"limit":10,"validated":true,"transactions":[]}`, string(body))

	mock.serverInfo.HaveValidatedRange = false
	result, rpcErr = method.Handle(ctx, params)
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcNOT_SYNCED, rpcErr.Code)
}

func TestAccountTxLedgerArguments(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const ledgerHash = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

	t.Run("numeric JSON ledger_index selects one validated ledger", func(t *testing.T) {
		mock := newAccountTxMock()
		mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
			require.Equal(t, uint32(2), seq)
			return &mockLedgerReader{seq: seq, closed: true, validated: true}, nil
		}
		mock.getAccountTransactionsFn = func(_ context.Context, gotAccount string, min, max int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
			assert.Equal(t, account, gotAccount)
			assert.Equal(t, int64(2), min)
			assert.Equal(t, int64(2), max)
			return &types.AccountTxResult{Account: gotAccount, Transactions: []types.AccountTransaction{}, Validated: true}, nil
		}
		ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion2, Services: newTestServicesAccountTx(mock)}

		result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(`{"account":"`+account+`","ledger_index":2}`))
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("numeric string ledger_index is malformed", func(t *testing.T) {
		ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion2, Services: newTestServicesAccountTx(newAccountTxMock())}
		result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(`{"account":"`+account+`","ledger_index":"2"}`))
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "ledger_index string malformed", rpcErr.Message)
	})

	for _, tc := range []struct {
		name   string
		params string
	}{
		{
			name:   "null range member conflicts by presence",
			params: `{"account":"` + account + `","ledger_index_min":null,"ledger_index":"validated"}`,
		},
		{
			name:   "empty range member conflicts by presence",
			params: `{"account":"` + account + `","ledger_index_max":"","ledger_hash":"` + ledgerHash + `"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion2, Services: newTestServicesAccountTx(newAccountTxMock())}
			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(tc.params))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "invalidParams", rpcErr.Message)
		})
	}

	t.Run("ledger_hash wins over ledger_index", func(t *testing.T) {
		mock := newAccountTxMock()
		mock.getLedgerByHashFn = func(hash [32]byte) (types.LedgerReader, error) {
			assert.Equal(t, strings.Repeat("AA", 32), strings.ToUpper(hex.EncodeToString(hash[:])))
			return &mockLedgerReader{seq: 2, closed: true, validated: true}, nil
		}
		mock.getAccountTransactionsFn = func(_ context.Context, gotAccount string, min, max int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
			assert.Equal(t, int64(2), min)
			assert.Equal(t, int64(2), max)
			return &types.AccountTxResult{Account: gotAccount, Transactions: []types.AccountTransaction{}, Validated: true}, nil
		}
		ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion2, Services: newTestServicesAccountTx(mock)}

		result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(`{"account":"`+account+`","ledger_hash":"`+ledgerHash+`","ledger_index":"2"}`))
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	for _, tc := range []struct {
		name           string
		sequence       uint32
		validated      bool
		validatedIndex uint32
	}{
		{name: "ledger is not validated", sequence: 2, validated: false, validatedIndex: 2},
		{name: "ledger is outside validated range", sequence: 3, validated: true, validatedIndex: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newAccountTxMock()
			mock.validatedLedgerIndex = tc.validatedIndex
			mock.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) {
				return &mockLedgerReader{seq: tc.sequence, closed: true, validated: tc.validated}, nil
			}
			ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion2, Services: newTestServicesAccountTx(mock)}

			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(`{"account":"`+account+`","ledger_index":`+strconv.FormatUint(uint64(tc.sequence), 10)+`}`))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcLGR_NOT_VALIDATED, rpcErr.Code)
			assert.Equal(t, "lgrNotValidated", rpcErr.ErrorString)
			assert.Equal(t, "Ledger not validated.", rpcErr.Message)
		})
	}
}

func TestAccountTxLedgerArgumentConversion(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	newContext := func(mock *accountTxMock) *types.RpcContext {
		return &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1, Services: newTestServicesAccountTx(mock)}
	}

	for _, tc := range []struct {
		name   string
		params string
	}{
		{name: "word ledger_index_min", params: `"ledger_index_min":"abc"`},
		{name: "empty ledger_index_min", params: `"ledger_index_min":""`},
		{name: "exponent string ledger_index_min", params: `"ledger_index_min":"1e3"`},
		{name: "array ledger_index_min", params: `"ledger_index_min":[]`},
		{name: "object ledger_index_max", params: `"ledger_index_max":{}`},
		{name: "ledger_index_min above int32", params: `"ledger_index_min":4294967295`},
		{name: "ledger_index_max above int32", params: `"ledger_index_max":4294967295`},
		{name: "shortcut ledger_index_max", params: `"ledger_index_max":"validated"`},
		{name: "negative ledger_index", params: `"ledger_index":-1`},
		{name: "array ledger_index", params: `"ledger_index":["validated"]`},
		{name: "object ledger_index", params: `"ledger_index":{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newAccountTxMock()
			mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
				t.Fatal("account transactions queried")
				return nil, nil
			}
			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(newContext(mock), json.RawMessage(`{"account":"`+account+`",`+tc.params+`}`))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		})
	}

	t.Run("ledger_index_min string cut at NUL", func(t *testing.T) {
		result, rpcErr := (&handlers.AccountTxMethod{}).Handle(newContext(newAccountTxMock()), json.RawMessage(`{"account":"`+account+`","ledger_index_min":"5\u0000x"}`))
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcLGR_IDXS_INVALID, rpcErr.Code)
	})

	for _, tc := range []struct {
		name     string
		params   string
		min, max int64
	}{
		{name: "plus-signed string bounds", params: `"ledger_index_min":"+1","ledger_index_max":"2"`, min: 1, max: 2},
		{name: "real bounds truncate", params: `"ledger_index_min":1.9,"ledger_index_max":2.5`, min: 1, max: 2},
		{name: "boolean bounds", params: `"ledger_index_min":true,"ledger_index_max":true`, min: 1, max: 1},
		{name: "negative string bounds take the defaults", params: `"ledger_index_min":"-5","ledger_index_max":"-1"`, min: 1, max: 2},
		{name: "null lower bound", params: `"ledger_index_min":null`, min: 1, max: 2},
		{name: "upper bound string cut at NUL", params: `"ledger_index_max":"5\u0000x"`, min: 1, max: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newAccountTxMock()
			mock.getAccountTransactionsFn = func(_ context.Context, gotAccount string, min, max int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
				assert.Equal(t, tc.min, min)
				assert.Equal(t, tc.max, max)
				return &types.AccountTxResult{Account: gotAccount, Transactions: []types.AccountTransaction{}, Validated: true}, nil
			}
			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(newContext(mock), json.RawMessage(`{"account":"`+account+`",`+tc.params+`}`))
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
		})
	}

	for _, tc := range []struct {
		name     string
		params   string
		sequence uint32
	}{
		{name: "true ledger_index", params: `"ledger_index":true`, sequence: 1},
		{name: "real ledger_index", params: `"ledger_index":2.5`, sequence: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newAccountTxMock()
			mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
				require.Equal(t, tc.sequence, seq)
				return &mockLedgerReader{seq: seq, closed: true, validated: true}, nil
			}
			mock.getAccountTransactionsFn = func(_ context.Context, gotAccount string, min, max int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
				assert.Equal(t, int64(tc.sequence), min)
				assert.Equal(t, int64(tc.sequence), max)
				return &types.AccountTxResult{Account: gotAccount, Transactions: []types.AccountTransaction{}, Validated: true}, nil
			}
			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(newContext(mock), json.RawMessage(`{"account":"`+account+`",`+tc.params+`}`))
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
		})
	}
}

// Ledger Index Min/Max Handling Tests
// Based on rippled AccountTx_test.cpp testParameters() ledger_index_min/max sections

func TestAccountTxLedgerIndexMinMax(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	t.Run("Default ledger_index_min=-1 and ledger_index_max=-1", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   services,
		}

		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			// With -1 defaults, the handler should pass through
			assert.Equal(t, validAccount, account)
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    2,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account":          validAccount,
			"ledger_index_min": -1,
			"ledger_index_max": -1,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error for default ledger index range")
		require.NotNil(t, result)
	})

	t.Run("ledger_index_min=0 and ledger_index_max=0 (omitted)", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   services,
		}

		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			// When omitted, Go zero values are 0. The handler passes them through.
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    2,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error when min/max omitted")
		require.NotNil(t, result)
	})

	t.Run("Specific ledger range with transactions", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   services,
		}

		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.Equal(t, int64(1), ledgerMin)
			assert.Equal(t, int64(2), ledgerMax)
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    2,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account":          validAccount,
			"ledger_index_min": 1,
			"ledger_index_max": 3,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		assert.Equal(t, float64(1), resp["ledger_index_min"])
		assert.Equal(t, float64(2), resp["ledger_index_max"])
	})
}

// Binary vs JSON Mode Tests
// Based on rippled AccountTx_test.cpp binary parameter

func TestAccountTxBinaryMode(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	// Create a sample transaction hash
	txHash := [32]byte{}
	for i := range txHash {
		txHash[i] = byte(i + 1)
	}

	txBlobBytes := encodeSyntheticRPCObject(t, map[string]any{
		"Account":         validAccount,
		"Fee":             "10",
		"Sequence":        uint32(3),
		"SigningPubKey":   "",
		"TransactionType": "AccountSet",
	})
	metaBytes := encodeSyntheticRPCObject(t, map[string]any{
		"AffectedNodes":     []any{},
		"TransactionIndex":  uint32(1),
		"TransactionResult": "tesSUCCESS",
	})

	t.Run("Binary mode returns tx_blob and meta_blob as hex (API v2)", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion2,
			Services:   services,
		}

		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return &types.AccountTxResult{
				Account:   account,
				LedgerMin: 1,
				LedgerMax: 5,
				Limit:     200,
				Transactions: []types.AccountTransaction{
					{
						Hash:        txHash,
						LedgerIndex: 3,
						TxBlob:      txBlobBytes,
						Meta:        metaBytes,
					},
				},
				Validated: true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"binary":  true,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error in binary mode")
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		txs := resp["transactions"].([]any)
		require.Len(t, txs, 1)

		tx0 := txs[0].(map[string]any)
		// In binary mode (API v2), should have tx_blob and meta_blob as hex strings
		assert.Contains(t, tx0, "tx_blob", "Binary mode should return tx_blob")
		assert.Contains(t, tx0, "meta_blob", "Binary mode should return meta_blob")
		assert.Contains(t, tx0, "ledger_index", "Binary mode should return ledger_index")
		assert.Equal(t, true, tx0["validated"])

		// tx_blob should be uppercase hex
		txBlobStr, ok := tx0["tx_blob"].(string)
		assert.True(t, ok, "tx_blob should be a string")
		assert.Equal(t, strings.ToUpper(hex.EncodeToString(txBlobBytes)), txBlobStr)

		// meta_blob should be uppercase hex
		metaBlobStr, ok := tx0["meta_blob"].(string)
		assert.True(t, ok, "meta_blob should be a string")
		assert.Equal(t, strings.ToUpper(hex.EncodeToString(metaBytes)), metaBlobStr)
	})

	t.Run("JSON mode returns decoded tx and meta objects", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   services,
		}

		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return &types.AccountTxResult{
				Account:   account,
				LedgerMin: 1,
				LedgerMax: 5,
				Limit:     200,
				Transactions: []types.AccountTransaction{
					{
						Hash:        txHash,
						LedgerIndex: 3,
						TxBlob:      txBlobBytes,
						Meta:        metaBytes,
					},
				},
				Validated: true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"binary":  false,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error in JSON mode")
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		txs := resp["transactions"].([]any)
		require.Len(t, txs, 1)

		tx0 := txs[0].(map[string]any)
		txJSON, ok := tx0["tx"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, strings.ToUpper(hex.EncodeToString(txHash[:])), txJSON["hash"])
		assert.Contains(t, tx0, "meta")
		assert.NotContains(t, tx0, "hash")
		assert.Equal(t, true, tx0["validated"])
	})

	t.Run("JSON mode skips corrupt transaction rows", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   services,
		}
		mock.getAccountTransactionsFn = func(_ context.Context, account string, _, _ int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
			return &types.AccountTxResult{
				Account: account,
				Transactions: []types.AccountTransaction{{
					TxBlob: []byte{0xff},
				}},
				Validated: true,
			}, nil
		}
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"account":"`+validAccount+`"}`))
		require.Nil(t, rpcErr)
		response := resultToMap(t, result)
		assert.Empty(t, response["transactions"])
	})
}

func TestAccountTxJSONProjectionByAPIVersion(t *testing.T) {
	const (
		account        = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		ledgerSequence = uint32(1)
		transactionSeq = uint32(7)
		transactionNet = uint32(2_048)
		closeTime      = int64(123)
	)
	txBlob := encodeSyntheticRPCObject(t, map[string]any{
		"Account":         account,
		"Fee":             "10",
		"NetworkID":       transactionNet,
		"Sequence":        uint32(1),
		"SigningPubKey":   "",
		"TransactionType": "AccountSet",
	})
	metaBlob := encodeSyntheticRPCObject(t, map[string]any{
		"AffectedNodes":     []any{},
		"TransactionIndex":  transactionSeq,
		"TransactionResult": "tesSUCCESS",
	})
	txHash := [32]byte{0xAB}
	ledgerHash := [32]byte{0xCD}
	wantHash := strings.ToUpper(hex.EncodeToString(txHash[:]))
	wantLedgerHash := strings.ToUpper(hex.EncodeToString(ledgerHash[:]))
	const wantCTID = "C000000100070800"

	for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
		t.Run("api_v"+strconv.Itoa(apiVersion), func(t *testing.T) {
			mock := newAccountTxMock()
			mock.serverInfo.NetworkID = 9
			mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
				return &types.AccountTxResult{
					Account: account,
					Transactions: []types.AccountTransaction{{
						Hash:        txHash,
						LedgerIndex: ledgerSequence,
						TxnSeq:      transactionSeq,
						TxBlob:      txBlob,
						Meta:        metaBlob,
					}},
					Validated: true,
				}, nil
			}
			mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
				require.Equal(t, ledgerSequence, seq)
				return &mockLedgerReader{
					seq:       ledgerSequence,
					hash:      ledgerHash,
					closeTime: closeTime,
					closed:    true,
					validated: true,
				}, nil
			}

			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(&types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: apiVersion,
				Services:   newTestServicesAccountTx(mock),
			}, json.RawMessage(`{"account":"`+account+`"}`))
			require.Nil(t, rpcErr)
			entry := resultToMapData(t, result)["transactions"].([]any)[0].(map[string]any)

			if apiVersion == types.ApiVersion1 {
				txJSON := entry["tx"].(map[string]any)
				assert.Equal(t, wantHash, txJSON["hash"])
				assert.EqualValues(t, ledgerSequence, txJSON["inLedger"])
				assert.EqualValues(t, ledgerSequence, txJSON["ledger_index"])
				assert.EqualValues(t, closeTime, txJSON["date"])
				assert.Equal(t, wantCTID, txJSON["ctid"])
				assert.NotContains(t, entry, "hash")
				assert.NotContains(t, entry, "ledger_index")
				assert.NotContains(t, entry, "ledger_hash")
				assert.NotContains(t, entry, "close_time_iso")
				return
			}

			txJSON := entry["tx_json"].(map[string]any)
			assert.NotContains(t, txJSON, "hash")
			assert.NotContains(t, txJSON, "inLedger")
			assert.EqualValues(t, ledgerSequence, txJSON["ledger_index"])
			assert.EqualValues(t, closeTime, txJSON["date"])
			assert.Equal(t, wantCTID, txJSON["ctid"])
			assert.Equal(t, wantHash, entry["hash"])
			assert.EqualValues(t, ledgerSequence, entry["ledger_index"])
			assert.Equal(t, wantLedgerHash, entry["ledger_hash"])
			assert.Equal(t, "2000-01-01T00:02:03Z", entry["close_time_iso"])
		})
	}
}

func TestAccountTxJSONProjectionCTIDBounds(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	metaBlob := encodeSyntheticRPCObject(t, map[string]any{
		"AffectedNodes":     []any{},
		"TransactionIndex":  uint32(0),
		"TransactionResult": "tesSUCCESS",
	})
	tests := []struct {
		name           string
		ledgerSequence uint32
		transactionSeq uint32
		networkID      uint32
		wantCTID       string
	}{
		{
			name:           "maximum components",
			ledgerSequence: 0x0FFFFFFF,
			transactionSeq: 0xFFFF,
			networkID:      0xFFFF,
			wantCTID:       "CFFFFFFFFFFFFFFF",
		},
		{name: "ledger overflow", ledgerSequence: 0x10000000, transactionSeq: 1, networkID: 1},
		{name: "transaction overflow", ledgerSequence: 1, transactionSeq: 0x10000, networkID: 1},
		{name: "network overflow", ledgerSequence: 1, transactionSeq: 1, networkID: 0x10000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			txBlob := encodeSyntheticRPCObject(t, map[string]any{
				"Account":         account,
				"Fee":             "10",
				"NetworkID":       tc.networkID,
				"Sequence":        uint32(1),
				"SigningPubKey":   "",
				"TransactionType": "AccountSet",
			})
			mock := newAccountTxMock()
			mock.serverInfo.NetworkID = 9
			mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
				return &types.AccountTxResult{
					Account: account,
					Transactions: []types.AccountTransaction{{
						LedgerIndex: tc.ledgerSequence,
						TxnSeq:      tc.transactionSeq,
						TxBlob:      txBlob,
						Meta:        metaBlob,
					}},
					Validated: true,
				}, nil
			}
			mock.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) {
				return &mockLedgerReader{seq: tc.ledgerSequence, closed: true, validated: true}, nil
			}

			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(&types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newTestServicesAccountTx(mock),
			}, json.RawMessage(`{"account":"`+account+`"}`))
			require.Nil(t, rpcErr)
			entry := resultToMapData(t, result)["transactions"].([]any)[0].(map[string]any)
			txJSON := entry["tx_json"].(map[string]any)
			if tc.wantCTID == "" {
				assert.NotContains(t, txJSON, "ctid")
			} else {
				assert.Equal(t, tc.wantCTID, txJSON["ctid"])
			}
		})
	}
}

// Forward / Reverse Ordering Tests
// Based on rippled AccountTx_test.cpp forward parameter

func TestAccountTxForwardReverse(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("Forward=true passes forward flag", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.True(t, forward, "forward flag should be true")
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    5,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"forward": true,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)
	})

	t.Run("Forward=false (default reverse ordering)", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.False(t, forward, "forward flag should be false")
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    5,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		for _, forward := range []any{false, "\x00suffix"} {
			paramsJSON, err := json.Marshal(map[string]any{"account": validAccount, "forward": forward})
			require.NoError(t, err)
			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
		}
	})

	t.Run("Forward omitted defaults to false", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.False(t, forward, "forward flag should default to false")
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    5,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)
	})
}

func TestAccountTxDelegateJsonCppStringBoundaries(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	mock := newAccountTxMock()
	mock.getAccountTransactionsWithDelegateFn = func(_ context.Context, gotAccount string, _, _ int64, _ uint32, _ *types.AccountTxMarker, _ bool, delegate *types.AccountTxDelegateFilter) (*types.AccountTxResult, error) {
		assert.Equal(t, account, gotAccount)
		require.NotNil(t, delegate)
		assert.Equal(t, types.AccountTxDelegateActor, delegate.Role)
		assert.Equal(t, account, delegate.Counterparty)
		return &types.AccountTxResult{
			Account:   account,
			LedgerMin: 1,
			LedgerMax: 2,
			Limit:     200,
			Validated: true,
		}, nil
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newTestServicesAccountTx(mock),
	}
	params, err := json.Marshal(map[string]any{
		"account": account,
		"delegate": map[string]any{
			"delegate_filter": "actor\x00suffix",
			"counter_party":   account + "\x00suffix",
		},
	})
	require.NoError(t, err)

	result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, params)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
}

// Marker-Based Pagination Tests
// Based on rippled AccountTx_test.cpp marker handling

func TestAccountTxMarkerPagination(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("No marker returns first page", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.Nil(t, marker, "marker should be nil for first page")
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        2,
				Transactions: []types.AccountTransaction{},
				Marker:       &types.AccountTxMarker{LedgerSeq: 5, TxnSeq: 1},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   2,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		// Response should include marker for next page
		assert.Contains(t, resp, "marker")
		markerObj := resp["marker"].(map[string]any)
		assert.Equal(t, float64(5), markerObj["ledger"])
		assert.Equal(t, float64(1), markerObj["seq"])
	})

	t.Run("Marker passed to service for next page", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			require.NotNil(t, marker, "marker should be provided for second page")
			assert.Equal(t, uint32(5), marker.LedgerSeq)
			assert.Equal(t, uint32(1), marker.TxnSeq)
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        2,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
				// No marker means last page
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   2,
			"marker": map[string]any{
				"ledger": 5,
				"seq":    1,
			},
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		// No marker means last page
		_, hasMarker := resp["marker"]
		assert.False(t, hasMarker, "Last page should not have marker")
	})

	t.Run("JsonCpp-compatible UInt marker coercion", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(_ context.Context, account string, _, _ int64, _ uint32, marker *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
			require.NotNil(t, marker)
			assert.Equal(t, uint32(0), marker.LedgerSeq)
			assert.Equal(t, uint32(1), marker.TxnSeq)
			return &types.AccountTxResult{Account: account, LedgerMin: 1, LedgerMax: 2, Limit: 2, Validated: true}, nil
		}
		paramsJSON := json.RawMessage(`{"account":"` + validAccount + `","marker":{"ledger":null,"seq":true}}`)
		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// Response Structure Tests
// Based on rippled AccountTx_test.cpp - validates response fields

func TestAccountTxResponseStructure(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("Response contains all required fields", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		// Check required top-level fields
		assert.Contains(t, resp, "account")
		assert.Contains(t, resp, "ledger_index_min")
		assert.Contains(t, resp, "ledger_index_max")
		assert.Contains(t, resp, "limit")
		assert.Contains(t, resp, "transactions")
		assert.Contains(t, resp, "validated")

		// Check field values
		assert.Equal(t, validAccount, resp["account"])
		assert.Equal(t, float64(1), resp["ledger_index_min"])
		assert.Equal(t, float64(10), resp["ledger_index_max"])
		assert.Equal(t, float64(200), resp["limit"])
		assert.Equal(t, true, resp["validated"])

		// transactions should be an array
		txs, ok := resp["transactions"].([]any)
		assert.True(t, ok, "transactions should be an array")
		assert.Len(t, txs, 0)
	})

	t.Run("Response with marker present", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        5,
				Transactions: []types.AccountTransaction{},
				Marker:       &types.AccountTxMarker{LedgerSeq: 7, TxnSeq: 3},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   5,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		assert.Contains(t, resp, "marker")
		markerObj := resp["marker"].(map[string]any)
		assert.Equal(t, float64(7), markerObj["ledger"])
		assert.Equal(t, float64(3), markerObj["seq"])
	})

	t.Run("Response without marker when no more results", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
				// Marker is nil
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		_, hasMarker := resp["marker"]
		assert.False(t, hasMarker, "No marker expected when all results returned")
	})
}

// Empty Account (No Transactions) Tests

func TestAccountTxEmptyAccount(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
		return &types.AccountTxResult{
			Account:      account,
			LedgerMin:    1,
			LedgerMax:    10,
			Limit:        200,
			Transactions: []types.AccountTransaction{},
			Validated:    true,
		}, nil
	}

	params := map[string]any{
		"account": validAccount,
	}
	result := handleSuccess(t, method, ctx, params)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	txs := resp["transactions"].([]any)
	assert.Len(t, txs, 0, "Empty account should have no transactions")
	assert.Equal(t, validAccount, resp["account"])
	assert.Equal(t, true, resp["validated"])
}

// Multiple Transactions with Correct Hash Formatting Tests

func TestAccountTxMultipleTransactions(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	// Create multiple transaction hashes
	hash1 := [32]byte{}
	hash2 := [32]byte{}
	hash3 := [32]byte{}
	for i := range hash1 {
		hash1[i] = byte(i + 1)
		hash2[i] = byte(i + 0x20)
		hash3[i] = byte(i + 0x40)
	}

	txBlob := []byte{0x12, 0x00, 0x00}
	meta := []byte{0x20, 0x1C, 0x00, 0x00, 0x00, 0x01}

	mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
		return &types.AccountTxResult{
			Account:   account,
			LedgerMin: 1,
			LedgerMax: 10,
			Limit:     200,
			Transactions: []types.AccountTransaction{
				{Hash: hash1, LedgerIndex: 3, TxBlob: txBlob, Meta: meta},
				{Hash: hash2, LedgerIndex: 4, TxBlob: txBlob, Meta: meta},
				{Hash: hash3, LedgerIndex: 5, TxBlob: txBlob, Meta: meta},
			},
			Validated: true,
		}, nil
	}

	t.Run("Binary mode - API v2 fields", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion2,
			Services:   services,
		}

		params := map[string]any{
			"account": validAccount,
			"binary":  true,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		txs := resp["transactions"].([]any)
		require.Len(t, txs, 3, "Should return 3 transactions")

		tx0 := txs[0].(map[string]any)
		tx1 := txs[1].(map[string]any)
		tx2 := txs[2].(map[string]any)

		// Verify each transaction has validated=true
		assert.Equal(t, true, tx0["validated"])
		assert.Equal(t, true, tx1["validated"])
		assert.Equal(t, true, tx2["validated"])

		// Verify ledger_index in binary mode
		assert.Equal(t, float64(3), tx0["ledger_index"])
		assert.Equal(t, float64(4), tx1["ledger_index"])
		assert.Equal(t, float64(5), tx2["ledger_index"])

		// Binary mode uses meta_blob, not meta
		assert.Contains(t, tx0, "meta_blob", "Binary v2 should have meta_blob")
		assert.Contains(t, tx0, "tx_blob", "Binary v2 should have tx_blob")
	})

	t.Run("JSON mode - hash at entry level", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion2,
			Services:   services,
		}

		params := map[string]any{
			"account": validAccount,
			"binary":  false,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		txs := resp["transactions"].([]any)
		require.Len(t, txs, 3, "Should return 3 transactions")

		// Verify hash formatting - should be uppercase hex at entry level
		expectedHash1 := strings.ToUpper(hex.EncodeToString(hash1[:]))
		expectedHash2 := strings.ToUpper(hex.EncodeToString(hash2[:]))
		expectedHash3 := strings.ToUpper(hex.EncodeToString(hash3[:]))

		tx0 := txs[0].(map[string]any)
		tx1 := txs[1].(map[string]any)
		tx2 := txs[2].(map[string]any)

		assert.Equal(t, expectedHash1, tx0["hash"], "Hash 1 should be uppercase hex")
		assert.Equal(t, expectedHash2, tx1["hash"], "Hash 2 should be uppercase hex")
		assert.Equal(t, expectedHash3, tx2["hash"], "Hash 3 should be uppercase hex")

		// Verify each transaction has validated=true
		assert.Equal(t, true, tx0["validated"])
		assert.Equal(t, true, tx1["validated"])
		assert.Equal(t, true, tx2["validated"])

		// Verify ledger_index at entry level
		assert.Equal(t, float64(3), tx0["ledger_index"])
		assert.Equal(t, float64(4), tx1["ledger_index"])
		assert.Equal(t, float64(5), tx2["ledger_index"])
	})
}

// Service Unavailable / Nil Ledger Tests

func TestAccountTxServiceUnavailable(t *testing.T) {
	method := &handlers.AccountTxMethod{}

	params := map[string]any{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	t.Run("Services is nil", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   nil,
		}

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})

	t.Run("Services.Ledger is nil", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: nil}),
		}

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})
}

// Transaction History Not Available Tests

func TestAccountTxTransactionHistoryNotAvailable(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
		return nil, svcerr.ErrTxHistoryUnavailable
	}

	params := map[string]any{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcNOT_ENABLED, rpcErr.Code)
	assert.Equal(t, "notEnabled", rpcErr.ErrorString)
	assert.Equal(t, "Not enabled in configuration.", rpcErr.Message)
}

// Method Metadata Tests

func TestAccountTxMethodMetadata(t *testing.T) {
	method := &handlers.AccountTxMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"account_tx should be accessible to guests")
	})

	t.Run("SupportedApiVersions includes v1, v2, and v3", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// Limit Parameter Tests

func TestAccountTxLimitParameter(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	for _, test := range []struct {
		name      string
		role      types.Role
		binary    bool
		requested uint32
		query     uint32
		reported  uint32
	}{
		{"guest JSON", types.RoleGuest, false, 300, 200, 300},
		{"guest binary", types.RoleGuest, true, 600, 400, 400},
		{"admin JSON", types.RoleAdmin, false, 600, 600, 600},
		{"admin maximum JSON", types.RoleAdmin, false, ^uint32(0), 200, ^uint32(0)},
		{"admin maximum binary", types.RoleAdmin, true, ^uint32(0), 500, ^uint32(0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			mock.getAccountTransactionsFn = func(_ context.Context, account string, _, _ int64, limit uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
				require.Equal(t, test.query, limit)
				return &types.AccountTxResult{Account: account, Limit: limit, Validated: true}, nil
			}
			params, err := json.Marshal(map[string]any{"account": validAccount, "binary": test.binary, "limit": test.requested})
			require.NoError(t, err)
			requestCtx := *ctx
			requestCtx.Role = test.role
			result, rpcErr := method.Handle(&requestCtx, params)
			require.Nil(t, rpcErr)
			require.Equal(t, test.reported, result.(map[string]any)["limit"])
		})
	}

	t.Run("Custom limit is passed to service", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.Equal(t, uint32(10), limit, "Limit should be passed through")
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        10,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   10,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		assert.Equal(t, float64(10), resp["limit"])
	})

	t.Run("Absent limit defaults to accountTx rdefault (200)", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			assert.Equal(t, uint32(200), limit, "absent limit routes through readLimitField -> accountTx default 200")
			return &types.AccountTxResult{
				Account:      account,
				LedgerMin:    1,
				LedgerMax:    10,
				Limit:        200,
				Transactions: []types.AccountTransaction{},
				Validated:    true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		result := handleSuccess(t, method, ctx, params)
		require.NotNil(t, result)
	})

	t.Run("explicit limit 0 is rejected before role clamping", func(t *testing.T) {
		paramsJSON := []byte(`{"account":"` + validAccount + `","limit":0}`)
		for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
			request := &types.RpcContext{Context: t.Context(), Services: services, Role: role, ApiVersion: types.ApiVersion1}
			_, rpcErr := method.Handle(request, paramsJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Invalid field 'limit'.", rpcErr.Message)
		}
	})

	t.Run("malformed limit is expected_field_error", func(t *testing.T) {
		paramsJSON := []byte(`{"account":"` + validAccount + `","limit":"abc"}`)
		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'limit', not unsigned integer.", rpcErr.Message)
	})

	t.Run("below-min limit clamps to 10 for non-admin", func(t *testing.T) {
		var captured uint32
		mock.getAccountTransactionsFn = func(_ context.Context, account string, _, _ int64, limit uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
			captured = limit
			return &types.AccountTxResult{Account: account, Limit: limit, Transactions: []types.AccountTransaction{}, Validated: true}, nil
		}
		paramsJSON := []byte(`{"account":"` + validAccount + `","limit":5}`)
		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		assert.Equal(t, uint32(10), captured, "non-admin limit below rmin clamps to 10")
	})
}

func TestAccountTxValidationPrecedence(t *testing.T) {
	mock := newAccountTxMock()
	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	tests := []struct {
		name       string
		apiVersion int
		params     string
		code       int
		message    string
	}{
		{
			name:       "limit before account",
			apiVersion: types.ApiVersion1,
			params:     `{"account":"not-an-account","limit":0}`,
			code:       rpcerrors.RpcINVALID_PARAMS,
			message:    "Invalid field 'limit'.",
		},
		{
			name:       "binary type before limit",
			apiVersion: types.ApiVersion2,
			params:     `{"binary":"true","limit":0}`,
			code:       rpcerrors.RpcINVALID_PARAMS,
			message:    "Invalid field 'binary'.",
		},
		{
			name:       "forward type before limit",
			apiVersion: types.ApiVersion2,
			params:     `{"forward":"true","limit":0}`,
			code:       rpcerrors.RpcINVALID_PARAMS,
			message:    "Invalid field 'forward'.",
		},
		{
			name:       "legacy boolean coercion after limit",
			apiVersion: types.ApiVersion1,
			params:     `{"binary":{},"limit":0}`,
			code:       rpcerrors.RpcINVALID_PARAMS,
			message:    "Invalid field 'limit'.",
		},
		{
			name:       "account before ledger arguments",
			apiVersion: types.ApiVersion2,
			params:     `{"account":"not-an-account","ledger_hash":"bad"}`,
			code:       rpcerrors.RpcACT_MALFORMED,
			message:    "Account malformed.",
		},
		{
			name:       "ledger arguments before marker",
			apiVersion: types.ApiVersion2,
			params:     `{"account":"` + validAccount + `","ledger_hash":"bad","marker":{}}`,
			code:       rpcerrors.RpcINVALID_PARAMS,
			message:    "ledgerHashMalformed",
		},
		{
			name:       "zero hash with NUL suffix reaches lookup",
			apiVersion: types.ApiVersion2,
			params:     `{"account":"` + validAccount + `","ledger_hash":"0\u0000suffix"}`,
			code:       rpcerrors.RpcLGR_NOT_FOUND,
			message:    "ledgerNotFound",
		},
		{
			name:       "zero ledger_hash is looked up",
			apiVersion: types.ApiVersion2,
			params:     `{"account":"` + validAccount + `","ledger_hash":"0"}`,
			code:       rpcerrors.RpcLGR_NOT_FOUND,
			message:    "ledgerNotFound",
		},
		{
			name:       "short ledger_hash is malformed",
			apiVersion: types.ApiVersion2,
			params:     `{"account":"` + validAccount + `","ledger_hash":"00"}`,
			code:       rpcerrors.RpcINVALID_PARAMS,
			message:    "ledgerHashMalformed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: test.apiVersion,
				Services:   newTestServicesAccountTx(mock),
			}

			_, rpcErr := method.Handle(ctx, json.RawMessage(test.params))
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
			assert.Equal(t, test.message, rpcErr.Message)
		})
	}
}

// Service Error Propagation Tests

func TestAccountTxServiceErrors(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("Generic service error", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return nil, errors.New("database connection failed")
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
		assert.NotContains(t, rpcErr.Message, "database connection failed")
	})

	t.Run("Account not found error", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return nil, svcerr.ErrAccountNotFound
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, 19, rpcErr.Code) // actNotFound
		assert.Contains(t, rpcErr.Message, "Account not found.")
	})

	t.Run("Transaction history not available", func(t *testing.T) {
		mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
			return nil, svcerr.ErrTxHistoryUnavailable
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcNOT_ENABLED, rpcErr.Code)
		assert.Equal(t, "notEnabled", rpcErr.ErrorString)
		assert.Equal(t, "Not enabled in configuration.", rpcErr.Message)
	})
}

// Validated Field Tests
// Based on rippled AccountTx_test.cpp - validated flag in each transaction

func TestAccountTxValidatedField(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	txHash := [32]byte{0x01}
	txBlob := []byte{0x12, 0x00}
	meta := []byte{0x20, 0x1C}

	mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
		return &types.AccountTxResult{
			Account:   account,
			LedgerMin: 1,
			LedgerMax: 10,
			Limit:     200,
			Transactions: []types.AccountTransaction{
				{Hash: txHash, LedgerIndex: 3, TxBlob: txBlob, Meta: meta},
			},
			Validated: true,
		}, nil
	}

	// Test in binary mode where we can check the validated flag easily
	params := map[string]any{
		"account": validAccount,
		"binary":  true,
	}
	result := handleSuccess(t, method, ctx, params)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Top-level validated
	assert.Equal(t, true, resp["validated"])

	// Per-transaction validated
	txs := resp["transactions"].([]any)
	require.Len(t, txs, 1)
	tx0 := txs[0].(map[string]any)
	assert.Equal(t, true, tx0["validated"],
		"Each transaction entry should have validated=true")
}

func TestAccountTxCTIDUsesTransactionNetworkID(t *testing.T) {
	const (
		validAccount     = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		ledgerIndex      = uint32(3)
		transactionIndex = uint32(4)
		serverNetworkID  = uint32(7)
		transactionNetID = uint32(9)
		expectedCTID     = "C000000300040009"
	)

	txHex, err := binarycodec.Encode(map[string]any{
		"TransactionType": "Payment",
		"Sequence":        uint32(1),
		"NetworkID":       transactionNetID,
	})
	require.NoError(t, err)
	txBlob, err := hex.DecodeString(txHex)
	require.NoError(t, err)

	mock := newAccountTxMock()
	mock.serverInfo.NetworkID = serverNetworkID
	mock.getAccountTransactionsFn = func(_ context.Context, account string, _, _ int64, _ uint32, _ *types.AccountTxMarker, _ bool) (*types.AccountTxResult, error) {
		return &types.AccountTxResult{
			Account:   account,
			LedgerMin: ledgerIndex,
			LedgerMax: ledgerIndex,
			Limit:     200,
			Transactions: []types.AccountTransaction{{
				LedgerIndex: ledgerIndex,
				TxnSeq:      transactionIndex,
				TxBlob:      txBlob,
			}},
			Validated: true,
		}, nil
	}

	for _, test := range []struct {
		name       string
		apiVersion int
		txKey      string
	}{
		{name: "API v1 tx", apiVersion: types.ApiVersion1, txKey: "tx"},
		{name: "API v2 tx_json", apiVersion: types.ApiVersion2, txKey: "tx_json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{"account": validAccount})
			require.NoError(t, err)
			result, rpcErr := (&handlers.AccountTxMethod{}).Handle(&types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleUser,
				ApiVersion: test.apiVersion,
				Services:   newTestServicesAccountTx(mock),
			}, params)
			require.Nil(t, rpcErr)
			response := resultToMapData(t, result)
			transactions, ok := response["transactions"].([]any)
			require.True(t, ok)
			require.Len(t, transactions, 1)
			tx, ok := transactions[0].(map[string]any)[test.txKey].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, expectedCTID, tx["ctid"])
		})
	}
}

// Account parameter passed to service correctly

func TestAccountTxAccountPassedToService(t *testing.T) {
	mock := newAccountTxMock()
	services := newTestServicesAccountTx(mock)

	method := &handlers.AccountTxMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getAccountTransactionsFn = func(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *types.AccountTxMarker, forward bool) (*types.AccountTxResult, error) {
		assert.Equal(t, validAccount, account, "Account should be passed to service")
		return &types.AccountTxResult{
			Account:      account,
			LedgerMin:    1,
			LedgerMax:    5,
			Limit:        200,
			Transactions: []types.AccountTransaction{},
			Validated:    true,
		}, nil
	}

	params := map[string]any{
		"account": validAccount,
	}
	result := handleSuccess(t, method, ctx, params)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	assert.Equal(t, validAccount, resp["account"],
		"Response should echo back the account")
}
