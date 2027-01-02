package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Mock helpers for book_changes tests

// mockLedgerReaderBC implements types.LedgerReader for book_changes tests.
type mockLedgerReaderBC struct {
	seq        uint32
	hash       [32]byte
	parentHash [32]byte
	closed     bool
	validated  bool
	totalDrops uint64
	closeTime  int64
	closeRes   uint32
	closeFlags uint8
	pCloseTime int64
	txMapHash  [32]byte
	stateMap   [32]byte
	txs        map[[32]byte][]byte
}

func newMockLedgerReaderBC(seq uint32) *mockLedgerReaderBC {
	var h [32]byte
	h[0] = byte(seq >> 24)
	h[1] = byte(seq >> 16)
	h[2] = byte(seq >> 8)
	h[3] = byte(seq)
	return &mockLedgerReaderBC{
		seq:        seq,
		hash:       h,
		closed:     true,
		validated:  true,
		totalDrops: 100000000000,
		closeTime:  10,
		closeRes:   10,
		txs:        make(map[[32]byte][]byte),
	}
}

func (m *mockLedgerReaderBC) Sequence() uint32            { return m.seq }
func (m *mockLedgerReaderBC) Hash() [32]byte              { return m.hash }
func (m *mockLedgerReaderBC) ParentHash() [32]byte        { return m.parentHash }
func (m *mockLedgerReaderBC) IsClosed() bool              { return m.closed }
func (m *mockLedgerReaderBC) IsValidated() bool           { return m.validated }
func (m *mockLedgerReaderBC) TotalDrops() uint64          { return m.totalDrops }
func (m *mockLedgerReaderBC) CloseTime() int64            { return m.closeTime }
func (m *mockLedgerReaderBC) CloseTimeResolution() uint32 { return m.closeRes }
func (m *mockLedgerReaderBC) CloseFlags() uint8           { return m.closeFlags }
func (m *mockLedgerReaderBC) ParentCloseTime() int64      { return m.pCloseTime }
func (m *mockLedgerReaderBC) TxMapHash() [32]byte         { return m.txMapHash }
func (m *mockLedgerReaderBC) StateMapHash() [32]byte      { return m.stateMap }
func (m *mockLedgerReaderBC) ForEachTransaction(fn func([32]byte, []byte) bool) error {
	for h, d := range m.txs {
		if !fn(h, d) {
			break
		}
	}
	return nil
}

func addBookChangesTransaction(t *testing.T, ledger *mockLedgerReaderBC, affectedNodes []any) {
	t.Helper()
	blob, err := json.Marshal(handlers.StoredTransaction{
		TxJSON: map[string]any{
			"TransactionType": "AccountSet",
			"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Fee":             "10",
			"Sequence":        1,
			"SigningPubKey":   "",
		},
		Meta: map[string]any{"AffectedNodes": affectedNodes},
	})
	require.NoError(t, err)
	var hash [32]byte
	hash[31] = byte(len(ledger.txs) + 1)
	ledger.txs[hash] = blob
}

func bookChangesOfferNode(currency, issuer, domain string) map[string]any {
	finalFields := map[string]any{
		"TakerGets": "0",
		"TakerPays": map[string]any{
			"currency": currency,
			"issuer":   issuer,
			"value":    "0",
		},
	}
	if domain != "" {
		finalFields["DomainID"] = domain
	}
	return map[string]any{
		"ModifiedNode": map[string]any{
			"LedgerEntryType": "Offer",
			"FinalFields":     finalFields,
			"PreviousFields": map[string]any{
				"TakerGets": "10",
				"TakerPays": map[string]any{
					"currency": currency,
					"issuer":   issuer,
					"value":    "10",
				},
			},
		},
	}
}

// mockLedgerServiceBC extends mockLedgerService with book_changes-specific behavior.
type mockLedgerServiceBC struct {
	*mockLedgerService
	ledgers       map[uint32]types.LedgerReader
	ledgersByHash map[[32]byte]types.LedgerReader
}

func newMockLedgerServiceBC() *mockLedgerServiceBC {
	return &mockLedgerServiceBC{
		mockLedgerService: newMockLedgerService(),
		ledgers:           make(map[uint32]types.LedgerReader),
		ledgersByHash:     make(map[[32]byte]types.LedgerReader),
	}
}

type contextErrorLedgerReaderBC struct {
	*mockLedgerReaderBC
	called bool
}

func (m *contextErrorLedgerReaderBC) ForEachTransactionContext(ctx context.Context, _ func([32]byte, []byte) bool) error {
	m.called = true
	return ctx.Err()
}

func (m *mockLedgerServiceBC) GetLedgerBySequence(seq uint32) (types.LedgerReader, error) {
	if l, ok := m.ledgers[seq]; ok {
		return l, nil
	}
	return nil, errors.New("ledger not found")
}

func (m *mockLedgerServiceBC) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	if l, ok := m.ledgersByHash[hash]; ok {
		return l, nil
	}
	return nil, errors.New("ledger not found")
}

func (m *mockLedgerServiceBC) addLedger(lr *mockLedgerReaderBC) {
	m.ledgers[lr.seq] = lr
	m.ledgersByHash[lr.hash] = lr
	if lr.seq == m.closedLedgerIndex {
		m.serverInfo.ClosedLedgerHash = lr.hash
	}
}

// newTestServicesBC builds a *types.ServiceContainer wrapping the mock.
func newTestServicesBC(mock *mockLedgerServiceBC) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
}

// Tests

// TestBookChangesValidLedgerIndexVariants tests with "validated", "current", and "closed".
// Based on rippled BookChanges_test.cpp testConventionalLedgerInputStrings.
func TestBookChangesValidLedgerIndexVariants(t *testing.T) {
	mock := newMockLedgerServiceBC()
	services := newTestServicesBC(mock)

	// Add ledgers for validated (2), current (3), closed (2)
	ledger2 := newMockLedgerReaderBC(2)
	ledger2.validated = true
	mock.addLedger(ledger2)

	ledger3 := newMockLedgerReaderBC(3)
	ledger3.validated = false
	mock.addLedger(ledger3)

	method := &handlers.BookChangesMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name        string
		ledgerIndex any
		expectValid bool
	}{
		{
			name:        "validated",
			ledgerIndex: "validated",
			expectValid: true,
		},
		{
			name:        "current",
			ledgerIndex: "current",
			expectValid: false,
		},
		{
			name:        "closed",
			ledgerIndex: "closed",
			expectValid: true,
		},
		{
			name:        "integer index",
			ledgerIndex: 2,
			expectValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"ledger_index": tc.ledgerIndex,
			}
			paramsJSON, _ := json.Marshal(params)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			require.Nil(t, rpcErr, "Expected no error for ledger_index=%v", tc.ledgerIndex)
			require.NotNil(t, result)

			respJSON, _ := json.Marshal(result)
			var resp map[string]any
			json.Unmarshal(respJSON, &resp)

			if tc.expectValid {
				assert.Equal(t, true, resp["validated"])
			} else {
				assert.Equal(t, false, resp["validated"])
			}
		})
	}
}

// TestBookChangesInvalidLedger tests that a non-existent ledger returns an error.
// Based on rippled BookChanges_test.cpp testConventionalLedgerInputStrings
// (non_conventional_ledger_input case).
func TestBookChangesInvalidLedger(t *testing.T) {
	mock := newMockLedgerServiceBC()
	services := newTestServicesBC(mock)

	// Add only ledger 2 - ledger 999 does not exist
	ledger2 := newMockLedgerReaderBC(2)
	mock.addLedger(ledger2)

	method := &handlers.BookChangesMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("non-existent ledger index", func(t *testing.T) {
		params := map[string]any{
			"ledger_index": 999,
		}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr, "Expected error for non-existent ledger")
		assert.Equal(t, rpcerrors.RpcLGR_NOT_FOUND, rpcErr.Code)
	})
}

// TestBookChangesEmptyChanges tests that a ledger with no offer modifications
// returns an empty changes array.
// Based on rippled BookChanges_test.cpp testLedgerInputDefaultBehavior (ledger with no offers).
func TestBookChangesEmptyChanges(t *testing.T) {
	mock := newMockLedgerServiceBC()
	services := newTestServicesBC(mock)

	// Add a ledger with no transactions (hence no offer changes)
	ledger2 := newMockLedgerReaderBC(2)
	mock.addLedger(ledger2)

	method := &handlers.BookChangesMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := map[string]any{
		"ledger_index": "validated",
	}
	paramsJSON, _ := json.Marshal(params)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr, "Expected no error for empty ledger")
	require.NotNil(t, result)

	respJSON, _ := json.Marshal(result)
	var resp map[string]any
	json.Unmarshal(respJSON, &resp)

	changes, ok := resp["changes"].([]any)
	require.True(t, ok, "changes must be an array")
	assert.Empty(t, changes, "changes should be empty when no offers modified")
}

func TestBookChangesIgnoresOpenMetadata(t *testing.T) {
	mock := newMockLedgerServiceBC()
	for _, seq := range []uint32{2, 3} {
		ledger := newMockLedgerReaderBC(seq)
		ledger.closed = seq == 2
		ledger.validated = false
		addBookChangesTransaction(t, ledger, []any{
			bookChangesOfferNode("USD", "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", ""),
		})
		mock.addLedger(ledger)
	}
	for _, test := range []struct {
		name        string
		params      string
		wantChanges int
	}{
		{name: "default", params: `{}`},
		{name: "current", params: `{"ledger_index":"current"}`},
		{name: "legacy current", params: `{"ledger":"current"}`},
		{name: "open sequence", params: `{"ledger_index":3}`},
		{name: "closed", params: `{"ledger_index":"closed"}`, wantChanges: 1},
		{name: "closed sequence", params: `{"ledger_index":2}`, wantChanges: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newTestServicesBC(mock),
			}
			result, rpcErr := (&handlers.BookChangesMethod{}).Handle(ctx, json.RawMessage(test.params))
			require.Nil(t, rpcErr)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			var response map[string]any
			require.NoError(t, json.Unmarshal(encoded, &response))
			changes, ok := response["changes"].([]any)
			require.True(t, ok, "changes must remain an array")
			require.Len(t, changes, test.wantChanges)
			assert.Equal(t, false, response["validated"])
			if test.wantChanges != 0 {
				change := changes[0].(map[string]any)
				assert.Equal(t, "10", change["volume_a"])
				assert.Equal(t, "10", change["volume_b"])
			}
		})
	}
}

func TestBookChangesContextReadError(t *testing.T) {
	mock := newMockLedgerServiceBC()
	ledger := &contextErrorLedgerReaderBC{mockLedgerReaderBC: newMockLedgerReaderBC(2)}
	mock.ledgers[ledger.Sequence()] = ledger
	mock.ledgersByHash[ledger.Hash()] = ledger

	requestContext, cancel := context.WithCancel(context.Background())
	cancel()
	ctx := &types.RpcContext{
		Context:    requestContext,
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newTestServicesBC(mock),
	}
	params, err := json.Marshal(map[string]any{"ledger_index": 2})
	require.NoError(t, err)

	result, rpcErr := (&handlers.BookChangesMethod{}).Handle(ctx, params)

	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	assert.True(t, ledger.called)
}

func TestBookChangesMalformedTransactionReturnsInternal(t *testing.T) {
	mock := newMockLedgerServiceBC()
	ledger := newMockLedgerReaderBC(2)
	ledger.txs[[32]byte{1}] = []byte{0xff}
	mock.addLedger(ledger)
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   newTestServicesBC(mock),
	}

	result, rpcErr := (&handlers.BookChangesMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":2}`))
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
}

func TestBookChangesDomainAndOrdering(t *testing.T) {
	const (
		issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		domain = "abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"
	)

	t.Run("permissioned offer emits canonical domain", func(t *testing.T) {
		ledger := newMockLedgerReaderBC(2)
		addBookChangesTransaction(t, ledger, []any{
			bookChangesOfferNode("USD", issuer, domain),
		})

		result := handlers.ComputeBookChanges(ledger)
		changes := result["changes"].([]map[string]any)
		require.Len(t, changes, 1)
		assert.Equal(t, strings.ToUpper(domain), changes[0]["domain"])
	})

	t.Run("last fill clears an earlier domain", func(t *testing.T) {
		ledger := newMockLedgerReaderBC(2)
		addBookChangesTransaction(t, ledger, []any{
			bookChangesOfferNode("USD", issuer, domain),
			bookChangesOfferNode("USD", issuer, ""),
		})

		result := handlers.ComputeBookChanges(ledger)
		changes := result["changes"].([]map[string]any)
		require.Len(t, changes, 1)
		assert.NotContains(t, changes[0], "domain")
	})

	t.Run("changes follow canonical pair-key order", func(t *testing.T) {
		ledger := newMockLedgerReaderBC(2)
		addBookChangesTransaction(t, ledger, []any{
			bookChangesOfferNode("USD", issuer, ""),
			bookChangesOfferNode("EUR", issuer, ""),
		})

		result := handlers.ComputeBookChanges(ledger)
		changes := result["changes"].([]map[string]any)
		require.Len(t, changes, 2)
		assert.Equal(t, issuer+"/EUR", changes[0]["currency_b"])
		assert.Equal(t, issuer+"/USD", changes[1]["currency_b"])
	})
}

// TestBookChangesResponseStructure tests that the response contains the expected fields:
// type, ledger_index, ledger_hash, ledger_time, validated, and changes.
// Based on rippled BookChanges_test.cpp expected response format.
func TestBookChangesResponseStructure(t *testing.T) {
	mock := newMockLedgerServiceBC()
	services := newTestServicesBC(mock)

	ledger2 := newMockLedgerReaderBC(2)
	ledger2.closeTime = 42
	mock.addLedger(ledger2)

	method := &handlers.BookChangesMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := map[string]any{
		"ledger_index": "validated",
	}
	paramsJSON, _ := json.Marshal(params)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	respJSON, _ := json.Marshal(result)
	var resp map[string]any
	err := json.Unmarshal(respJSON, &resp)
	require.NoError(t, err)

	// Required fields per rippled book_changes response
	assert.Contains(t, resp, "type", "Response must contain 'type'")
	assert.Contains(t, resp, "ledger_index", "Response must contain 'ledger_index'")
	assert.Contains(t, resp, "ledger_hash", "Response must contain 'ledger_hash'")
	assert.Contains(t, resp, "ledger_time", "Response must contain 'ledger_time'")
	assert.Contains(t, resp, "validated", "Response must contain 'validated'")
	assert.Contains(t, resp, "changes", "Response must contain 'changes'")

	// Verify type is "bookChanges"
	assert.Equal(t, "bookChanges", resp["type"])

	// Verify ledger_index
	assert.Equal(t, float64(2), resp["ledger_index"])

	// Verify ledger_hash is a non-empty hex string
	ledgerHash, ok := resp["ledger_hash"].(string)
	assert.True(t, ok)
	assert.Len(t, ledgerHash, 64, "ledger_hash should be 64 hex chars")
	assert.Equal(t, strings.ToUpper(ledgerHash), ledgerHash, "ledger_hash should be uppercase")

	// Verify ledger_hash decodes as valid hex
	_, err = hex.DecodeString(ledgerHash)
	assert.NoError(t, err, "ledger_hash must be valid hex")

	// Verify ledger_time
	assert.Equal(t, float64(42), resp["ledger_time"])

	// Verify validated
	assert.Equal(t, true, resp["validated"])

	// Verify changes is an array
	_, ok = resp["changes"].([]any)
	assert.True(t, ok, "changes must be an array")
}

// TestBookChangesDefaultLedger tests that when no ledger_index is specified,
// the handler defaults to the current ledger (rippled lookupLedger default).
// Based on rippled BookChanges_test.cpp testLedgerInputDefaultBehavior.
func TestBookChangesDefaultLedger(t *testing.T) {
	mock := newMockLedgerServiceBC()
	services := newTestServicesBC(mock)

	ledger2 := newMockLedgerReaderBC(2)
	ledger2.validated = true
	mock.addLedger(ledger2)

	// Current ledger (index 3 in the mock) is what a no-ledger request resolves to.
	ledger3 := newMockLedgerReaderBC(3)
	mock.addLedger(ledger3)

	method := &handlers.BookChangesMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Empty params: should default to the current ledger (index 3)
	params := map[string]any{}
	paramsJSON, _ := json.Marshal(params)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr, "Expected no error when no ledger specified")
	require.NotNil(t, result)

	respJSON, _ := json.Marshal(result)
	var resp map[string]any
	json.Unmarshal(respJSON, &resp)

	assert.Equal(t, float64(3), resp["ledger_index"],
		"Default should resolve to the current ledger index")
}

// TestBookChangesServiceUnavailable tests behavior when the ledger service is not available.
func TestBookChangesServiceUnavailable(t *testing.T) {
	method := &handlers.BookChangesMethod{}

	t.Run("Services is nil", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   nil,
		}

		params := map[string]any{
			"ledger_index": "validated",
		}
		paramsJSON, _ := json.Marshal(params)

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
			"ledger_index": "validated",
		}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})
}

// TestBookChangesMethodMetadata tests the method's metadata functions.
func TestBookChangesMethodMetadata(t *testing.T) {
	method := &handlers.BookChangesMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"book_changes should be accessible to guests")
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// TestBookChangesNilParams tests that nil params are handled gracefully.
func TestBookChangesNilParams(t *testing.T) {
	mock := newMockLedgerServiceBC()
	services := newTestServicesBC(mock)

	ledger2 := newMockLedgerReaderBC(2)
	mock.addLedger(ledger2)

	// nil params default to the current ledger (index 3 in the mock).
	ledger3 := newMockLedgerReaderBC(3)
	mock.addLedger(ledger3)

	method := &handlers.BookChangesMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	result, rpcErr := method.Handle(ctx, nil)

	require.Nil(t, rpcErr, "Expected no error with nil params")
	require.NotNil(t, result)
}
