package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerentry "github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockNFTOffersLedgerService implements LedgerService for nft_buy_offers/nft_sell_offers testing
type mockNFTOffersLedgerService struct {
	*mockLedgerService
	nftBuyOffersResult  *types.NFTOffersResult
	nftBuyOffersErr     error
	nftSellOffersResult *types.NFTOffersResult
	nftSellOffersErr    error
	requestedNFTID      *[32]byte
	requestedMarker     string
}

func newMockNFTOffersLedgerService() *mockNFTOffersLedgerService {
	return &mockNFTOffersLedgerService{mockLedgerService: newMockLedgerService()}
}

func (m *mockNFTOffersLedgerService) GetLedgerBySequence(seq uint32) (types.LedgerReader, error) {
	return newDefaultLedgerReader(seq, seq == m.validatedLedgerIndex), nil
}

func (m *mockNFTOffersLedgerService) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	return nil, errors.New("not implemented")
}

func (m *mockNFTOffersLedgerService) GetNFTBuyOffers(_ context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string) (*types.NFTOffersResult, error) {
	m.requestedNFTID = &nftID
	m.requestedMarker = marker
	if m.nftBuyOffersErr != nil {
		return nil, m.nftBuyOffersErr
	}
	if m.nftBuyOffersResult != nil {
		return m.nftBuyOffersResult, nil
	}
	return nil, svcerr.ErrObjectNotFound
}

func (m *mockNFTOffersLedgerService) GetNFTSellOffers(_ context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string) (*types.NFTOffersResult, error) {
	m.requestedNFTID = &nftID
	m.requestedMarker = marker
	if m.nftSellOffersErr != nil {
		return nil, m.nftSellOffersErr
	}
	if m.nftSellOffersResult != nil {
		return m.nftSellOffersResult, nil
	}
	return nil, svcerr.ErrObjectNotFound
}

// newNFTOffersTestServices builds a per-test ServiceContainer wrapping mock.
func newNFTOffersTestServices(mock *mockNFTOffersLedgerService) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{
		Ledger: mock,
	})
}

// nft_buy_offers Tests

// TestNftBuyOffersErrorValidation tests error handling for invalid inputs
// Reference: rippled NFTOffers_test.cpp testErrors()
func TestNftBuyOffersErrorValidation(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftBuyOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		expectedCode  int
	}{
		{
			name:          "Missing nft_id field",
			params:        map[string]any{},
			expectError:   true,
			expectedError: "Missing field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Empty nft_id field",
			params:        map[string]any{"nft_id": ""},
			expectError:   true,
			expectedError: "Invalid field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Invalid nft_id - too short",
			params:        map[string]any{"nft_id": "00081388DC1AB4E7C57F8067A3AB"},
			expectError:   true,
			expectedError: "Invalid field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Invalid nft_id - not hex",
			params:        map[string]any{"nft_id": "00081388DC1AB4E7C57F8067A3ABGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGG"},
			expectError:   true,
			expectedError: "Invalid field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "NFT not found",
			params: map[string]any{
				"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
			},
			setupMock: func() {
				mock.nftBuyOffersErr = svcerr.ErrObjectNotFound
			},
			expectError:   true,
			expectedError: "The requested object was not found.",
			expectedCode:  rpcerrors.RpcOBJECT_NOT_FOUND,
		},
		{
			name: "Invalid marker",
			params: map[string]any{
				"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
				"marker": "invalid_marker",
			},
			setupMock: func() {
				mock.nftBuyOffersErr = svcerr.ErrInvalidMarker
			},
			expectError:   true,
			expectedError: "Invalid parameters.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset mock state
			mock.nftBuyOffersErr = nil
			mock.nftBuyOffersResult = nil

			if tt.setupMock != nil {
				tt.setupMock()
			}

			paramsJSON, _ := json.Marshal(tt.params)
			resp, err := method.Handle(ctx, paramsJSON)

			if tt.expectError {
				require.NotNil(t, err, "Expected an error but got none")
				assert.Contains(t, err.Message, tt.expectedError)
				if tt.expectedCode != 0 {
					assert.Equal(t, tt.expectedCode, err.Code)
				}
				assert.Nil(t, resp)
			} else {
				require.Nil(t, err, "Unexpected error: %v", err)
				require.NotNil(t, resp)
			}
		})
	}
}

// TestNftBuyOffersSuccess tests successful retrieval of NFT buy offers
func TestNftBuyOffersSuccess(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftBuyOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Setup mock to return some buy offers
	mock.nftBuyOffersResult = &types.NFTOffersResult{
		NFTID: "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
		Offers: []types.NFTOfferInfo{
			{
				NFTOfferIndex: "AAA588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400",
				Flags:         0, // Buy offer has no sell flag
				Owner:         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				Amount:        "1000000", // 1 XRP
			},
			{
				NFTOfferIndex: "BBB588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400",
				Flags:         0,
				Owner:         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				Amount:        "2000000", // 2 XRP
				Destination:   "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9",
				Expiration:    123456789,
			},
		},
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Validated:   true,
	}

	params := map[string]any{
		"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.Nil(t, err, "Unexpected error: %v", err)
	require.NotNil(t, resp)

	respMap, ok := resp.(map[string]any)
	require.True(t, ok)

	assert.Equal(t, "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4", respMap["nft_id"])
	assert.Contains(t, respMap, "offers")
	assert.NotContains(t, respMap, "ledger_index")
	assert.NotContains(t, respMap, "ledger_hash")
	assert.NotContains(t, respMap, "validated")

	offers, ok := respMap["offers"].([]map[string]any)
	require.True(t, ok)
	assert.Len(t, offers, 2)

	// Check first offer
	assert.Equal(t, "AAA588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400", offers[0]["nft_offer_index"])
	assert.Equal(t, uint32(0), offers[0]["flags"])
	assert.Equal(t, "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", offers[0]["owner"])
	assert.Equal(t, "1000000", offers[0]["amount"])

	// Check second offer with optional fields
	assert.Equal(t, "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9", offers[1]["destination"])
	assert.Equal(t, uint32(123456789), offers[1]["expiration"])
}

// TestNftBuyOffersWithIOUAmount tests NFT buy offers with IOU amounts
func TestNftBuyOffersWithIOUAmount(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftBuyOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Setup mock to return a buy offer with IOU amount
	mock.nftBuyOffersResult = &types.NFTOffersResult{
		NFTID: "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
		Offers: []types.NFTOfferInfo{
			{
				NFTOfferIndex: "AAA588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400",
				Flags:         0,
				Owner:         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				Amount: map[string]string{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
					"value":    "100",
				},
			},
		},
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Validated:   true,
	}

	params := map[string]any{
		"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.Nil(t, err, "Unexpected error: %v", err)
	require.NotNil(t, resp)

	respMap, ok := resp.(map[string]any)
	require.True(t, ok)

	offers, ok := respMap["offers"].([]map[string]any)
	require.True(t, ok)
	assert.Len(t, offers, 1)

	// Check IOU amount
	amount, ok := offers[0]["amount"].(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "USD", amount["currency"])
	assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", amount["issuer"])
	assert.Equal(t, "100", amount["value"])
}

// TestNftBuyOffersWithPagination tests NFT buy offers with pagination
func TestNftBuyOffersWithPagination(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftBuyOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Setup mock to return paginated results
	mock.nftBuyOffersResult = &types.NFTOffersResult{
		NFTID: "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
		Offers: []types.NFTOfferInfo{
			{
				NFTOfferIndex: "AAA588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400",
				Flags:         0,
				Owner:         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				Amount:        "1000000",
			},
		},
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Validated:   true,
		Limit:       50,
		Marker:      "BBB588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400",
	}

	const inputMarker = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	params := map[string]any{
		"nft_id": strings.ToLower(mock.nftBuyOffersResult.NFTID),
		"limit":  50,
		"marker": inputMarker + "\x00suffix",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.Nil(t, err, "Unexpected error: %v", err)
	require.NotNil(t, resp)

	respMap, ok := resp.(map[string]any)
	require.True(t, ok)

	assert.Contains(t, respMap, "marker")
	assert.Contains(t, respMap, "limit")
	assert.Equal(t, inputMarker, mock.requestedMarker)
	assert.Equal(t, mock.nftBuyOffersResult.NFTID, respMap["nft_id"])
	assert.Equal(t, uint32(50), respMap["limit"])
	assert.Equal(t, "BBB588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400", respMap["marker"])
}

func TestNftBuyOffersMaxLimitByRole(t *testing.T) {
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	owner, token := [20]byte{1}, [32]byte{0xAB}
	dir := keylet.NFTBuys(token)
	keys := []keylet.Keylet{keylet.NFTokenOffer(owner, 1), keylet.NFTokenOffer(owner, 2)}
	open := svc.GetOpenLedger()
	offerData, err := state.SerializeNFTokenOffer(owner, token, ledgerentry.AmountValue{Value: "100"}, 0, 0, 0, "", nil)
	require.NoError(t, err)
	for _, k := range keys {
		require.NoError(t, open.Insert(k, offerData))
	}
	data, err := state.SerializeDirectoryNode(&state.DirectoryNode{
		RootIndex: dir.Key, Indexes: [][32]byte{keys[0].Key, keys[1].Key},
	}, false)
	require.NoError(t, err)
	require.NoError(t, open.Insert(dir, data))

	method := &handlers.NftBuyOffersMethod{}
	ctx := &types.RpcContext{
		Context: t.Context(), ApiVersion: types.ApiVersion1,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: rpcadapter.NewLedgerServiceAdapter(svc)}),
	}
	params := json.RawMessage(`{"nft_id":"` + strings.ToLower(protocol.Hash256Hex(token)) + `","ledger_index":"current","limit":4294967295}`)
	for _, tc := range []struct {
		role types.Role
		want int
	}{{types.RoleGuest, 2}, {types.RoleAdmin, 1}} {
		ctx.Role = tc.role
		response, rpcErr := method.Handle(ctx, params)
		require.Nil(t, rpcErr)
		result := response.(map[string]any)
		require.Equal(t, protocol.Hash256Hex(token), result["nft_id"])
		require.NotContains(t, result, "marker")
		require.NotContains(t, result, "limit")
		offers := result["offers"].([]map[string]any)
		require.Len(t, offers, tc.want)
		for i, offer := range offers {
			require.Equal(t, protocol.Hash256Hex(keys[i].Key), offer["nft_offer_index"])
		}
	}
}

func TestNftOffersNFTIDJsonCppCoercion(t *testing.T) {
	const tokenHex = "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4"
	var token [32]byte
	_, err := hex.Decode(token[:], []byte(tokenHex))
	require.NoError(t, err)
	zero := [32]byte{}

	tests := []struct {
		name        string
		params      string
		wantCode    int
		wantMessage string
		wantNFTID   *[32]byte
	}{
		{name: "zero shorthand", params: `{"nft_id":"0"}`, wantCode: rpcerrors.RpcOBJECT_NOT_FOUND, wantNFTID: &zero},
		{name: "integer zero", params: `{"nft_id":0}`, wantCode: rpcerrors.RpcOBJECT_NOT_FOUND, wantNFTID: &zero},
		{name: "negative integer zero", params: `{"nft_id":-0}`, wantCode: rpcerrors.RpcOBJECT_NOT_FOUND, wantNFTID: &zero},
		{name: "real zero", params: `{"nft_id":0.0}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'nft_id'."},
		{name: "zero truncated at NUL", params: `{"nft_id":"0\u0000FF"}`, wantCode: rpcerrors.RpcOBJECT_NOT_FOUND, wantNFTID: &zero},
		{name: "lowercase hex", params: `{"nft_id":"` + strings.ToLower(tokenHex) + `"}`, wantCode: rpcerrors.RpcOBJECT_NOT_FOUND, wantNFTID: &token},
		{name: "empty array", params: `{"nft_id":[]}`, wantCode: rpcerrors.RpcINTERNAL, wantMessage: "Internal error."},
		{name: "array of zero", params: `{"nft_id":["0"]}`, wantCode: rpcerrors.RpcINTERNAL, wantMessage: "Internal error."},
		{name: "empty object", params: `{"nft_id":{}}`, wantCode: rpcerrors.RpcINTERNAL, wantMessage: "Internal error."},
		{name: "array before invalid limit", params: `{"nft_id":[],"limit":0}`, wantCode: rpcerrors.RpcINTERNAL, wantMessage: "Internal error."},
		{name: "null", params: `{"nft_id":null}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'nft_id'."},
		{name: "boolean", params: `{"nft_id":true}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'nft_id'."},
		{name: "double zero", params: `{"nft_id":"00"}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'nft_id'."},
		{name: "zero shorthand then invalid limit", params: `{"nft_id":"0","limit":0}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'limit'."},
		{name: "negative zero limit", params: `{"nft_id":"0","limit":-0}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'limit'."},
		{name: "zero shorthand then bad ledger index", params: `{"nft_id":"0","ledger_index":"bogus"}`, wantCode: rpcerrors.RpcINVALID_PARAMS, wantMessage: "Invalid field 'ledger_index', not string or number."},
	}

	for _, side := range []struct {
		name   string
		method types.MethodHandler
	}{
		{name: "buy", method: &handlers.NftBuyOffersMethod{}},
		{name: "sell", method: &handlers.NftSellOffersMethod{}},
	} {
		for _, tt := range tests {
			t.Run(side.name+"/"+tt.name, func(t *testing.T) {
				mock := newMockNFTOffersLedgerService()
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: types.ApiVersion1,
					Services:   newNFTOffersTestServices(mock),
				}

				resp, rpcErr := side.method.Handle(ctx, json.RawMessage(tt.params))

				require.NotNil(t, rpcErr)
				assert.Nil(t, resp)
				assert.Equal(t, tt.wantCode, rpcErr.Code)
				if tt.wantMessage != "" {
					assert.Equal(t, tt.wantMessage, rpcErr.Message)
				}
				if tt.wantNFTID == nil {
					assert.Nil(t, mock.requestedNFTID)
				} else {
					require.NotNil(t, mock.requestedNFTID)
					assert.Equal(t, *tt.wantNFTID, *mock.requestedNFTID)
				}
			})
		}
	}
}

// nft_sell_offers Tests

// TestNftSellOffersErrorValidation tests error handling for invalid inputs
func TestNftSellOffersErrorValidation(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftSellOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		params        map[string]any
		setupMock     func()
		expectError   bool
		expectedError string
		expectedCode  int
	}{
		{
			name:          "Missing nft_id field",
			params:        map[string]any{},
			expectError:   true,
			expectedError: "Missing field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Empty nft_id field",
			params:        map[string]any{"nft_id": ""},
			expectError:   true,
			expectedError: "Invalid field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Invalid nft_id - too short",
			params:        map[string]any{"nft_id": "00081388DC1AB4E7C57F8067A3AB"},
			expectError:   true,
			expectedError: "Invalid field 'nft_id'",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "NFT not found",
			params: map[string]any{
				"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
			},
			setupMock: func() {
				mock.nftSellOffersErr = svcerr.ErrObjectNotFound
			},
			expectError:   true,
			expectedError: "The requested object was not found.",
			expectedCode:  rpcerrors.RpcOBJECT_NOT_FOUND,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset mock state
			mock.nftSellOffersErr = nil
			mock.nftSellOffersResult = nil

			if tt.setupMock != nil {
				tt.setupMock()
			}

			paramsJSON, _ := json.Marshal(tt.params)
			resp, err := method.Handle(ctx, paramsJSON)

			if tt.expectError {
				require.NotNil(t, err, "Expected an error but got none")
				assert.Contains(t, err.Message, tt.expectedError)
				if tt.expectedCode != 0 {
					assert.Equal(t, tt.expectedCode, err.Code)
				}
				assert.Nil(t, resp)
			} else {
				require.Nil(t, err, "Unexpected error: %v", err)
				require.NotNil(t, resp)
			}
		})
	}
}

// TestNftSellOffersSuccess tests successful retrieval of NFT sell offers
func TestNftSellOffersSuccess(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftSellOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// lsfSellNFToken flag
	const lsfSellNFToken uint32 = 0x00000001

	// Setup mock to return some sell offers
	mock.nftSellOffersResult = &types.NFTOffersResult{
		NFTID: "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
		Offers: []types.NFTOfferInfo{
			{
				NFTOfferIndex: "AAA588DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F400",
				Flags:         lsfSellNFToken, // Sell offer has the sell flag
				Owner:         "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
				Amount:        "5000000", // 5 XRP
			},
		},
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Validated:   true,
	}

	params := map[string]any{
		"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.Nil(t, err, "Unexpected error: %v", err)
	require.NotNil(t, resp)

	respMap, ok := resp.(map[string]any)
	require.True(t, ok)

	assert.Equal(t, "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4", respMap["nft_id"])

	offers, ok := respMap["offers"].([]map[string]any)
	require.True(t, ok)
	assert.Len(t, offers, 1)

	// Check sell offer has the lsfSellNFToken flag
	assert.Equal(t, lsfSellNFToken, offers[0]["flags"])
	assert.Equal(t, "5000000", offers[0]["amount"])
}

// TestNftSellOffersEmptyResult tests when no sell offers exist
func TestNftSellOffersEmptyResult(t *testing.T) {
	mock := newMockNFTOffersLedgerService()
	services := newNFTOffersTestServices(mock)

	method := &handlers.NftSellOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Setup mock to return empty result
	mock.nftSellOffersResult = &types.NFTOffersResult{
		NFTID:       "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
		Offers:      []types.NFTOfferInfo{},
		LedgerIndex: 2,
		LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
		Validated:   true,
	}

	params := map[string]any{
		"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.Nil(t, err, "Unexpected error: %v", err)
	require.NotNil(t, resp)

	respMap, ok := resp.(map[string]any)
	require.True(t, ok)

	offers, ok := respMap["offers"].([]map[string]any)
	require.True(t, ok)
	assert.Len(t, offers, 0)
}

// Service Unavailable Tests

// TestNftBuyOffersServiceUnavailable tests response when ledger service is unavailable
func TestNftBuyOffersServiceUnavailable(t *testing.T) {
	method := &handlers.NftBuyOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   nil,
	}

	params := map[string]any{
		"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.NotNil(t, err)
	assert.Equal(t, "Internal error.", err.Message)
	assert.Nil(t, resp)
}

// TestNftSellOffersServiceUnavailable tests response when ledger service is unavailable
func TestNftSellOffersServiceUnavailable(t *testing.T) {
	method := &handlers.NftSellOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   nil,
	}

	params := map[string]any{
		"nft_id": "00081388DC1AB4E7C57F8067A3AB15BEA8B0F1A0DE14678200000099000001F4",
	}

	paramsJSON, _ := json.Marshal(params)
	resp, err := method.Handle(ctx, paramsJSON)

	require.NotNil(t, err)
	assert.Equal(t, "Internal error.", err.Message)
	assert.Nil(t, resp)
}

// Method Metadata Tests

// TestNftBuyOffersMethodMetadata tests method metadata (role, API versions)
func TestNftBuyOffersMethodMetadata(t *testing.T) {
	method := &handlers.NftBuyOffersMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole())
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// TestNftSellOffersMethodMetadata tests method metadata (role, API versions)
func TestNftSellOffersMethodMetadata(t *testing.T) {
	method := &handlers.NftSellOffersMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole())
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}
