package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockLedgerEntryService implements LedgerService for ledger_entry testing
type mockLedgerEntryService struct {
	mockLedgerService
	ledgerEntryResult *types.LedgerEntryResult
	ledgerEntryErr    error
	lastRequestedKey  [32]byte
	lastLedgerIndex   string
}

func newMockLedgerEntryService() *mockLedgerEntryService {
	return &mockLedgerEntryService{
		mockLedgerService: mockLedgerService{
			currentLedgerIndex:   3,
			closedLedgerIndex:    2,
			validatedLedgerIndex: 2,
			standalone:           true,
			serverInfo: types.LedgerServerInfo{
				Standalone:         true,
				OpenLedgerSeq:      3,
				ClosedLedgerSeq:    2,
				ValidatedLedgerSeq: 2,
				CompleteLedgers:    "1-2",
			},
		},
	}
}

func (m *mockLedgerEntryService) GetLedgerEntry(_ context.Context, entryKey [32]byte, ledgerIndex string) (*types.LedgerEntryResult, error) {
	m.lastRequestedKey = entryKey
	m.lastLedgerIndex = ledgerIndex
	if m.ledgerEntryErr != nil {
		return nil, m.ledgerEntryErr
	}
	if m.ledgerEntryResult != nil {
		return m.ledgerEntryResult, nil
	}
	// Default result. The node deliberately omits LedgerEntryType so the naive
	// "any key returns this node" stub does not spuriously trip the 3.0.0
	// unexpectedLedgerType check in tests that only exercise key derivation.
	// Type-match behaviour is covered by dedicated tests that set an explicit
	// LedgerEntryType.
	return &types.LedgerEntryResult{
		Index:       hex.EncodeToString(entryKey[:]),
		LedgerIndex: m.validatedLedgerIndex,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B, 0x0D, 0x85, 0x15, 0xD3, 0xEA, 0xAE, 0x1E, 0x74, 0xB2, 0x9A, 0x95, 0x80, 0x43, 0x46, 0xC4, 0x91, 0xEE, 0x1A, 0x95, 0xBF, 0x25, 0xE4, 0xAA, 0xB8, 0x54, 0xA6, 0xA6, 0x52},
		Node:        []byte(`{"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
		Validated:   true,
	}, nil
}

func (m *mockLedgerEntryService) GetLedgerBySequence(sequence uint32) (types.LedgerReader, error) {
	return &mockLedgerReader{
		seq:       sequence,
		hash:      [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		closed:    sequence != m.currentLedgerIndex,
		validated: sequence <= m.validatedLedgerIndex,
	}, nil
}

func (m *mockLedgerEntryService) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	return &mockLedgerReader{
		seq:       m.validatedLedgerIndex,
		hash:      hash,
		closed:    true,
		validated: true,
	}, nil
}

// newLedgerEntryTestServices builds a per-test ServiceContainer wrapping mock.
func newLedgerEntryTestServices(mock *mockLedgerEntryService) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{
		Ledger: mock,
	})
}

// Direct Index Lookup Tests

// TestLedgerEntryDirectIndexLookup tests direct index lookup (256-bit hex)
// Based on rippled LedgerEntry_test.cpp testLedgerEntryInvalid() and testLedgerEntryAccountRoot()
func TestLedgerEntryDirectIndexLookup(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Valid 256-bit hex index - success",
			params: map[string]any{
				"index":        validIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "Balance": "10000000000"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "validated")
				assert.Contains(t, resp, "node")
				assert.Equal(t, validIndex, resp["index"])
				assert.Equal(t, true, resp["validated"])
			},
		},
		{
			name: "Request index with binary=true",
			params: map[string]any{
				"index":        validIndex,
				"binary":       true,
				"ledger_index": "validated",
			},
			setupMock: func() {
				nodeBinary := "1100612200800000240000000425000000032D00000000559CE54C3B934E473A995B477E92EC229F99CED5B62BF4D2ACE4DC42719103AE2F6240000002540BE4008114AE123A8556F3CF91154711376AFB0F894F832B3D"
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					NodeBinary:  nodeBinary,
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "node_binary")
			},
		},
		{
			name: "Invalid hex format - too short",
			params: map[string]any{
				"index":        "A33EC6BB85FB5674074C4A3A43373BB17645308F",
				"ledger_index": "validated",
			},
			expectError:   true,
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name: "Invalid hex format - contains non-hex chars",
			params: map[string]any{
				"index":        "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B21GH",
				"ledger_index": "validated",
			},
			expectError:   true,
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name: "Entry not found",
			params: map[string]any{
				"index":        validIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError,
						"Error message should contain: %s", tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Check Entry Tests

// TestLedgerEntryCheck tests check lookup by check ID
// Based on rippled LedgerEntry_test.cpp testLedgerEntryCheck()
func TestLedgerEntryCheck(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	checkIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request check by ID - success",
			params: map[string]any{
				"check":        checkIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       checkIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "Check", "SendMax": "100000000"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
			},
		},
		{
			name: "Invalid check - too short hex",
			params: map[string]any{
				"check":        "A33EC6BB85FB5674",
				"ledger_index": "validated",
			},
			expectError:   true,
			expectedError: "Invalid field 'check', not hex string or object.",
		},
		{
			name: "Check entry not found",
			params: map[string]any{
				"check":        checkIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Payment Channel Entry Tests

// TestLedgerEntryPaymentChannel tests payment_channel lookup by channel ID
// Based on rippled LedgerEntry_test.cpp testLedgerEntryPayChan()
func TestLedgerEntryPaymentChannel(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	payChanIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request payment channel by index - success",
			params: map[string]any{
				"payment_channel": payChanIndex,
				"ledger_index":    "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       payChanIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "PayChannel", "Amount": "57000000", "Balance": "0", "SettleDelay": 18}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
			},
		},
		{
			name: "Invalid payment_channel - too short",
			params: map[string]any{
				"payment_channel": "A33EC6BB",
				"ledger_index":    "validated",
			},
			expectError:   true,
			expectedError: "Invalid field 'payment_channel', not hex string or object.",
		},
		{
			name: "Payment channel not found",
			params: map[string]any{
				"payment_channel": "4BC50C9B0D8515D3EAAE1E74B29A95804346C491EE1A95BF25E4AAB854A6A652",
				"ledger_index":    "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Directory Entry Tests

// TestLedgerEntryDirectory tests directory lookup by directory index
// Based on rippled LedgerEntry_test.cpp testLedgerEntryDirectory()
// Note: Current implementation only supports lookup by direct index string, not by owner/dir_root objects
func TestLedgerEntryDirectory(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	dirRootIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Locate directory by index - success",
			params: map[string]any{
				"directory":    dirRootIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       dirRootIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "DirectoryNode", "Indexes": []}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
			},
		},
		{
			name: "Invalid directory - too short hex",
			params: map[string]any{
				"directory":    "A33EC6BB85FB56",
				"ledger_index": "validated",
			},
			expectError:   true,
			expectedError: "Invalid field 'directory', not hex string or object.",
		},
		{
			name: "Directory not found",
			params: map[string]any{
				"directory":    dirRootIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// NFT Page Entry Tests

// TestLedgerEntryNFTPage tests NFT page lookup by page index
func TestLedgerEntryNFTPage(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	nftPageIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request NFT page by index - success",
			params: map[string]any{
				"nft_page":     nftPageIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       nftPageIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "NFTokenPage", "NFTokens": []}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
			},
		},
		{
			name: "Invalid NFT page index - not hex",
			params: map[string]any{
				"nft_page":     "not-a-hex-string",
				"ledger_index": "validated",
			},
			expectError:   true,
			expectedError: "Invalid field 'nft_page', not hex string.",
		},
		{
			name: "NFT page not found",
			params: map[string]any{
				"nft_page":     "B33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Error Cases - Missing Entry Type

// TestLedgerEntryMissingEntryType tests error when no entry type is specified
func TestLedgerEntryMissingEntryType(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion2,
		Services:   services,
	}

	tests := []struct {
		name   string
		params map[string]any
	}{
		{
			name:   "Empty params - must specify object type",
			params: map[string]any{},
		},
		{
			name: "Only ledger_index specified - must specify object type",
			params: map[string]any{
				"ledger_index": "validated",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for error case")
			require.NotNil(t, rpcErr, "Expected RPC error")
			assert.Equal(t, "invalidParams", rpcErr.ErrorString)
			assert.Equal(t, "No ledger_entry params provided.", rpcErr.Message)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		})
	}

	t.Run("API v1 preserves lookup metadata", func(t *testing.T) {
		v1ctx := *ctx
		v1ctx.ApiVersion = types.ApiVersion1
		result, rpcErr := method.Handle(&v1ctx, json.RawMessage(`{"ledger_index":"validated"}`))
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "unknownOption", rpcErr.ErrorString)
		assert.Equal(t, uint32(2), rpcErr.Extra["ledger_index"])
		assert.Equal(t, true, rpcErr.Extra["validated"])
		assert.Contains(t, rpcErr.Extra, "ledger_hash")
	})
}

// Ledger Specification Tests

// TestLedgerEntryLedgerSpecification tests different ledger index specifications
// Based on rippled ledger specification behavior
func TestLedgerEntryLedgerSpecification(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name         string
		params       map[string]any
		setupMock    func()
		expectError  bool
		validateResp func(t *testing.T, resp map[string]any)
	}{
		{
			name: "ledger_index: validated",
			params: map[string]any{
				"index":        validIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Equal(t, true, resp["validated"])
			},
		},
		{
			name: "ledger_index: current",
			params: map[string]any{
				"index":        validIndex,
				"ledger_index": "current",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 3,
					LedgerHash:  [32]byte{0x5B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					Validated:   false,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Equal(t, float64(3), resp["ledger_current_index"])
				assert.NotContains(t, resp, "ledger_hash")
				assert.NotContains(t, resp, "ledger_index")
			},
		},
		{
			name: "ledger_index: closed",
			params: map[string]any{
				"index":        validIndex,
				"ledger_index": "closed",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
		},
		{
			name: "ledger_index: integer sequence number",
			params: map[string]any{
				"index":        validIndex,
				"ledger_index": 2,
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				ledgerIndex := resp["ledger_index"]
				switch v := ledgerIndex.(type) {
				case float64:
					assert.Equal(t, float64(2), v)
				case uint32:
					assert.Equal(t, uint32(2), v)
				case int:
					assert.Equal(t, 2, v)
				}
			},
		},
		{
			name: "ledger_hash: valid hash",
			params: map[string]any{
				"index":       validIndex,
				"ledger_hash": "4BC50C9B0D8515D3EAAE1E74B29A95804346C491EE1A95BF25E4AAB854A6A652",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B, 0x0D, 0x85, 0x15, 0xD3, 0xEA, 0xAE, 0x1E, 0x74, 0xB2, 0x9A, 0x95, 0x80, 0x43, 0x46, 0xC4, 0x91, 0xEE, 0x1A, 0x95, 0xBF, 0x25, 0xE4, 0xAA, 0xB8, 0x54, 0xA6, 0xA6, 0x52},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "ledger_hash")
			},
		},
		{
			name: "Default ledger_index when not specified",
			params: map[string]any{
				"index": validIndex,
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       validIndex,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Equal(t, "current", mock.lastLedgerIndex)
				assert.Contains(t, resp, "index")
				assert.Equal(t, float64(3), resp["ledger_current_index"])
				assert.NotContains(t, resp, "ledger_hash")
				assert.NotContains(t, resp, "ledger_index")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error")
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Response Format Tests

// TestLedgerEntryResponseFields tests that the response contains expected fields
func TestLedgerEntryResponseFields(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	t.Run("Response contains required fields", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       validIndex,
			LedgerIndex: 2,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B, 0x0D, 0x85, 0x15, 0xD3, 0xEA, 0xAE, 0x1E, 0x74, 0xB2, 0x9A, 0x95, 0x80, 0x43, 0x46, 0xC4, 0x91, 0xEE, 0x1A, 0x95, 0xBF, 0x25, 0xE4, 0xAA, 0xB8, 0x54, 0xA6, 0xA6, 0x52},
			Node:        []byte(`{"LedgerEntryType": "AccountRoot", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "Balance": "10000000000"}`),
			Validated:   true,
		}
		mock.ledgerEntryErr = nil

		params := map[string]any{
			"index":        validIndex,
			"ledger_index": "validated",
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

		// Check required response fields per rippled spec
		assert.Contains(t, resp, "index", "Response should contain 'index' field")
		assert.Contains(t, resp, "ledger_hash", "Response should contain 'ledger_hash' field")
		assert.Contains(t, resp, "ledger_index", "Response should contain 'ledger_index' field")
		assert.Contains(t, resp, "validated", "Response should contain 'validated' field")
		assert.Contains(t, resp, "node", "Response should contain 'node' field when binary=false")
	})

	t.Run("Binary format includes node_binary", func(t *testing.T) {
		nodeBinary := "1100612200800000240000000425000000032D00000000559CE54C3B934E473A995B477E92EC229F99CED5B62BF4D2ACE4DC42719103AE2F6240000002540BE4008114AE123A8556F3CF91154711376AFB0F894F832B3D"
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       validIndex,
			LedgerIndex: 2,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
			Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
			NodeBinary:  nodeBinary,
			Validated:   true,
		}
		mock.ledgerEntryErr = nil

		params := map[string]any{
			"index":        validIndex,
			"binary":       true,
			"ledger_index": "validated",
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

		// Check for node_binary field when binary=true
		assert.Contains(t, resp, "node_binary", "Response should contain 'node_binary' when binary=true")
		assert.Equal(t, nodeBinary, resp["node_binary"])
	})
}

// Service Unavailability Tests

// TestLedgerEntryServiceUnavailable tests behavior when ledger service is not available
func TestLedgerEntryServiceUnavailable(t *testing.T) {
	method := &handlers.LedgerEntryMethod{}

	t.Run("Services is nil", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   nil,
		}

		params := map[string]any{
			"index": "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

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

		params := map[string]any{
			"index": "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})
}

// Method Metadata Tests

// TestLedgerEntryMethodMetadata tests the method's metadata functions
func TestLedgerEntryMethodMetadata(t *testing.T) {
	method := &handlers.LedgerEntryMethod{}

	t.Run("RequiredRole should be Guest", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"ledger_entry should be accessible to guests")
	})

	t.Run("SupportedApiVersions includes all versions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// TestLedgerEntryTypePriority verifies that multiple selectors are rejected.
func TestLedgerEntryTypePriority(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	indexValue := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"
	checkValue := "B33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	t.Run("Index and check conflict", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       indexValue,
			LedgerIndex: 2,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
			Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
			Validated:   true,
		}
		mock.ledgerEntryErr = nil

		params := map[string]any{
			"index":        indexValue,
			"check":        checkValue,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "invalidParams", rpcErr.ErrorString)
		assert.Equal(t, "Too many fields provided.", rpcErr.Message)
	})
}

// Not Implemented Entry Types - Document Expected Behavior

// TestLedgerEntryNotImplementedTypes documents entry types that are defined but not fully implemented
// TestLedgerEntryImplementedTypes tests that keylet-based lookups now work
// The mock returns a default result for any keylet, so these should succeed.
func TestLedgerEntryImplementedTypes(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("account_root by address", func(t *testing.T) {
		params := map[string]any{
			"account_root": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		// Mock returns a default result for any key
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("offer by account and seq", func(t *testing.T) {
		params := map[string]any{
			"offer": map[string]any{
				"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"seq":     5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("escrow by owner and seq", func(t *testing.T) {
		params := map[string]any{
			"escrow": map[string]any{
				"owner": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"seq":   5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("ticket by account and ticket_seq", func(t *testing.T) {
		params := map[string]any{
			"ticket": map[string]any{
				"account":    "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"ticket_seq": 5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("directory by owner", func(t *testing.T) {
		params := map[string]any{
			"directory": map[string]any{
				"owner": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// Invalid Parameters Tests

// TestLedgerEntryInvalidParameters tests various invalid parameter scenarios
func TestLedgerEntryInvalidParameters(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		params        map[string]any
		expectedError string
	}{
		{
			name: "Index with empty hex string",
			params: map[string]any{
				"index": "",
			},
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name: "Index with non-hex characters",
			params: map[string]any{
				"index": "ZZZEC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			},
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name: "Check with wrong length",
			params: map[string]any{
				"check": "A33EC6BB85FB5674",
			},
			expectedError: "Invalid field 'check', not hex string or object.",
		},
		{
			name: "Payment channel with invalid hex",
			params: map[string]any{
				"payment_channel": "not-valid-hex-at-all",
			},
			expectedError: "Invalid field 'payment_channel', not hex string or object.",
		},
		{
			name: "Directory with invalid hex",
			params: map[string]any{
				"directory": "invalid-directory-hex",
			},
			expectedError: "Invalid field 'directory', not hex string or object.",
		},
		{
			name: "NFT page with wrong length",
			params: map[string]any{
				"nft_page": "A33EC6BB",
			},
			expectedError: "Invalid field 'nft_page', not hex string.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for invalid parameters")
			require.NotNil(t, rpcErr, "Expected RPC error for invalid parameters")
			assert.Contains(t, rpcErr.Message, tc.expectedError)
		})
	}
}

func TestLedgerEntryMalformedIndexMatchesRippled(t *testing.T) {
	mock := newMockLedgerEntryService()
	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newLedgerEntryTestServices(mock),
	}

	_, rpcErr := method.Handle(ctx, json.RawMessage(`{"index":"xyz"}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "malformedRequest", rpcErr.ErrorString)
	assert.Equal(t, "Invalid field 'index', not hex string.", rpcErr.Message)
}

// Entry Not Found Error Code Test

// TestLedgerEntryNotFoundErrorCode tests that entry not found returns correct error code
func TestLedgerEntryNotFoundErrorCode(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound

	params := map[string]any{
		"index":        "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
		"ledger_index": "validated",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcENTRY_NOT_FOUND, rpcErr.Code, "ledger_entry returns rpcENTRY_NOT_FOUND (98) in rippled 3.0.0")
	assert.Equal(t, "entryNotFound", rpcErr.ErrorString)
	assert.Equal(t, "Entry not found.", rpcErr.Message)
}

// TestLedgerEntryV3IndexShortcuts pins the API v3 fixed-object `index` string
// shortcuts (rippled 3.2.0 #5644): amendments/fee/nunl/hashes resolve to their
// well-known keylets under api_version 3, and are treated as (invalid) hex under
// v1/v2.
func TestLedgerEntryV3IndexShortcuts(t *testing.T) {
	shortcuts := []struct {
		name string
		key  [32]byte
	}{
		{"amendments", keylet.Amendments().Key},
		{"fee", keylet.Fees().Key},
		{"nunl", keylet.NegativeUNL().Key},
		{"hashes", keylet.LedgerHashes().Key},
	}
	for _, sc := range shortcuts {
		t.Run("v3 "+sc.name, func(t *testing.T) {
			mock := newMockLedgerEntryService()
			method := &handlers.LedgerEntryMethod{}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion3,
				Services:   newLedgerEntryTestServices(mock),
			}
			paramsJSON, _ := json.Marshal(map[string]any{"index": sc.name, "ledger_index": "validated"})
			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			assert.Equal(t, sc.key, mock.lastRequestedKey,
				"%q shortcut must resolve to its fixed keylet", sc.name)
		})
		t.Run("v2 rejects "+sc.name, func(t *testing.T) {
			mock := newMockLedgerEntryService()
			method := &handlers.LedgerEntryMethod{}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newLedgerEntryTestServices(mock),
			}
			paramsJSON, _ := json.Marshal(map[string]any{"index": sc.name, "ledger_index": "validated"})
			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr, "string shortcut is v3-only; v2 treats it as a bad hex index")
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		})
	}
}

func TestLedgerEntryFixedLocationSelectors(t *testing.T) {
	mock := newMockLedgerEntryService()
	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newLedgerEntryTestServices(mock),
	}

	tests := []struct {
		field string
		key   [32]byte
	}{
		{"amendments", keylet.Amendments().Key},
		{"fee", keylet.Fees().Key},
		{"nunl", keylet.NegativeUNL().Key},
		{"hashes", keylet.LedgerHashes().Key},
	}
	for _, tc := range tests {
		t.Run(tc.field, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{tc.field: true})
			require.NoError(t, err)
			result, rpcErr := method.Handle(ctx, params)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
			assert.Equal(t, tc.key, mock.lastRequestedKey)
		})
	}

	t.Run("hashes sequence", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"hashes":65536}`))
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
		assert.Equal(t, keylet.LedgerHashesForSeq(65536).Key, mock.lastRequestedKey)
	})

	t.Run("multiple selectors precede ledger lookup", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"fee":true,"index":null,"ledger_hash":null}`))
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Too many fields provided.", rpcErr.Message)
	})
}

// TestLedgerEntryNotFoundReturnsIndex pins the rippled 3.2.0 change to return
// the computed index alongside entryNotFound, regardless of api version.
func TestLedgerEntryNotFoundReturnsIndex(t *testing.T) {
	mock := newMockLedgerEntryService()
	mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion2,
		Services:   newLedgerEntryTestServices(mock),
	}
	const idx = "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"
	paramsJSON, _ := json.Marshal(map[string]any{"index": idx, "ledger_index": "validated"})
	_, rpcErr := method.Handle(ctx, paramsJSON)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcENTRY_NOT_FOUND, rpcErr.Code)
	require.NotNil(t, rpcErr.Extra, "entryNotFound must carry the computed index")
	assert.Equal(t, idx, rpcErr.Extra["index"])
}

// AccountRoot Entry Tests

// TestLedgerEntryAccountRoot tests account_root lookup by address and by index
// Based on rippled LedgerEntry_test.cpp testLedgerEntryAccountRoot()
func TestLedgerEntryAccountRoot(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	accountRootIndex := "9CE54C3B934E473A995B477E92EC229F99CED5B62BF4D2ACE4DC42719103AE2F"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request account root by index - success",
			params: map[string]any{
				"index":        accountRootIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       accountRootIndex,
					LedgerIndex: 3,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "Balance": "10000000000"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, accountRootIndex, resp["index"])
			},
		},
		{
			name: "Request account root by index with binary=true",
			params: map[string]any{
				"index":        accountRootIndex,
				"binary":       true,
				"ledger_index": "validated",
			},
			setupMock: func() {
				nodeBinary := "1100612200800000240000000425000000032D00000000559CE54C3B934E473A995B477E92EC229F99CED5B62BF4D2ACE4DC42719103AE2F6240000002540BE4008114AE123A8556F3CF91154711376AFB0F894F832B3D"
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       accountRootIndex,
					LedgerIndex: 3,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
					NodeBinary:  nodeBinary,
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "node_binary")
			},
		},
		{
			name: "Account root not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Escrow Entry Tests

// TestLedgerEntryEscrow tests escrow lookup by owner+seq and by index
// Based on rippled LedgerEntry_test.cpp testLedgerEntryEscrow()
func TestLedgerEntryEscrow(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	escrowIndex := "DC5F3851D8A1AB622F957761E5963BC5BD439D5C24AC6AD7AC4523F0640A0BF5"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request escrow by index - success",
			params: map[string]any{
				"index":        escrowIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       escrowIndex,
					LedgerIndex: 4,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "Escrow", "Amount": "333000000", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, escrowIndex, resp["index"])
			},
		},
		{
			name: "Escrow not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Loan / LoanBroker Entry Tests

// TestLedgerEntryLoan covers the object-form loan selector
// { loan_broker_id, loan_seq }, its hex-index equivalent, and the malformed
// field responses (including the 3.1.0 malformedBroker token).
func TestLedgerEntryLoan(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)
	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	brokerIDHex := "5233D68B4D44388F98559DE42903767803EFA7C1F8D01413FC16EE6B01403D6D"
	var brokerID [32]byte
	decoded, err := hex.DecodeString(brokerIDHex)
	require.NoError(t, err)
	copy(brokerID[:], decoded)
	const loanSeq = uint32(7)
	expectedKey := keylet.Loan(brokerID, loanSeq).Key
	expectedKeyHex := hex.EncodeToString(expectedKey[:])

	t.Run("object form resolves to keylet.Loan and returns the node", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       expectedKeyHex,
			LedgerIndex: 4,
			LedgerHash:  [32]byte{0x4B, 0xC5},
			Node:        []byte(`{"LedgerEntryType": "Loan", "Sequence": 7}`),
			Validated:   true,
		}
		params := map[string]any{
			"loan": map[string]any{
				"loan_broker_id": brokerIDHex,
				"loan_seq":       loanSeq,
			},
			"ledger_index": "validated",
		}
		result, rpcErr := handleLedgerEntry(t, method, ctx, params)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
		assert.Equal(t, expectedKey, mock.lastRequestedKey)
	})

	t.Run("hex form resolves to the same key as the object form", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:     expectedKeyHex,
			Node:      []byte(`{"LedgerEntryType": "Loan"}`),
			Validated: true,
		}
		params := map[string]any{"loan": expectedKeyHex, "ledger_index": "validated"}
		_, rpcErr := handleLedgerEntry(t, method, ctx, params)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedKey, mock.lastRequestedKey,
			"hex and object forms must resolve to the same key")
	})

	malformedCases := []struct {
		name    string
		loan    map[string]any
		token   string
		message string
	}{
		{
			name:    "loan_broker_id not hex yields malformedBroker",
			loan:    map[string]any{"loan_broker_id": "not-a-hash", "loan_seq": loanSeq},
			token:   "malformedBroker",
			message: "Invalid field 'loan_broker_id', not Hash256.",
		},
		{
			name:    "loan_broker_id missing yields malformedRequest",
			loan:    map[string]any{"loan_seq": loanSeq},
			token:   "malformedRequest",
			message: "Missing field 'loan_broker_id'.",
		},
		{
			name:    "loan_seq non-numeric yields malformedSeq",
			loan:    map[string]any{"loan_broker_id": brokerIDHex, "loan_seq": "abc"},
			token:   "malformedSeq",
			message: "Invalid field 'loan_seq', not number.",
		},
		{
			name:    "loan_seq negative yields malformedSeq",
			loan:    map[string]any{"loan_broker_id": brokerIDHex, "loan_seq": -1},
			token:   "malformedSeq",
			message: "Invalid field 'loan_seq', not number.",
		},
		{
			name:    "loan_seq missing yields malformedRequest",
			loan:    map[string]any{"loan_broker_id": brokerIDHex},
			token:   "malformedRequest",
			message: "Missing field 'loan_seq'.",
		},
	}
	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			params := map[string]any{"loan": tc.loan, "ledger_index": "validated"}
			result, rpcErr := handleLedgerEntry(t, method, ctx, params)
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.token, rpcErr.ErrorString)
			assert.Equal(t, tc.message, rpcErr.Message)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		})
	}

	t.Run("non-object non-hex loan yields malformedRequest", func(t *testing.T) {
		mock.ledgerEntryResult = nil
		params := map[string]any{"loan": "not-hex", "ledger_index": "validated"}
		result, rpcErr := handleLedgerEntry(t, method, ctx, params)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "malformedRequest", rpcErr.ErrorString)
		assert.Equal(t, "Invalid field 'loan', not hex string.", rpcErr.Message)
	})
}

// TestLedgerEntryLoanBroker covers the object-form loan_broker selector
// { owner, seq }, its hex-index equivalent, and the malformed field responses.
func TestLedgerEntryLoanBroker(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)
	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	const owner = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	_, ownerBytes, err := addresscodec.DecodeClassicAddressToAccountID(owner)
	require.NoError(t, err)
	var ownerID [20]byte
	copy(ownerID[:], ownerBytes)
	const seq = uint32(3)
	expectedKey := keylet.LoanBroker(ownerID, seq).Key
	expectedKeyHex := hex.EncodeToString(expectedKey[:])

	t.Run("object form resolves to keylet.LoanBroker and returns the node", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:     expectedKeyHex,
			Node:      []byte(`{"LedgerEntryType": "LoanBroker", "Sequence": 3}`),
			Validated: true,
		}
		params := map[string]any{
			"loan_broker":  map[string]any{"owner": owner, "seq": seq},
			"ledger_index": "validated",
		}
		result, rpcErr := handleLedgerEntry(t, method, ctx, params)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
		assert.Equal(t, expectedKey, mock.lastRequestedKey)
	})

	t.Run("hex form resolves to the same key as the object form", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:     expectedKeyHex,
			Node:      []byte(`{"LedgerEntryType": "LoanBroker"}`),
			Validated: true,
		}
		params := map[string]any{"loan_broker": expectedKeyHex, "ledger_index": "validated"}
		_, rpcErr := handleLedgerEntry(t, method, ctx, params)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedKey, mock.lastRequestedKey,
			"hex and object forms must resolve to the same key")
	})

	malformedCases := []struct {
		name    string
		broker  map[string]any
		token   string
		message string
	}{
		{
			name:    "owner not an account yields malformedOwner",
			broker:  map[string]any{"owner": "not-an-account", "seq": seq},
			token:   "malformedOwner",
			message: "Invalid field 'owner', not AccountID.",
		},
		{
			name:    "owner missing yields malformedRequest",
			broker:  map[string]any{"seq": seq},
			token:   "malformedRequest",
			message: "Missing field 'owner'.",
		},
		{
			name:    "seq non-numeric yields malformedSeq",
			broker:  map[string]any{"owner": owner, "seq": "abc"},
			token:   "malformedSeq",
			message: "Invalid field 'seq', not number.",
		},
		{
			name:    "seq missing yields malformedRequest",
			broker:  map[string]any{"owner": owner},
			token:   "malformedRequest",
			message: "Missing field 'seq'.",
		},
	}
	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			params := map[string]any{"loan_broker": tc.broker, "ledger_index": "validated"}
			result, rpcErr := handleLedgerEntry(t, method, ctx, params)
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.token, rpcErr.ErrorString)
			assert.Equal(t, tc.message, rpcErr.Message)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		})
	}
}

// handleLedgerEntry marshals params and dispatches them through the handler.
func handleLedgerEntry(t *testing.T, method *handlers.LedgerEntryMethod, ctx *types.RpcContext, params map[string]any) (any, *rpcerrors.RpcError) {
	t.Helper()
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)
	return method.Handle(ctx, paramsJSON)
}

// Offer Entry Tests

// TestLedgerEntryOffer tests offer lookup by account+seq and by index
// Based on rippled LedgerEntry_test.cpp testLedgerEntryOffer()
func TestLedgerEntryOffer(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	offerIndex := "E7D0EC33B0C2A0F2C9E16CCCA8E12F88F4F9CEFEC3D82C1E68F5B4CC4B3DEEEF"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request offer by index - success",
			params: map[string]any{
				"index":        offerIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       offerIndex,
					LedgerIndex: 4,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "Offer", "TakerGets": "322000000", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, offerIndex, resp["index"])
			},
		},
		{
			name: "Offer not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// RippleState (Trust Line) Entry Tests

// TestLedgerEntryRippleState tests trust line lookup by accounts+currency
// Based on rippled LedgerEntry_test.cpp testLedgerEntryRippleState()
func TestLedgerEntryRippleState(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	rippleStateIndex := "B7F9C5E1A8D4F2C3E6B9A8D7C5E4F3A2B1C9D8E7F6A5B4C3D2E1F0A9B8C7D6E5"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request ripple_state by index - success",
			params: map[string]any{
				"index":        rippleStateIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       rippleStateIndex,
					LedgerIndex: 5,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "RippleState", "Balance": {"value": "-97", "currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji"}, "HighLimit": {"value": "999", "currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, rippleStateIndex, resp["index"])
			},
		},
		{
			name: "RippleState not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Ticket Entry Tests

// TestLedgerEntryTicket tests ticket lookup by account+ticket_seq and by index
// Based on rippled LedgerEntry_test.cpp testLedgerEntryTicket()
func TestLedgerEntryTicket(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	ticketIndex := "C8D2A5E4B7F1C3D6E9A8B7C5D4E3F2A1B9C8D7E6F5A4B3C2D1E0F9A8B7C6D5E4"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request ticket by index - success",
			params: map[string]any{
				"index":        ticketIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       ticketIndex,
					LedgerIndex: 4,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "Ticket", "TicketSequence": 4, "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, ticketIndex, resp["index"])
			},
		},
		{
			name: "Ticket not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// DepositPreauth Entry Tests

// TestLedgerEntryDepositPreauth tests deposit_preauth lookup by owner+authorized and by index
// Based on rippled LedgerEntry_test.cpp testLedgerEntryDepositPreauth()
func TestLedgerEntryDepositPreauth(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	depositPreauthIndex := "F1E2D3C4B5A6978869504132B4C5D6E7F8A9B0C1D2E3F4A5B6C7D8E9F0A1B2C3"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request deposit_preauth by index - success",
			params: map[string]any{
				"index":        depositPreauthIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       depositPreauthIndex,
					LedgerIndex: 4,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "DepositPreauth", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "Authorize": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, depositPreauthIndex, resp["index"])
			},
		},
		{
			name: "DepositPreauth not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// AMM Entry Tests

// TestLedgerEntryAMM tests AMM lookup by asset+asset2 and by index
// Based on rippled AMM ledger entry tests
func TestLedgerEntryAMM(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	ammIndex := "A1B2C3D4E5F6A7B8C9D0E1F2A3B4C5D6E7F8A9B0C1D2E3F4A5B6C7D8E9F0A1B2"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		validateResp  func(t *testing.T, resp map[string]any)
	}{
		{
			name: "Request AMM by index - success",
			params: map[string]any{
				"index":        ammIndex,
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       ammIndex,
					LedgerIndex: 5,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"LedgerEntryType": "AMM", "Asset": {"currency": "XRP"}, "Asset2": {"currency": "USD", "issuer": "rGateway123456789012345678901234567"}}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			},
			expectError: false,
			validateResp: func(t *testing.T, resp map[string]any) {
				assert.Contains(t, resp, "index")
				assert.Contains(t, resp, "node")
				assert.Equal(t, ammIndex, resp["index"])
			},
		},
		{
			name: "AMM not found",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000001",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")

				if tc.validateResp != nil {
					resultJSON, err := json.Marshal(result)
					require.NoError(t, err)
					var respMap map[string]any
					err = json.Unmarshal(resultJSON, &respMap)
					require.NoError(t, err)
					tc.validateResp(t, respMap)
				}
			}
		})
	}
}

// Invalid Ledger Hash/Index Tests

// TestLedgerEntryInvalidLedgerSpecification tests error handling for invalid ledger specifications
// Based on rippled LedgerEntry_test.cpp testLedgerEntryInvalid()
func TestLedgerEntryInvalidLedgerSpecification(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		expectedToken string
	}{
		{
			name: "Missing ledger_hash results in lgrNotFound",
			params: map[string]any{
				"index":       validIndex,
				"ledger_hash": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerNotFound
			},
			expectError:   true,
			expectedError: "ledgerNotFound",
			expectedToken: "lgrNotFound",
		},
		{
			name: "Zero index is invalid",
			params: map[string]any{
				"index":        "0000000000000000000000000000000000000000000000000000000000000000",
				"ledger_index": "validated",
			},
			setupMock: func() {
				mock.ledgerEntryErr = svcerr.ErrLedgerEntryNotFound
			},
			expectError:   true,
			expectedError: "not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil
			if tc.setupMock != nil {
				tc.setupMock()
			}

			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected RPC error for test: %s", tc.name)
				if tc.expectedError != "" {
					assert.Contains(t, rpcErr.Message, tc.expectedError)
				}
				if tc.expectedToken != "" {
					assert.Equal(t, tc.expectedToken, rpcErr.ErrorString)
				}
			} else {
				require.Nil(t, rpcErr, "Expected no RPC error")
				require.NotNil(t, result, "Expected result")
			}
		})
	}
}

// Unexpected Ledger Type Tests

// TestLedgerEntryUnexpectedType tests error when requesting wrong entry type
// Based on rippled behavior where requesting an AccountRoot index via check field fails
func TestLedgerEntryUnexpectedType(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	accountRootIndex := "9CE54C3B934E473A995B477E92EC229F99CED5B62BF4D2ACE4DC42719103AE2F"

	// A typed selector whose key resolves to a different entry type returns
	// rpcUNEXPECTED_LEDGER_TYPE (rippled 3.0.0 LedgerEntry.cpp:853-856).
	t.Run("typed selector on mismatched entry returns unexpectedLedgerType", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       accountRootIndex,
			LedgerIndex: 3,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
			Node:        []byte(`{"LedgerEntryType": "AccountRoot", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
			Validated:   true,
		}
		mock.ledgerEntryErr = nil

		// The `check` selector expects a Check, but the entry is an AccountRoot.
		params := map[string]any{
			"check":        accountRootIndex,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr, "Expected unexpectedLedgerType error")
		assert.Equal(t, rpcerrors.RpcUNEXPECTED_LEDGER_TYPE, rpcErr.Code)
		assert.Equal(t, "unexpectedLedgerType", rpcErr.ErrorString)
		assert.Equal(t, "Unexpected ledger type.", rpcErr.Message)
	})

	t.Run("sponsorship selector on mismatched entry returns unexpectedLedgerType", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       accountRootIndex,
			LedgerIndex: 3,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
			Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
			Validated:   true,
		}
		mock.ledgerEntryErr = nil

		result, rpcErr := handleLedgerEntry(t, method, ctx, map[string]any{
			"sponsorship":  accountRootIndex,
			"ledger_index": "validated",
		})
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcUNEXPECTED_LEDGER_TYPE, rpcErr.Code)
		assert.Equal(t, "unexpectedLedgerType", rpcErr.ErrorString)
		assert.Equal(t, "Unexpected ledger type.", rpcErr.Message)
	})

	// The `index` alias (ltANY) accepts any entry type — no type check.
	t.Run("index selector accepts any entry type", func(t *testing.T) {
		mock.ledgerEntryResult = &types.LedgerEntryResult{
			Index:       accountRootIndex,
			LedgerIndex: 3,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
			Node:        []byte(`{"LedgerEntryType": "AccountRoot", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
			Validated:   true,
		}
		mock.ledgerEntryErr = nil

		params := map[string]any{
			"index":        accountRootIndex,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "index lookup must not type-check")
		require.NotNil(t, result)
	})
}

// Multiple Entry Type Parameters Tests

// TestLedgerEntryMultipleTypes tests behavior when multiple entry types are specified
func TestLedgerEntryMultipleTypes(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	index1 := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"
	index2 := "B33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	mock.ledgerEntryResult = &types.LedgerEntryResult{
		Index:       index1,
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
		Validated:   true,
	}
	mock.ledgerEntryErr = nil

	t.Run("Multiple entry types are rejected", func(t *testing.T) {
		params := map[string]any{
			"index":        index1,
			"check":        index2,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)

		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "invalidParams", rpcErr.ErrorString)
		assert.Equal(t, "Too many fields provided.", rpcErr.Message)
	})

	t.Run("sponsorship and index are rejected", func(t *testing.T) {
		params := map[string]any{
			"sponsorship":  index1,
			"index":        index2,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "invalidParams", rpcErr.ErrorString)
		assert.Equal(t, "Too many fields provided.", rpcErr.Message)
	})
}

// Malformed Request Tests

// TestLedgerEntryMalformedRequests tests various malformed request scenarios
// Based on rippled LedgerEntry_test.cpp malformed request handling
func TestLedgerEntryMalformedRequests(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		params        map[string]any
		expectedError string
	}{
		{
			name: "Index as integer should fail",
			params: map[string]any{
				"index": 12345,
			},
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name: "Index as array should fail",
			params: map[string]any{
				"index": []string{"A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"},
			},
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name: "Check as integer should fail",
			params: map[string]any{
				"check": 12345,
			},
			expectedError: "Invalid field 'check', not hex string or object.",
		},
		{
			name: "Payment channel as boolean should fail",
			params: map[string]any{
				"payment_channel": true,
			},
			expectedError: "Invalid field 'payment_channel', not hex string or object.",
		},
		{
			name: "Directory as null should fail",
			params: map[string]any{
				"directory": nil,
			},
			expectedError: "Invalid field 'directory', not hex string or object.",
		},
		{
			name: "NFT page as empty string should fail",
			params: map[string]any{
				"nft_page": "",
			},
			expectedError: "Invalid field 'nft_page', not hex string.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for malformed request")
			require.NotNil(t, rpcErr, "Expected RPC error for malformed request")
			assert.Contains(t, rpcErr.Message, tc.expectedError)
		})
	}
}

// API Version Tests

// TestLedgerEntryAPIVersions tests that the method works correctly with different API versions
func TestLedgerEntryAPIVersions(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}

	validIndex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	mock.ledgerEntryResult = &types.LedgerEntryResult{
		Index:       validIndex,
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
		Validated:   true,
	}
	mock.ledgerEntryErr = nil

	versions := []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3}

	for _, version := range versions {
		t.Run("API Version "+string(rune('0'+version)), func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: version,
				Services:   services,
			}

			params := map[string]any{
				"index":        validIndex,
				"ledger_index": "validated",
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			require.Nil(t, rpcErr, "Should succeed with API version %d", version)
			require.NotNil(t, result, "Expected result")
		})
	}
}

// Hex Validation Tests

// TestLedgerEntryHexValidation tests hex string validation for various entry types
func TestLedgerEntryHexValidation(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		paramName     string
		paramValue    string
		expectError   bool
		expectedError string
	}{
		// Index validation
		{
			name:          "Valid 64-char hex index",
			paramName:     "index",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "Index too short (62 chars)",
			paramName:     "index",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B21",
			expectError:   true,
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name:          "Index too long (66 chars)",
			paramName:     "index",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217DAB",
			expectError:   true,
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name:          "Index with lowercase hex (valid)",
			paramName:     "index",
			paramValue:    "a33ec6bb85fb5674074c4a3a43373bb17645308f3eae1933e3e35252162b217d",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "Index with mixed case hex (valid)",
			paramName:     "index",
			paramValue:    "A33ec6BB85fb5674074C4a3A43373bb17645308F3EaE1933E3e35252162B217D",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "Index with 'G' character (invalid hex)",
			paramName:     "index",
			paramValue:    "G33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   true,
			expectedError: "Invalid field 'index', not hex string.",
		},
		{
			name:          "Index with spaces (invalid)",
			paramName:     "index",
			paramValue:    "A33EC6BB 85FB5674 074C4A3A 43373BB1 7645308F 3EAE1933 E3E35252 162B217D",
			expectError:   true,
			expectedError: "Invalid field 'index', not hex string.",
		},
		// Check validation
		{
			name:          "Valid 64-char hex check",
			paramName:     "check",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "Check too short",
			paramName:     "check",
			paramValue:    "A33EC6BB85FB5674",
			expectError:   true,
			expectedError: "Invalid field 'check', not hex string or object.",
		},
		// Payment channel validation
		{
			name:          "Valid 64-char hex payment_channel",
			paramName:     "payment_channel",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "Payment channel with prefix (invalid)",
			paramName:     "payment_channel",
			paramValue:    "0xA33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   true,
			expectedError: "Invalid field 'payment_channel', not hex string or object.",
		},
		// Directory validation
		{
			name:          "Valid 64-char hex directory",
			paramName:     "directory",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "Directory with special chars (invalid)",
			paramName:     "directory",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217!",
			expectError:   true,
			expectedError: "Invalid field 'directory', not hex string or object.",
		},
		// NFT page validation
		{
			name:          "Valid 64-char hex nft_page",
			paramName:     "nft_page",
			paramValue:    "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			expectError:   false,
			expectedError: "",
		},
		{
			name:          "NFT page empty string (invalid)",
			paramName:     "nft_page",
			paramValue:    "",
			expectError:   true,
			expectedError: "Invalid field 'nft_page', not hex string.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.expectError {
				// This case exercises hex validation only; the node is left
				// type-agnostic so it does not trip the unexpectedLedgerType check.
				mock.ledgerEntryResult = &types.LedgerEntryResult{
					Index:       tc.paramValue,
					LedgerIndex: 2,
					LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
					Node:        []byte(`{"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`),
					Validated:   true,
				}
				mock.ledgerEntryErr = nil
			}

			params := map[string]any{
				tc.paramName:   tc.paramValue,
				"ledger_index": "validated",
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				require.NotNil(t, rpcErr, "Expected error for test: %s", tc.name)
				assert.Contains(t, rpcErr.Message, tc.expectedError)
			} else {
				require.Nil(t, rpcErr, "Expected no error for test: %s, got: %v", tc.name, rpcErr)
				require.NotNil(t, result, "Expected result")
			}
		})
	}
}

// Hex Index Fallback Tests

// TestLedgerEntryHexFallback tests that all entry types that support it accept
// a direct hex string as an alternative to the structured object form.
// Reference: rippled LedgerEntry.cpp — each parse* function checks isObject()
// first and falls back to parseHex if the value is a string.
func TestLedgerEntryHexFallback(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	validHex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	// All entry types that should accept a direct hex string
	hexEntryTypes := []string{
		"amm",
		"credential",
		"delegate",
		"deposit_preauth",
		"escrow",
		"mptoken",
		"offer",
		"oracle",
		"permissioned_domain",
		"ticket",
		"vault",
		"xchain_owned_claim_id",
		"xchain_owned_create_account_claim_id",
	}

	for _, entryType := range hexEntryTypes {
		t.Run(entryType+" accepts hex string", func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil

			params := map[string]any{
				entryType:      validHex,
				"ledger_index": "validated",
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Entry type %s should accept hex string, got error: %v", entryType, rpcErr)
			require.NotNil(t, result)
		})

		t.Run(entryType+" rejects invalid hex", func(t *testing.T) {
			mock.ledgerEntryResult = nil
			mock.ledgerEntryErr = nil

			params := map[string]any{
				entryType:      "INVALID_NOT_HEX_STRING",
				"ledger_index": "validated",
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			// Should fail because it's not valid hex and won't parse as object either
			require.NotNil(t, rpcErr, "Entry type %s should reject invalid hex/params", entryType)
			assert.Nil(t, result)
		})
	}
}

// New Entry Type Tests: vault, delegate, bridge, xchain

// TestLedgerEntryVault tests vault entry lookup by hex and by object form
func TestLedgerEntryVault(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	vaultHex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	t.Run("vault by hex string", func(t *testing.T) {
		params := map[string]any{
			"vault":        vaultHex,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("vault by owner and seq", func(t *testing.T) {
		params := map[string]any{
			"vault": map[string]any{
				"owner": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"seq":   5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("vault with invalid owner", func(t *testing.T) {
		params := map[string]any{
			"vault": map[string]any{
				"owner": "not-a-valid-address",
				"seq":   5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "malformedOwner", rpcErr.ErrorString)
		assert.Equal(t, "Invalid field 'owner', not AccountID.", rpcErr.Message)
	})
}

// TestLedgerEntryDelegate tests delegate entry lookup by hex and by object form
func TestLedgerEntryDelegate(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	delegateHex := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	t.Run("delegate by hex string", func(t *testing.T) {
		params := map[string]any{
			"delegate":     delegateHex,
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("delegate by account and authorize", func(t *testing.T) {
		params := map[string]any{
			"delegate": map[string]any{
				"account":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"authorize": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("delegate missing authorize", func(t *testing.T) {
		params := map[string]any{
			"delegate": map[string]any{
				"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Missing field 'authorize'.", rpcErr.Message)
	})
}

// TestLedgerEntryBridge covers rippled's bridge selector envelope and object key derivation.
func TestLedgerEntryBridge(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("bridge hex string follows released parseObjectID behavior", func(t *testing.T) {
		params := map[string]any{
			"bridge":       "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "malformedRequest", rpcErr.ErrorString)
		assert.Equal(t, "Invalid field 'bridge', not hex string or object.", rpcErr.Message)
	})

	t.Run("bridge invalid hex", func(t *testing.T) {
		params := map[string]any{
			"bridge":       "TOOSHORT",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "malformedRequest", rpcErr.ErrorString)
		assert.Equal(t, "Invalid field 'bridge', not hex string or object.", rpcErr.Message)
	})
}

func TestLedgerEntryNestedJsonCppStringBoundaries(t *testing.T) {
	const lockingDoor = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const issuingDoor = "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv"
	lockingDoorID := ledgerEntryTestAccountID(t, lockingDoor)
	issuingDoorID := ledgerEntryTestAccountID(t, issuingDoor)
	bridge := map[string]any{
		"LockingChainDoor":  lockingDoor + "\x00suffix",
		"LockingChainIssue": map[string]any{"currency": "XRP\x00suffix"},
		"IssuingChainDoor":  issuingDoor + "\x00suffix",
		"IssuingChainIssue": map[string]any{"currency": "USD\x00suffix", "issuer": issuingDoor + "\x00suffix"},
	}
	tests := []struct {
		name    string
		params  map[string]any
		wantKey [32]byte
	}{
		{
			name:    "locking side of bridge",
			params:  map[string]any{"bridge": bridge, "bridge_account": lockingDoor},
			wantKey: keylet.Bridge(lockingDoorID, [20]byte{}).Key,
		},
		{
			name:    "issuing side of bridge",
			params:  map[string]any{"bridge": bridge, "bridge_account": issuingDoor},
			wantKey: keylet.Bridge(issuingDoorID, keylet.CurrencyBytes("USD")).Key,
		},
		{
			name: "ripple state currency",
			params: map[string]any{"ripple_state": map[string]any{
				"accounts": []string{lockingDoor, issuingDoor}, "currency": "USD\x00suffix",
			}},
			wantKey: keylet.Line(lockingDoorID, issuingDoorID, "USD").Key,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockLedgerEntryService()
			params := tc.params
			params["ledger_index"] = "validated"
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newLedgerEntryTestServices(mock),
			}

			result, rpcErr := (&handlers.LedgerEntryMethod{}).Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
			assert.Equal(t, tc.wantKey, mock.lastRequestedKey)
		})
	}
}

// TestLedgerEntryXChainClaimID tests xchain_owned_claim_id entry lookup by hex
func TestLedgerEntryXChainClaimID(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("xchain_owned_claim_id by hex string", func(t *testing.T) {
		params := map[string]any{
			"xchain_owned_claim_id": "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index":          "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("xchain_owned_create_account_claim_id by hex string", func(t *testing.T) {
		params := map[string]any{
			"xchain_owned_create_account_claim_id": "B33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index":                         "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// Ticket Conformance Tests

// TestLedgerEntryTicketConformance tests that ticket uses ticket_seq (not ticket_id)
// matching rippled's parseTicket() which expects jss::ticket_seq
func TestLedgerEntryTicketConformance(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("ticket by account and ticket_seq", func(t *testing.T) {
		params := map[string]any{
			"ticket": map[string]any{
				"account":    "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"ticket_seq": 5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("ticket by hex string", func(t *testing.T) {
		params := map[string]any{
			"ticket":       "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// Uppercase Hex Response Tests

// TestLedgerEntryUppercaseHex verifies that the ledger_hash in the response
// uses uppercase hex encoding, matching rippled's output.
func TestLedgerEntryUppercaseHex(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.ledgerEntryResult = &types.LedgerEntryResult{
		Index:       "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B, 0x0D, 0x85, 0x15, 0xD3, 0xEA, 0xAE, 0x1E, 0x74, 0xB2, 0x9A, 0x95, 0x80, 0x43, 0x46, 0xC4, 0x91, 0xEE, 0x1A, 0x95, 0xBF, 0x25, 0xE4, 0xAA, 0xB8, 0x54, 0xA6, 0xA6, 0x52},
		Node:        []byte(`{"LedgerEntryType": "AccountRoot"}`),
		Validated:   true,
	}

	params := map[string]any{
		"index":        "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
		"ledger_index": "validated",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	resultMap, ok := result.(map[string]any)
	require.True(t, ok)

	ledgerHash, ok := resultMap["ledger_hash"].(string)
	require.True(t, ok)

	// Verify uppercase hex
	assert.Equal(t, "4BC50C9B00000000000000000000000000000000000000000000000000000000", ledgerHash,
		"ledger_hash should use uppercase hex")
	// Verify no lowercase letters in the hash
	assert.Equal(t, ledgerHash, strings.ToUpper(ledgerHash),
		"ledger_hash should be entirely uppercase")
}

// Escrow Hex Fallback Tests

// TestLedgerEntryEscrowHexFallback tests escrow specifically with hex vs object form
func TestLedgerEntryEscrowHexFallback(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("escrow by hex string", func(t *testing.T) {
		params := map[string]any{
			"escrow":       "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("escrow by owner and seq (object form)", func(t *testing.T) {
		params := map[string]any{
			"escrow": map[string]any{
				"owner": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"seq":   5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// Offer Hex Fallback Tests

// TestLedgerEntryOfferHexFallback tests offer specifically with hex vs object form
func TestLedgerEntryOfferHexFallback(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("offer by hex string", func(t *testing.T) {
		params := map[string]any{
			"offer":        "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("offer by account and seq (object form)", func(t *testing.T) {
		params := map[string]any{
			"offer": map[string]any{
				"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"seq":     5,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// Oracle Hex Fallback Tests

// TestLedgerEntryOracleHexFallback tests oracle with hex vs object form
func TestLedgerEntryOracleHexFallback(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("oracle by hex string", func(t *testing.T) {
		params := map[string]any{
			"oracle":       "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("oracle by account and document_id (object form)", func(t *testing.T) {
		params := map[string]any{
			"oracle": map[string]any{
				"account":            "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"oracle_document_id": 1,
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})
}

// AMM Hex Fallback Tests

// TestLedgerEntryAMMHexFallback tests AMM with hex vs object form
func TestLedgerEntryAMMHexFallback(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("amm by hex string", func(t *testing.T) {
		params := map[string]any{
			"amm":          "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("amm by asset pair (object form)", func(t *testing.T) {
		params := map[string]any{
			"amm": map[string]any{
				"asset":  map[string]any{"currency": "XRP"},
				"asset2": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("amm object missing asset2", func(t *testing.T) {
		params := map[string]any{
			"amm": map[string]any{
				"asset": map[string]any{"currency": "XRP"},
			},
			"ledger_index": "validated",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Missing field 'asset2'.", rpcErr.Message)
	})
}

func TestLedgerEntryAMMHandleRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		params    map[string]any
		wantIndex string
	}{
		{
			name: "MPT and issued currency",
			params: map[string]any{
				"amm": map[string]any{
					"asset":  map[string]any{"mpt_issuance_id": "00000013A23DA217AF9DFA4C10EA150523D8CEA293BBF223"},
					"asset2": map[string]any{"currency": "USD", "issuer": "rE8iJRdfDkzVrVdV5djo25UnS6ici3pYMs"},
				},
				"ledger_index": "validated",
			},
			wantIndex: "A191A066AAD80491DA1255D3C858A448D237FCB5FCE09834F59BA606974BF578",
		},
		{
			name: "currency zero and issued currency",
			params: map[string]any{
				"amm": map[string]any{
					"asset":  map[string]any{"currency": "0"},
					"asset2": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				},
				"ledger_index": "validated",
			},
			wantIndex: "11033730E52312E5E7E878372345FB4311EC631952362D0B43AE771576745082",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockLedgerEntryService()
			mock.ledgerEntryResult = &types.LedgerEntryResult{
				Index:       tc.wantIndex,
				LedgerIndex: 2,
				LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
				Node:        []byte(`{"LedgerEntryType":"AMM"}`),
				Validated:   true,
			}
			method := &handlers.LedgerEntryMethod{}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newLedgerEntryTestServices(mock),
			}

			result, rpcErr := handleLedgerEntry(t, method, ctx, tc.params)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)

			resultJSON, err := json.Marshal(result)
			require.NoError(t, err)
			var roundTrip map[string]any
			require.NoError(t, json.Unmarshal(resultJSON, &roundTrip))
			assert.Equal(t, tc.wantIndex, roundTrip["index"])
			assert.Equal(t, tc.wantIndex, strings.ToUpper(hex.EncodeToString(mock.lastRequestedKey[:])))
			node, ok := roundTrip["node"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "AMM", node["LedgerEntryType"])
			assert.Equal(t, tc.wantIndex, node["index"])
		})
	}
}

// TestLedgerEntryAccountSelector covers rippled's canonical AccountRoot
// selector `account` (the ledger_entries.macro rpcName; `account_root` is the
// appended alias). Both parse an address to keylet::account and must resolve to
// the same key.
func TestLedgerEntryAccountSelector(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}
	addr := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	t.Run("account selector succeeds", func(t *testing.T) {
		params := map[string]any{"account": addr, "ledger_index": "validated"}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)
	})

	t.Run("account and account_root resolve to the same key", func(t *testing.T) {
		canonical, err := json.Marshal(map[string]any{"account": addr, "ledger_index": "validated"})
		require.NoError(t, err)
		alias, err := json.Marshal(map[string]any{"account_root": addr, "ledger_index": "validated"})
		require.NoError(t, err)

		rc, e1 := method.Handle(ctx, canonical)
		ra, e2 := method.Handle(ctx, alias)
		require.Nil(t, e1)
		require.Nil(t, e2)
		require.Equal(t, rc.(map[string]any)["index"], ra.(map[string]any)["index"])
	})

	t.Run("account with malformed address is rejected", func(t *testing.T) {
		params := map[string]any{"account": "not-an-address", "ledger_index": "validated"}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Invalid field 'account', not AccountID.", rpcErr.Message)
	})
}

// TestLedgerEntryLoanSelectors covers the hex-index (non-object) form of the
// `loan`/`loan_broker` selectors. A string param is treated as a direct object
// index; an unparseable string yields rippled's parseObjectID error (the
// "malformedRequest" token with an expected-hex-string message). The object
// forms are covered by TestLedgerEntryLoan / TestLedgerEntryLoanBroker.
func TestLedgerEntryLoanSelectors(t *testing.T) {
	mock := newMockLedgerEntryService()
	services := newLedgerEntryTestServices(mock)

	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}
	index := "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"

	for _, field := range []string{"loan", "loan_broker"} {
		t.Run(field+" by hex string", func(t *testing.T) {
			params := map[string]any{field: index, "ledger_index": "validated"}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
		})

		t.Run(field+" invalid hex", func(t *testing.T) {
			params := map[string]any{field: "TOOSHORT", "ledger_index": "validated"}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, paramsJSON)
			require.NotNil(t, rpcErr)
			assert.Equal(t, "malformedRequest", rpcErr.ErrorString)
			assert.Equal(t, "Invalid field '"+field+"', not hex string.", rpcErr.Message)
		})
	}
}

// TestLedgerEntrySelectorErrorTokens pins the malformed-selector errors to the
// tokens and messages rippled returns for each selector.
func TestLedgerEntrySelectorErrorTokens(t *testing.T) {
	method := &handlers.LedgerEntryMethod{}
	const (
		account = `"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"`
		mptID   = `"00000013A23DA217AF9DFA4C10EA150523D8CEA293BBF223"`
		hash    = `"27B715C442782E136EB08DDFDC4456EAFB0BB8D18ADC7B4BDDE7EC6DF531629B"`
	)

	tests := []struct {
		name     string
		selector string
		token    string
		message  string
	}{
		{"account_root malformed", `"account_root":"notanaccount"`, "malformedAddress", "Invalid field 'account_root', not AccountID."},
		{"account_root zero account", `"account_root":"rrrrrrrrrrrrrrrrrrrrrhoLvTp"`, "malformedAddress", "Invalid field 'account_root', not AccountID."},
		{"account_root number", `"account_root":1`, "malformedAddress", "Invalid field 'account_root', not AccountID."},
		{"account_root null", `"account_root":null`, "malformedAddress", "Invalid field 'account_root', not AccountID."},
		{"did malformed", `"did":"zz"`, "malformedAddress", "Invalid field 'did', not AccountID."},
		{"check object", `"check":{"index":` + hash + `}`, "malformedRequest", "Missing field 'account'."},
		{"check array", `"check":[]`, "malformedRequest", "Invalid field 'check', not hex string or object."},
		{"payment_channel malformed", `"payment_channel":"zz"`, "malformedRequest", "Invalid field 'payment_channel', not hex string or object."},
		{"nft_offer malformed", `"nft_offer":"zz"`, "malformedRequest", "Invalid field 'nft_offer', not hex string or object."},
		{"signer_list account", `"signer_list":` + account, "malformedRequest", "Invalid field 'signer_list', not hex string or object."},
		{"directory number", `"directory":7`, "malformedRequest", "Invalid field 'directory', not hex string or object."},
		{"directory null", `"directory":null`, "malformedRequest", "Invalid field 'directory', not hex string or object."},
		{"directory empty", `"directory":{}`, "malformedRequest", "Must have exactly one of `owner` and `dir_root` fields."},
		{"directory owner and root", `"directory":{"owner":` + account + `,"dir_root":` + hash + `}`, "malformedRequest", "Must have exactly one of `owner` and `dir_root` fields."},
		{"directory string sub_index", `"directory":{"owner":` + account + `,"sub_index":"1"}`, "malformedRequest", "Invalid field 'sub_index', not number."},
		{"directory negative sub_index", `"directory":{"owner":` + account + `,"sub_index":-1}`, "malformedRequest", "Invalid field 'sub_index', not number."},
		{"directory boolean sub_index", `"directory":{"owner":` + account + `,"sub_index":true}`, "malformedRequest", "Invalid field 'sub_index', not number."},
		{"directory malformed root", `"directory":{"dir_root":"zz"}`, "malformedDirRoot", "Invalid field 'dir_root', not hash."},
		{"directory malformed owner", `"directory":{"owner":"zz"}`, "malformedAddress", "Invalid field 'owner', not AccountID."},
		{"credential number", `"credential":1`, "malformedRequest", "Invalid field 'credential', not hex string or object."},
		{"credential missing type", `"credential":{"subject":` + account + `,"issuer":` + account + `}`, "malformedRequest", "Missing field 'credential_type'."},
		{"credential null type", `"credential":{"subject":` + account + `,"issuer":` + account + `,"credential_type":null}`, "malformedRequest", "Missing field 'credential_type'."},
		{"credential object type", `"credential":{"subject":` + account + `,"issuer":` + account + `,"credential_type":{}}`, "malformedRequest", "Invalid field 'credential_type', not hex string."},
		{"credential empty type", `"credential":{"subject":` + account + `,"issuer":` + account + `,"credential_type":""}`, "malformedRequest", "Invalid field 'credential_type', not hex string."},
		{"credential malformed type", `"credential":{"subject":` + account + `,"issuer":` + account + `,"credential_type":"zz"}`, "malformedRequest", "Invalid field 'credential_type', not hex string."},
		{"credential missing subject", `"credential":{"issuer":` + account + `,"credential_type":"4B5943"}`, "malformedRequest", "Missing field 'subject'."},
		{"delegate missing authorize", `"delegate":{"account":` + account + `}`, "malformedRequest", "Missing field 'authorize'."},
		{"delegate malformed authorize", `"delegate":{"account":` + account + `,"authorize":"zz"}`, "malformedAddress", "Invalid field 'authorize', not AccountID."},
		{"mpt_issuance malformed", `"mpt_issuance":"zz"`, "malformedMPTokenIssuance", "Invalid field 'mpt_issuance', not Hash192."},
		{"mpt_issuance number", `"mpt_issuance":1`, "malformedMPTokenIssuance", "Invalid field 'mpt_issuance', not Hash192."},
		{"mptoken missing account", `"mptoken":{"mpt_issuance_id":` + mptID + `}`, "malformedRequest", "Missing field 'account'."},
		{"mptoken malformed id", `"mptoken":{"mpt_issuance_id":"zz","account":` + account + `}`, "malformedMPTIssuanceID", "Invalid field 'mpt_issuance_id', not Hash192."},
		{"mptoken malformed account", `"mptoken":{"mpt_issuance_id":` + mptID + `,"account":"zz"}`, "malformedAccount", "Invalid field 'account', not AccountID."},
		{"amm number", `"amm":1`, "malformedRequest", "Invalid field 'amm', not hex string or object."},
		{"amm missing asset2", `"amm":{"asset":{"currency":"XRP"}}`, "malformedRequest", "Missing field 'asset2'."},
		{"amm issue without issuer", `"amm":{"asset":{"currency":"USD"},"asset2":{"currency":"XRP"}}`, "malformedRequest", "Invalid field 'asset', not Asset."},
		{"amm XRP with issuer", `"amm":{"asset":{"currency":"XRP","issuer":` + account + `},"asset2":{"currency":"USD","issuer":` + account + `}}`, "malformedRequest", "Invalid field 'asset', not Asset."},
		{"amm zero XRP with issuer", `"amm":{"asset":{"currency":"0","issuer":` + account + `},"asset2":{"currency":"USD","issuer":` + account + `}}`, "malformedRequest", "Invalid field 'asset', not Asset."},
		{"amm array asset", `"amm":{"asset":[],"asset2":{"currency":"XRP"}}`, "malformedRequest", "Invalid field 'asset', not Asset."},
		{"amm null asset", `"amm":{"asset":null,"asset2":{"currency":"XRP"}}`, "malformedRequest", "Missing field 'asset'."},
		{"amm string asset", `"amm":{"asset":"XRP","asset2":{"currency":"USD","issuer":` + account + `}}`, "malformedRequest", "Invalid field 'asset', not Asset."},
		{"sponsorship missing sponsee", `"sponsorship":{"sponsor":` + account + `}`, "malformedRequest", "Missing field 'sponsee'."},
		{"sponsorship null sponsee", `"sponsorship":{"sponsor":` + account + `,"sponsee":null}`, "malformedRequest", "Missing field 'sponsee'."},
		{"sponsorship malformed sponsor", `"sponsorship":{"sponsor":"zz","sponsee":` + account + `}`, "malformedSponsor", "Invalid field 'sponsor', not AccountID."},
		{"sponsorship malformed sponsee", `"sponsorship":{"sponsor":` + account + `,"sponsee":"zz"}`, "malformedSponsee", "Invalid field 'sponsee', not AccountID."},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: apiVersion,
					Services:   newLedgerEntryTestServices(newMockLedgerEntryService()),
				}
				_, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"validated",`+tc.selector+`}`))
				require.NotNil(t, rpcErr, "API version %d", apiVersion)
				assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code, "API version %d", apiVersion)
				assert.Equal(t, tc.token, rpcErr.ErrorString, "API version %d", apiVersion)
				assert.Equal(t, tc.message, rpcErr.Message, "API version %d", apiVersion)
			}
		})
	}

	t.Run("sponsorship is a known selector", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion2,
			Services:   newLedgerEntryTestServices(newMockLedgerEntryService()),
		}
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"validated","sponsorship":{"sponsor":`+account+`,"sponsee":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}}`))
		require.Nil(t, rpcErr)
		assert.Equal(t, "EC1D45890C4BE4E13B1385D1E1D5C809403A49234365671FBA38A4F129999527", result.(map[string]any)["index"])
	})
}

func TestLedgerEntryZeroHashSelectorForms(t *testing.T) {
	fields := []string{
		"index", "amendments", "fee", "hashes", "nunl",
		"check", "nft_page", "nft_offer", "payment_channel", "signer_list",
		"loan", "loan_broker", "amm", "credential", "delegate", "deposit_preauth",
		"directory", "escrow", "mptoken", "offer", "oracle", "permissioned_domain",
		"sponsorship", "ticket", "vault",
	}
	for _, value := range []string{"0", strings.Repeat("0", 64), `0\u0000suffix`} {
		for _, field := range fields {
			t.Run(field+"/"+value, func(t *testing.T) {
				mock := newMockLedgerEntryService()
				sentinel := [32]byte{0xA5}
				mock.lastRequestedKey = sentinel
				method := &handlers.LedgerEntryMethod{}
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: types.ApiVersion1,
					Services:   newLedgerEntryTestServices(mock),
				}

				result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"validated","`+field+`":"`+value+`"}`))
				require.Nil(t, result)
				require.NotNil(t, rpcErr)
				assert.Equal(t, rpcerrors.RpcENTRY_NOT_FOUND, rpcErr.Code)
				assert.Equal(t, "entryNotFound", rpcErr.ErrorString)
				assert.Equal(t, "Entry not found.", rpcErr.Message)
				require.NotNil(t, rpcErr.Extra)
				assert.Equal(t, strings.Repeat("0", 64), rpcErr.Extra["index"])
				assert.Equal(t, sentinel, mock.lastRequestedKey, "zero index must not query the ledger")
			})
		}
	}
}

func TestLedgerEntrySponsorshipDirectIndex(t *testing.T) {
	const index = "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"
	var expected [32]byte
	decoded, err := hex.DecodeString(index)
	require.NoError(t, err)
	copy(expected[:], decoded)

	mock := newMockLedgerEntryService()
	method := &handlers.LedgerEntryMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newLedgerEntryTestServices(mock),
	}
	result, rpcErr := handleLedgerEntry(t, method, ctx, map[string]any{
		"sponsorship": index,
	})
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
	assert.Equal(t, expected, mock.lastRequestedKey)
}

func TestLedgerEntryZeroMPTSelectorForms(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	accountID := ledgerEntryTestAccountID(t, account)
	var zeroID [24]byte
	var zeroRoot [32]byte

	tests := []struct {
		name     string
		params   map[string]any
		key      [32]byte
		notFound bool
	}{
		{
			name:   "mpt issuance shorthand",
			params: map[string]any{"mpt_issuance": "0"},
			key:    keylet.MPTIssuance(zeroID).Key,
		},
		{
			name:   "mpt issuance full width",
			params: map[string]any{"mpt_issuance": strings.Repeat("0", 48)},
			key:    keylet.MPTIssuance(zeroID).Key,
		},
		{
			name: "mptoken nested shorthand",
			params: map[string]any{
				"mptoken": map[string]any{"mpt_issuance_id": "0", "account": account},
			},
			key: keylet.MPTokenByID(zeroID, accountID).Key,
		},
		{
			name: "mptoken nested full width",
			params: map[string]any{
				"mptoken": map[string]any{"mpt_issuance_id": strings.Repeat("0", 48), "account": account},
			},
			key: keylet.MPTokenByID(zeroID, accountID).Key,
		},
		{
			name: "directory nested shorthand",
			params: map[string]any{
				"directory": map[string]any{"dir_root": "0"},
			},
			key:      keylet.DirPage(zeroRoot, 0).Key,
			notFound: true,
		},
		{
			name: "directory nested full width",
			params: map[string]any{
				"directory": map[string]any{"dir_root": strings.Repeat("0", 64)},
			},
			key:      keylet.DirPage(zeroRoot, 0).Key,
			notFound: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockLedgerEntryService()
			sentinel := [32]byte{0xA5}
			if tc.notFound {
				mock.lastRequestedKey = sentinel
			}
			method := &handlers.LedgerEntryMethod{}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   newLedgerEntryTestServices(mock),
			}
			tc.params["ledger_index"] = "validated"
			result, rpcErr := handleLedgerEntry(t, method, ctx, tc.params)
			if tc.notFound {
				require.Nil(t, result)
				require.NotNil(t, rpcErr)
				assert.Equal(t, rpcerrors.RpcENTRY_NOT_FOUND, rpcErr.Code)
				assert.Equal(t, "entryNotFound", rpcErr.ErrorString)
				assert.Equal(t, "Entry not found.", rpcErr.Message)
				require.NotNil(t, rpcErr.Extra)
				assert.Equal(t, strings.Repeat("0", 64), rpcErr.Extra["index"])
				assert.Equal(t, sentinel, mock.lastRequestedKey)
				return
			}
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
			assert.Equal(t, tc.key, mock.lastRequestedKey)
		})
	}
}

func TestLedgerEntryDirectorySubIndexConversion(t *testing.T) {
	const (
		owner    = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		dirRoot  = "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D"
		zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"
	)
	ownerID := ledgerEntryTestAccountID(t, owner)
	var root [32]byte
	rootBytes, err := hex.DecodeString(dirRoot)
	require.NoError(t, err)
	copy(root[:], rootBytes)

	valid := []struct {
		name  string
		raw   string
		index uint64
	}{
		{name: "null", raw: "null", index: 0},
		{name: "negative zero", raw: "-0", index: 0},
		{name: "integral real", raw: "1.0", index: 1},
		{name: "maximum uint32", raw: "4294967295", index: 4294967295},
		{name: "epsilon inside", raw: "2.2204460492503128e-16", index: 0},
		{name: "near one truncates to zero", raw: "0.9999999999999999", index: 0},
	}
	forms := []struct {
		name  string
		field string
		base  [32]byte
	}{
		{name: "dir_root", field: `"dir_root":"` + dirRoot + `"`, base: root},
		{name: "owner", field: `"owner":"` + owner + `"`, base: keylet.OwnerDir(ownerID).Key},
	}

	for _, form := range forms {
		for _, tc := range valid {
			t.Run(form.name+"/"+tc.name, func(t *testing.T) {
				mock := newMockLedgerEntryService()
				method := &handlers.LedgerEntryMethod{}
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: types.ApiVersion1,
					Services:   newLedgerEntryTestServices(mock),
				}
				raw := json.RawMessage(`{"ledger_index":"validated","directory":{` + form.field + `,"sub_index":` + tc.raw + `}}`)
				_, rpcErr := method.Handle(ctx, raw)
				require.Nil(t, rpcErr)
				assert.Equal(t, keylet.DirPage(form.base, tc.index).Key, mock.lastRequestedKey)
				if form.name == "owner" && tc.name == "maximum uint32" {
					assert.Equal(t, "F1A166FC1DC1D1CD34BB89DA4194718824C418395E483F2B661CC52C7CE72D42", strings.ToUpper(hex.EncodeToString(mock.lastRequestedKey[:])))
				}
			})
		}
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{name: "epsilon equal", raw: "2.220446049250313e-16"},
		{name: "epsilon outside", raw: "2.2204460492503136e-16"},
		{name: "near one equal", raw: "0.9999999999999998"},
		{name: "near one outside", raw: "0.9999999999999997"},
		{name: "fractional", raw: "1.1"},
		{name: "negative", raw: "-1"},
		{name: "boolean", raw: "true"},
		{name: "string", raw: `"1"`},
		{name: "real above uint32", raw: "4294967296.0"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			method := &handlers.LedgerEntryMethod{}
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newLedgerEntryTestServices(newMockLedgerEntryService()),
			}
			raw := json.RawMessage(`{"ledger_index":"validated","directory":{"dir_root":"` + zeroHash + `","sub_index":` + tc.raw + `}}`)
			_, rpcErr := method.Handle(ctx, raw)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "malformedRequest", rpcErr.ErrorString)
			assert.Equal(t, "Invalid field 'sub_index', not number.", rpcErr.Message)
		})
	}
}
