package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accountObjectsMock wraps mockLedgerService and allows per-test overrides of
// GetAccountObjects while keeping every other LedgerService method from the
// base mock.
type accountObjectsMock struct {
	*mockLedgerService
	getAccountObjectsFn func(account string, ledgerIndex string, filter []entry.Type, limit uint32, marker string) (*types.AccountObjectsResult, error)
}

func filterAccountObjectItems(items []types.AccountObjectItem, filter []entry.Type) []types.AccountObjectItem {
	if filter == nil {
		return items
	}
	filtered := make([]types.AccountObjectItem, 0, len(items))
	for _, item := range items {
		info, ok := protocol.LedgerEntryTypeByName(item.LedgerEntryType)
		if ok && slices.Contains(filter, info.Type) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func (m *accountObjectsMock) GetAccountObjects(ctx context.Context, account string, ledgerIndex string, filter []entry.Type, limit uint32, marker string) (*types.AccountObjectsResult, error) {
	if m.getAccountObjectsFn != nil {
		return m.getAccountObjectsFn(account, ledgerIndex, filter, limit, marker)
	}
	return m.mockLedgerService.GetAccountObjects(ctx, account, ledgerIndex, filter, limit, marker)
}

// newAccountObjectsMock creates a ready-to-use accountObjectsMock with sensible
// defaults for the base mockLedgerService.
func newAccountObjectsMock() *accountObjectsMock {
	return &accountObjectsMock{
		mockLedgerService: newMockLedgerService(),
	}
}

// newAccountObjectsTestServices builds a *types.ServiceContainer wrapping the mock.
func newAccountObjectsTestServices(mock *accountObjectsMock) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
}

// Test: Error cases – missing / invalid / malformed account
// Based on rippled AccountObjects_test.cpp testErrors()

func TestAccountObjectsErrorValidation(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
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
			name: "Invalid account type - integer",
			params: map[string]any{
				"account": 12345,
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
				"account": []string{"val1", "val2"},
			},
			expectedError: "Invalid field 'account'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// rippled: rpcACT_MALFORMED for node-public-key format
			name: "Malformed account address - node public key format",
			params: map[string]any{
				"account": "n94JNrQYkDrpt62bbSR7nVEhdyAvcJXRAsjEkFYyqRkh9SUTYEqV",
			},
			expectedError: "Account malformed.",
			expectedCode:  rpcerrors.RpcACT_MALFORMED,
		},
		{
			// rippled: rpcACT_NOT_FOUND for valid-format but non-existing account
			name: "Account not found - valid format but not in ledger",
			params: map[string]any{
				"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			},
			expectedError: "Account not found.",
			expectedCode:  rpcerrors.RpcACT_NOT_FOUND,
			setupMock: func() {
				mock.getAccountObjectsFn = func(string, string, []entry.Type, uint32, string) (*types.AccountObjectsResult, error) {
					return nil, svcerr.ErrAccountNotFound
				}
			},
		},
		{
			// rippled: rpcACT_MALFORMED for seed string
			name: "Malformed account address - seed string",
			params: map[string]any{
				"account": "foo",
			},
			expectedError: "Account malformed.",
			expectedCode:  rpcerrors.RpcACT_MALFORMED,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Reset per-test state
			mock.getAccountObjectsFn = nil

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

// Test: Response structure validation
// Based on rippled AccountObjects_test.cpp – verify the response shape

func TestAccountObjectsResponseStructure(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	t.Run("Response contains expected top-level fields", func(t *testing.T) {
		mock.getAccountObjectsFn = func(account string, ledgerIndex string, _ []entry.Type, limit uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				LedgerHash:     [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
				Validated:      true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no RPC error")
		require.NotNil(t, result, "Expected non-nil result")

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		// Verify all required top-level fields per rippled spec. A bare query
		// targets the open ledger, so lookupLedger emits only
		// ledger_current_index.
		assert.Contains(t, resp, "account")
		assert.Contains(t, resp, "account_objects")
		assert.Contains(t, resp, "ledger_current_index")
		assert.NotContains(t, resp, "ledger_hash")
		assert.NotContains(t, resp, "ledger_index")
		assert.Contains(t, resp, "validated")

		assert.Equal(t, validAccount, resp["account"])
		assert.Equal(t, false, resp["validated"])

		// account_objects should be an array
		objs, ok := resp["account_objects"].([]any)
		require.True(t, ok, "account_objects should be an array")
		assert.Empty(t, objs, "account_objects should be empty for empty result")
	})

	t.Run("Marker absent when no more pages", func(t *testing.T) {
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
				Marker:         "", // no marker
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		// Marker should not be present when there are no more pages
		_, hasMarker := resp["marker"]
		assert.False(t, hasMarker, "marker should be absent when no more pages")
		assert.NotContains(t, resp, "limit")
	})

	t.Run("Marker present when more pages exist", func(t *testing.T) {
		expectedMarker := "ABCD1234,0"
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
				Marker:         expectedMarker,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		assert.Equal(t, expectedMarker, resp["marker"])
		assert.Equal(t, float64(200), resp["limit"])
	})
}

func TestAccountObjectsMPTIssuanceIncludesSyntheticID(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)
	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const sequence = uint32(16909060)
	const index = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
		return &types.AccountObjectsResult{
			Account: account,
			AccountObjects: []types.AccountObjectItem{{
				Index:           index,
				LedgerEntryType: "MPTokenIssuance",
				Data: encodeSyntheticRPCObject(t, map[string]any{
					"LedgerEntryType":   "MPTokenIssuance",
					"Flags":             uint32(0),
					"Sequence":          sequence,
					"Issuer":            issuer,
					"OwnerNode":         "0",
					"OutstandingAmount": "0",
					"PreviousTxnID":     strings.Repeat("0", 64),
					"PreviousTxnLgrSeq": uint32(0),
				}),
			}},
			LedgerIndex: 2,
			Validated:   true,
		}, nil
	}

	result, rpcErr := method.Handle(ctx, []byte(`{"account":"`+account+`","type":"mpt_issuance"}`))
	require.Nil(t, rpcErr)
	wire, err := json.Marshal(result)
	require.NoError(t, err)
	var response map[string]any
	require.NoError(t, json.Unmarshal(wire, &response))
	objects, ok := response["account_objects"].([]any)
	require.True(t, ok)
	require.Len(t, objects, 1)
	object, ok := objects[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, strings.ToUpper(index), object["index"])
	assert.Equal(t, "01020304B5F762798A53D543A014CAF8B297CFF8F2F937E8", object["mpt_issuance_id"])
}

// Test: Empty objects for funded account with no owned objects
// Based on rippled AccountObjects_test.cpp – empty account checks

func TestAccountObjectsEmptyAccount(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	// For each valid type filter, the result should be empty.
	objectTypes := []string{
		"offer", "state", "ticket", "check", "escrow",
		"payment_channel", "nft_page", "signer_list",
		"deposit_preauth", "did", "amm", "sponsorship",
	}

	for _, objType := range objectTypes {
		t.Run("empty_objects_type_"+objType, func(t *testing.T) {
			mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
				return &types.AccountObjectsResult{
					Account:        account,
					AccountObjects: []types.AccountObjectItem{},
					LedgerIndex:    2,
					Validated:      true,
				}, nil
			}

			params := map[string]any{
				"account": validAccount,
				"type":    objType,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no error for type=%s", objType)
			require.NotNil(t, result)

			resultJSON, err := json.Marshal(result)
			require.NoError(t, err)
			var resp map[string]any
			err = json.Unmarshal(resultJSON, &resp)
			require.NoError(t, err)

			objs, ok := resp["account_objects"].([]any)
			require.True(t, ok)
			assert.Empty(t, objs, "Expected empty account_objects for type=%s", objType)
		})
	}
}

// Test: Type filtering passes through to service layer
// Based on rippled AccountObjects_test.cpp testObjectTypes()

func TestAccountObjectsTypeFiltering(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	// Verify the type parameter is correctly forwarded to the service layer.
	validTypes := []string{
		"offer", "state", "ticket", "check", "escrow",
		"payment_channel", "nft_page", "signer_list",
		"deposit_preauth", "did", "amm", "sponsorship",
	}

	for _, objType := range validTypes {
		t.Run("type_passthrough_"+objType, func(t *testing.T) {
			var capturedType []entry.Type
			mock.getAccountObjectsFn = func(account string, _ string, ot []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
				capturedType = ot
				return &types.AccountObjectsResult{
					Account:        account,
					AccountObjects: []types.AccountObjectItem{},
					LedgerIndex:    2,
					Validated:      true,
				}, nil
			}

			params := map[string]any{
				"account": validAccount,
				"type":    objType,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			info, ok := protocol.LedgerEntryTypeByRPCName(objType)
			require.True(t, ok)
			assert.Equal(t, []entry.Type{info.Type}, capturedType,
				"Type parameter should be forwarded to service layer")
		})
	}

	t.Run("no type filter passes nil", func(t *testing.T) {
		var capturedType []entry.Type
		mock.getAccountObjectsFn = func(account string, _ string, ot []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			capturedType = ot
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		assert.Nil(t, capturedType, "Absent type filter should select all objects")
	})
}

func TestAccountObjectsTypeSelectionConformance(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	tests := []struct {
		name        string
		typeValue   any
		wantType    string
		wantMessage string
	}{
		{name: "canonical name is case insensitive", typeValue: "rIpPlEsTaTe", wantType: "state"},
		{name: "lowercase canonical name is normalized", typeValue: "paychannel", wantType: "payment_channel"},
		{name: "RPC name is accepted exactly", typeValue: "payment_channel", wantType: "payment_channel"},
		{name: "loan broker canonical name is normalized", typeValue: "LoanBroker", wantType: "loan_broker"},
		{name: "sponsorship canonical name is normalized", typeValue: "Sponsorship", wantType: "sponsorship"},
		{name: "RPC name is case sensitive", typeValue: "Payment_Channel", wantMessage: "Invalid field 'type'."},
		{name: "canonical name uses ASCII case folding", typeValue: "E\u017fcrow", wantMessage: "Invalid field 'type'."},
		{name: "known non-account type is rejected", typeValue: "AMENDMENTS", wantMessage: "Invalid field 'type'."},
		{name: "unknown type is rejected", typeValue: "unknown", wantMessage: "Invalid field 'type'."},
		{name: "NUL suffix is truncated before type matching", typeValue: "offer\x00x", wantType: "offer"},
		{name: "non-string type is rejected", typeValue: 1, wantMessage: "Invalid field 'type', not string."},
		{name: "null type is rejected", typeValue: nil, wantMessage: "Invalid field 'type', not string."},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newAccountObjectsMock()
			serviceCalled := false
			var capturedType []entry.Type
			mock.getAccountObjectsFn = func(account string, _ string, objectType []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
				serviceCalled = true
				capturedType = objectType
				return &types.AccountObjectsResult{
					Account:     account,
					LedgerIndex: 2,
					Validated:   true,
				}, nil
			}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newAccountObjectsTestServices(mock),
			}

			params, err := json.Marshal(map[string]any{
				"account": account,
				"type":    test.typeValue,
			})
			require.NoError(t, err)

			_, rpcErr := (&handlers.AccountObjectsMethod{}).Handle(ctx, params)
			if test.wantMessage != "" {
				require.NotNil(t, rpcErr)
				assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
				assert.Equal(t, test.wantMessage, rpcErr.Message)
				assert.False(t, serviceCalled)
				return
			}

			require.Nil(t, rpcErr)
			assert.True(t, serviceCalled)
			info, ok := protocol.LedgerEntryTypeByRPCName(test.wantType)
			require.True(t, ok)
			assert.Equal(t, []entry.Type{info.Type}, capturedType)
		})
	}
}

// Test: deletion_blockers_only flag
// Based on rippled AccountObjects_test.cpp testObjectTypes() – deletion_blockers_only

func TestAccountObjectsDeletionBlockersOnly(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	t.Run("deletion_blockers_only passes through and returns result", func(t *testing.T) {
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
			}, nil
		}

		params := map[string]any{
			"account":                validAccount,
			"deletion_blockers_only": true,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no RPC error")
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		assert.Contains(t, resp, "account_objects")
	})

	t.Run("deletion_blockers_only=false returns result", func(t *testing.T) {
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
			}, nil
		}

		params := map[string]any{
			"account":                validAccount,
			"deletion_blockers_only": false,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no RPC error")
		require.NotNil(t, result)
	})
}

func TestAccountObjectsSponsoredFilter(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const sponsor = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"

	encode := func(fields map[string]any) []byte {
		fields["PreviousTxnID"] = "0000000000000000000000000000000000000000000000000000000000000000"
		fields["PreviousTxnLgrSeq"] = uint32(0)
		switch fields["LedgerEntryType"] {
		case "Check":
			fields["Account"], fields["Destination"] = account, sponsor
			fields["Sequence"], fields["SendMax"] = uint32(1), "1000"
			fields["OwnerNode"], fields["DestinationNode"] = "0", "0"
		case "RippleState":
			fields["Balance"] = map[string]any{"value": "0", "currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji"}
			fields["LowLimit"] = map[string]any{"value": "0", "currency": "USD", "issuer": account}
			fields["HighLimit"] = map[string]any{"value": "0", "currency": "USD", "issuer": sponsor}
		case "Offer":
			fields["Account"], fields["Sequence"] = account, uint32(1)
			fields["TakerPays"], fields["TakerGets"] = "1", "2"
			fields["BookNode"], fields["OwnerNode"] = "0", "0"
			fields["BookDirectory"] = "0000000000000000000000000000000000000000000000000000000000000000"
		case "NFTokenPage":
			fields["NFTokens"] = []any{}
		}
		serialized, err := binarycodec.Encode(fields)
		require.NoError(t, err)
		data, err := hex.DecodeString(serialized)
		require.NoError(t, err)
		return data
	}

	items := []types.AccountObjectItem{
		{Index: "01", LedgerEntryType: "Check", Data: encode(map[string]any{
			"LedgerEntryType": "Check",
			"Flags":           0,
			"Sponsor":         sponsor,
		})},
		{Index: "02", LedgerEntryType: "Check", Data: encode(map[string]any{
			"LedgerEntryType": "Check",
			"Flags":           0,
		})},
		{Index: "03", LedgerEntryType: "RippleState", Data: encode(map[string]any{
			"LedgerEntryType": "RippleState",
			"Flags":           0,
			"LowSponsor":      sponsor,
		})},
		{Index: "04", LedgerEntryType: "Offer", Data: encode(map[string]any{
			"LedgerEntryType": "Offer",
			"Flags":           0,
			"Sponsor":         sponsor,
		})},
		{Index: "05", LedgerEntryType: "NFTokenPage", Data: encode(map[string]any{
			"LedgerEntryType": "NFTokenPage",
			"Flags":           0,
			"Sponsor":         sponsor,
		})},
		{Index: "06", LedgerEntryType: "Check", Data: encode(map[string]any{
			"LedgerEntryType": "Check",
			"Flags":           0,
			"Sponsor":         "",
		})},
	}

	tests := []struct {
		name      string
		sponsored any
		want      []string
	}{
		{name: "unset", want: []string{"01", "02", "03", "04", "05", "06"}},
		{name: "true", sponsored: true, want: []string{"01", "03", "05", "06"}},
		{name: "false", sponsored: false, want: []string{"02", "04"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newAccountObjectsMock()
			mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
				return &types.AccountObjectsResult{
					Account:        account,
					AccountObjects: items,
					LedgerIndex:    2,
					Validated:      true,
					Marker:         "next",
				}, nil
			}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newAccountObjectsTestServices(mock),
			}
			request := map[string]any{"account": account}
			if test.name != "unset" {
				request["sponsored"] = test.sponsored
			}
			params, err := json.Marshal(request)
			require.NoError(t, err)

			result, rpcErr := (&handlers.AccountObjectsMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr)
			response := result.(map[string]any)
			objects := response["account_objects"].([]map[string]any)
			indexes := make([]string, 0, len(objects))
			for _, object := range objects {
				indexes = append(indexes, object["index"].(string))
			}
			assert.Equal(t, test.want, indexes)
			assert.Equal(t, "next", response["marker"])
		})
	}
}

func TestAccountObjectsSponsoredFilterType(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	for _, value := range []any{nil, 1, "true", []any{}, map[string]any{}} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			mock := newAccountObjectsMock()
			serviceCalled := false
			mock.getAccountObjectsFn = func(string, string, []entry.Type, uint32, string) (*types.AccountObjectsResult, error) {
				serviceCalled = true
				return nil, nil
			}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newAccountObjectsTestServices(mock),
			}
			params, err := json.Marshal(map[string]any{
				"account":   account,
				"sponsored": value,
			})
			require.NoError(t, err)

			result, rpcErr := (&handlers.AccountObjectsMethod{}).Handle(ctx, params)
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Invalid field 'sponsored', not boolean.", rpcErr.Message)
			assert.False(t, serviceCalled)
		})
	}
}

func TestAccountObjectsDeletionBlockerTypeIntersection(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	tests := []struct {
		name              string
		typePresent       bool
		typeValue         any
		wantServiceFilter []entry.Type
		wantObjectTypes   []string
	}{
		{
			name: "no type returns the blocker set including Sponsorship",
			wantServiceFilter: []entry.Type{
				entry.TypeCheck, entry.TypeEscrow, entry.TypeNFTokenPage, entry.TypePayChannel,
				entry.TypeRippleState, entry.TypeXChainOwnedClaimID, entry.TypeXChainOwnedCreateAccountClaimID,
				entry.TypeBridge, entry.TypeMPTokenIssuance, entry.TypeMPToken, entry.TypePermissionedDomain,
				entry.TypeVault, entry.TypeSponsorship, entry.TypeTransactionProposal,
			},
			wantObjectTypes: []string{"Check", "Vault", "Sponsorship"},
		},
		{
			name:              "exact RPC name intersects blocker set",
			typePresent:       true,
			typeValue:         "check",
			wantServiceFilter: []entry.Type{entry.TypeCheck},
			wantObjectTypes:   []string{"Check"},
		},
		{
			name:              "NUL suffix is truncated before blocker comparison",
			typePresent:       true,
			typeValue:         "check\x00x",
			wantServiceFilter: []entry.Type{entry.TypeCheck},
			wantObjectTypes:   []string{"Check"},
		},
		{
			name:              "canonical name bypasses validation but intersects to empty",
			typePresent:       true,
			typeValue:         "Check",
			wantServiceFilter: []entry.Type{},
			wantObjectTypes:   []string{},
		},
		{
			name:              "non-blocker RPC name intersects to empty",
			typePresent:       true,
			typeValue:         "offer",
			wantServiceFilter: []entry.Type{},
			wantObjectTypes:   []string{},
		},
		{
			name:              "unknown type bypasses validation and intersects to empty",
			typePresent:       true,
			typeValue:         "unknown",
			wantServiceFilter: []entry.Type{},
			wantObjectTypes:   []string{},
		},
		{
			name:              "non-string type bypasses validation and intersects to empty",
			typePresent:       true,
			typeValue:         1,
			wantServiceFilter: []entry.Type{},
			wantObjectTypes:   []string{},
		},
		{
			name:              "null type bypasses validation and intersects to empty",
			typePresent:       true,
			typeValue:         nil,
			wantServiceFilter: []entry.Type{},
			wantObjectTypes:   []string{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newAccountObjectsMock()
			var capturedType []entry.Type
			mock.getAccountObjectsFn = func(account string, _ string, objectType []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
				capturedType = objectType
				return &types.AccountObjectsResult{
					Account: account,
					AccountObjects: filterAccountObjectItems([]types.AccountObjectItem{
						{Index: "01", LedgerEntryType: "Check", Data: []byte{0xff}},
						{Index: "02", LedgerEntryType: "Vault", Data: []byte{0xff}},
						{Index: "03", LedgerEntryType: "Offer", Data: []byte{0xff}},
						{Index: "04", LedgerEntryType: "Loan", Data: []byte{0xff}},
						{Index: "05", LedgerEntryType: "LoanBroker", Data: []byte{0xff}},
						{Index: "06", LedgerEntryType: "Sponsorship", Data: []byte{0xff}},
					}, objectType),
					LedgerIndex: 2,
					Validated:   true,
					Marker:      "next",
				}, nil
			}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newAccountObjectsTestServices(mock),
			}

			request := map[string]any{
				"account":                account,
				"deletion_blockers_only": true,
			}
			if test.typePresent {
				request["type"] = test.typeValue
			}
			params, err := json.Marshal(request)
			require.NoError(t, err)

			result, rpcErr := (&handlers.AccountObjectsMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr)
			require.NotNil(t, capturedType)
			assert.ElementsMatch(t, test.wantServiceFilter, capturedType)

			response := result.(map[string]any)
			objects := response["account_objects"].([]map[string]any)
			objectTypes := make([]string, 0, len(objects))
			for _, object := range objects {
				objectTypes = append(objectTypes, object["LedgerEntryType"].(string))
			}
			assert.Equal(t, test.wantObjectTypes, objectTypes)
			assert.Equal(t, "next", response["marker"])
		})
	}
}

// Test: Pagination with limit and marker
// Based on rippled AccountObjects_test.cpp testUnsteppedThenStepped()

func TestAccountObjectsPagination(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	t.Run("limit parameter is forwarded to service layer", func(t *testing.T) {
		var capturedLimit uint32
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, limit uint32, _ string) (*types.AccountObjectsResult, error) {
			capturedLimit = limit
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   10,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		assert.Equal(t, uint32(10), capturedLimit)
	})

	marker := strings.Repeat("D", 64) + "," + strings.Repeat("E", 64)
	t.Run("limit=1 returns single object with marker for more", func(t *testing.T) {
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, limit uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account: account,
				AccountObjects: []types.AccountObjectItem{
					{
						Index:           "ABC123",
						LedgerEntryType: "Offer",
						Data:            []byte{},
					},
				},
				LedgerIndex: 2,
				Validated:   true,
				Marker:      marker,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   1,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		objs := resp["account_objects"].([]any)
		assert.Len(t, objs, 1, "Should return exactly 1 object with limit=1")
		assert.Equal(t, marker, resp["marker"], "Marker should be present when more pages exist")
	})

	t.Run("last page has no marker", func(t *testing.T) {
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, limit uint32, _ string) (*types.AccountObjectsResult, error) {
			return &types.AccountObjectsResult{
				Account: account,
				AccountObjects: []types.AccountObjectItem{
					{
						Index:           "LAST_OBJ",
						LedgerEntryType: "Offer",
						Data:            []byte{},
					},
				},
				LedgerIndex: 2,
				Validated:   true,
				Marker:      "", // no more pages
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
			"limit":   1,
			"marker":  marker,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)

		resultJSON, err := json.Marshal(result)
		require.NoError(t, err)
		var resp map[string]any
		err = json.Unmarshal(resultJSON, &resp)
		require.NoError(t, err)

		_, hasMarker := resp["marker"]
		assert.False(t, hasMarker, "Last page should not have a marker")
	})

	t.Run("default limit when none specified", func(t *testing.T) {
		var capturedLimit uint32
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, limit uint32, _ string) (*types.AccountObjectsResult, error) {
			capturedLimit = limit
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    2,
				Validated:      true,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		// When no limit is specified, ClampLimit returns the default (200)
		assert.Equal(t, uint32(200), capturedLimit)
	})
}

func TestAccountObjectsMarkerCheckedBeforeSponsored(t *testing.T) {
	mock := newAccountObjectsMock()
	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newAccountObjectsTestServices(mock),
	}
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	key := strings.Repeat("D", 64)

	for _, marker := range []string{"", "0", ",0", "0,", key, "zz,zz", key + "," + key[:63], "0,0,0"} {
		for _, extra := range []string{"", `,"sponsored":"x"`, `,"sponsored":null`, `,"sponsored":1`} {
			input := `{"account":"` + account + `","marker":"` + marker + `"` + extra + `}`
			t.Run(input, func(t *testing.T) {
				mock.getAccountObjectsFn = func(_ string, _ string, _ []entry.Type, _ uint32, marker string) (*types.AccountObjectsResult, error) {
					t.Fatalf("service reached with marker %q", marker)
					return nil, nil
				}

				result, rpcErr := method.Handle(ctx, json.RawMessage(input))
				assert.Nil(t, result)
				require.NotNil(t, rpcErr)
				assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
				assert.Equal(t, "Invalid field 'marker'.", rpcErr.Message)
			})
		}
	}

	for _, marker := range []string{"0,0", key + ",0", "0," + strings.ToLower(key), key + "," + key} {
		t.Run("accepted "+marker, func(t *testing.T) {
			var forwarded string
			mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, marker string) (*types.AccountObjectsResult, error) {
				forwarded = marker
				return &types.AccountObjectsResult{Account: account, LedgerIndex: 2, Validated: true}, nil
			}

			input := `{"account":"` + account + `","marker":"` + marker + `"}`
			result, rpcErr := method.Handle(ctx, json.RawMessage(input))
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
			assert.Equal(t, marker, forwarded)
		})
	}

	t.Run("type NUL suffix still validates an empty marker", func(t *testing.T) {
		mock.getAccountObjectsFn = func(_ string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			t.Fatal("service reached with an invalid marker")
			return nil, nil
		}

		input := `{"account":"` + account + `","type":"offer\u0000x","marker":""}`
		result, rpcErr := method.Handle(ctx, json.RawMessage(input))
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'marker'.", rpcErr.Message)
	})

	t.Run("marker ends at NUL", func(t *testing.T) {
		var forwarded string
		mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, marker string) (*types.AccountObjectsResult, error) {
			forwarded = marker
			return &types.AccountObjectsResult{Account: account, LedgerIndex: 2, Validated: true}, nil
		}

		input := `{"account":"` + account + `","marker":"` + key + "," + key + `\u0000junk"}`
		result, rpcErr := method.Handle(ctx, json.RawMessage(input))
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
		assert.Equal(t, key+","+key, forwarded)
	})
}

// Test: Ledger specification
// Based on rippled's ledger specifier behavior

func TestAccountObjectsLedgerSpecification(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	tests := []struct {
		name              string
		ledgerIndex       any
		expectLedgerIndex string
	}{
		{"validated", "validated", "2"},
		{"current", "current", "3"},
		{"closed", "closed", "2"},
		{"integer", 2, "2"},
	}

	for _, tc := range tests {
		t.Run("ledger_index_"+tc.name, func(t *testing.T) {
			var capturedLedgerIndex string
			mock.getAccountObjectsFn = func(account string, li string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
				capturedLedgerIndex = li
				return &types.AccountObjectsResult{
					Account:        account,
					AccountObjects: []types.AccountObjectItem{},
					LedgerIndex:    2,
					Validated:      true,
				}, nil
			}

			params := map[string]any{
				"account":      validAccount,
				"ledger_index": tc.ledgerIndex,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no error for ledger_index=%v", tc.ledgerIndex)
			assert.Equal(t, tc.expectLedgerIndex, capturedLedgerIndex,
				"Ledger index should be forwarded correctly")
		})
	}

	t.Run("default ledger_index is current when not specified", func(t *testing.T) {
		var capturedLedgerIndex string
		mock.getAccountObjectsFn = func(account string, li string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
			capturedLedgerIndex = li
			return &types.AccountObjectsResult{
				Account:        account,
				AccountObjects: []types.AccountObjectItem{},
				LedgerIndex:    3,
				Validated:      false,
			}, nil
		}

		params := map[string]any{
			"account": validAccount,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		assert.Equal(t, "3", capturedLedgerIndex,
			"Default ledger_index should pin the current ledger sequence")
	})

	t.Run("ledger not found returns ledger not found error", func(t *testing.T) {
		mock.getAccountObjectsFn = func(string, string, []entry.Type, uint32, string) (*types.AccountObjectsResult, error) {
			return nil, errors.New("ledger not found")
		}

		params := map[string]any{
			"account":      validAccount,
			"ledger_index": 999999,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcLGR_NOT_FOUND, rpcErr.Code)
	})
}

// Test: Service unavailable / nil ledger

func TestAccountObjectsServiceUnavailable(t *testing.T) {
	method := &handlers.AccountObjectsMethod{}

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

	t.Run("Ledger is nil", func(t *testing.T) {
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

// Test: Method metadata

func TestAccountObjectsMethodMetadata(t *testing.T) {
	method := &handlers.AccountObjectsMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"account_objects should be accessible to guests")
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// Test: Invalid account types (expanded)
// Based on rippled AccountObjects_test.cpp testInvalidAccountParam lambda

func TestAccountObjectsInvalidAccountTypes(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	invalidParams := []struct {
		name  string
		value any
	}{
		{"integer", 1},
		{"float", 1.1},
		{"boolean true", true},
		{"boolean false", false},
		{"null", nil},
		{"empty object", map[string]any{}},
		{"non-empty object", map[string]any{"key": "value"}},
		{"empty array", []any{}},
		{"non-empty array", []any{"value1", "value2"}},
		{"negative integer", -1},
		{"zero", 0},
		{"large integer", 9999999999999},
	}

	for _, tc := range invalidParams {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"account": tc.value,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for invalid account type")
			require.NotNil(t, rpcErr, "Expected RPC error for invalid account type")
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code,
				"Expected invalidParams error code for type: %s", tc.name)
		})
	}
}

// Test: Malformed address formats
// Based on rippled AccountObjects_test.cpp malformed account tests

func TestAccountObjectsMalformedAddresses(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	malformedAddresses := []struct {
		name    string
		address string
	}{
		{"node public key format", "n94JNrQYkDrpt62bbSR7nVEhdyAvcJXRAsjEkFYyqRkh9SUTYEqV"},
		{"seed string", "foo"},
		{"short string", "r"},
		{"too short address", "rHb9CJAWyB4rj91VRWn96DkukG"},
		{"too long address", "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyThExtraChars"},
		{"invalid characters", "rHb9CJAWyB4rj91VRWn96DkukG4bwdty!@"},
		{"lowercase prefix", "rhb9cjAWyB4rj91VRWn96DkukG4bwdtyTh"},
		{"numeric only", "12345678901234567890123456789012345"},
	}

	for _, tc := range malformedAddresses {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"account": tc.address,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for malformed address")
			require.NotNil(t, rpcErr, "Expected RPC error for malformed address")
			// rippled returns rpcACT_MALFORMED (code 35) for malformed addresses
			assert.Equal(t, rpcerrors.RpcACT_MALFORMED, rpcErr.Code,
				"Expected actMalformed error for malformed address: %s", tc.address)
		})
	}

	t.Run("empty string is malformed", func(t *testing.T) {
		params := map[string]any{
			"account": "",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcACT_MALFORMED, rpcErr.Code)
	})
}

// Test: Service error propagation
// Based on rippled error semantics for account_objects

func TestAccountObjectsServiceErrors(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	t.Run("account not found error", func(t *testing.T) {
		mock.getAccountObjectsFn = func(string, string, []entry.Type, uint32, string) (*types.AccountObjectsResult, error) {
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
		assert.Equal(t, rpcerrors.RpcACT_NOT_FOUND, rpcErr.Code)
		assert.Contains(t, rpcErr.Message, "Account not found.")
	})

	t.Run("generic service error returns internal error", func(t *testing.T) {
		mock.getAccountObjectsFn = func(string, string, []entry.Type, uint32, string) (*types.AccountObjectsResult, error) {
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
}

// Test: Account field returned matches request account
// Based on rippled – response account should echo the request account

func TestAccountObjectsAccountEcho(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
		return &types.AccountObjectsResult{
			Account:        account,
			AccountObjects: []types.AccountObjectItem{},
			LedgerIndex:    2,
			Validated:      true,
		}, nil
	}

	params := map[string]any{
		"account": validAccount,
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	assert.Equal(t, validAccount, resp["account"],
		"Response account should echo the request account")
}

// Test: Multiple API versions

func TestAccountObjectsApiVersions(t *testing.T) {
	mock := newAccountObjectsMock()
	services := newAccountObjectsTestServices(mock)

	method := &handlers.AccountObjectsMethod{}
	validAccount := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	mock.getAccountObjectsFn = func(account string, _ string, _ []entry.Type, _ uint32, _ string) (*types.AccountObjectsResult, error) {
		return &types.AccountObjectsResult{
			Account:        account,
			AccountObjects: []types.AccountObjectItem{},
			LedgerIndex:    2,
			Validated:      true,
		}, nil
	}

	versions := []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3}

	for _, version := range versions {
		t.Run("api_version_"+string(rune('0'+version)), func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: version,
				Services:   services,
			}

			params := map[string]any{
				"account": validAccount,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no error for API version %d", version)
			require.NotNil(t, result, "Expected result for API version %d", version)
		})
	}
}
