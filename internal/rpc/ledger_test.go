package rpc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockLedgerReader implements types.LedgerReader for testing
type mockLedgerReader struct {
	seq                 uint32
	hash                [32]byte
	parentHash          [32]byte
	txMapHash           [32]byte
	stateMapHash        [32]byte
	closed              bool
	validated           bool
	totalDrops          uint64
	closeTime           int64
	closeTimeResolution uint32
	closeFlags          uint8
	parentCloseTime     int64
	transactions        []struct {
		hash [32]byte
		data []byte
	}
}

type snapshotStateLedgerReader struct {
	*mockLedgerReader
	entries map[[32]byte][]byte
	calls   int
}

func (l *snapshotStateLedgerReader) ForEachLedgerStateContext(ctx context.Context, fn func([32]byte, []byte) bool) error {
	l.calls++
	for key, data := range l.entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fn(key, data) {
			break
		}
	}
	return nil
}

func (m *mockLedgerReader) Sequence() uint32            { return m.seq }
func (m *mockLedgerReader) Hash() [32]byte              { return m.hash }
func (m *mockLedgerReader) ParentHash() [32]byte        { return m.parentHash }
func (m *mockLedgerReader) IsClosed() bool              { return m.closed }
func (m *mockLedgerReader) IsValidated() bool           { return m.validated }
func (m *mockLedgerReader) TotalDrops() uint64          { return m.totalDrops }
func (m *mockLedgerReader) CloseTime() int64            { return m.closeTime }
func (m *mockLedgerReader) CloseTimeResolution() uint32 { return m.closeTimeResolution }
func (m *mockLedgerReader) CloseFlags() uint8           { return m.closeFlags }
func (m *mockLedgerReader) ParentCloseTime() int64      { return m.parentCloseTime }
func (m *mockLedgerReader) TxMapHash() [32]byte         { return m.txMapHash }
func (m *mockLedgerReader) StateMapHash() [32]byte      { return m.stateMapHash }
func (m *mockLedgerReader) ForEachTransaction(fn func(txHash [32]byte, txData []byte) bool) error {
	for _, tx := range m.transactions {
		if !fn(tx.hash, tx.data) {
			break
		}
	}
	return nil
}

// ledgerMock wraps mockLedgerService and overrides GetLedgerBySequence/GetLedgerByHash
type ledgerMock struct {
	*mockLedgerService
	getLedgerBySequenceFn func(seq uint32) (types.LedgerReader, error)
	getLedgerByHashFn     func(hash [32]byte) (types.LedgerReader, error)
	getLedgerDataFn       func(ledgerIndex string, limit uint32, marker string) (*types.LedgerDataResult, error)
}

func (m *ledgerMock) GetLedgerBySequence(seq uint32) (types.LedgerReader, error) {
	if m.getLedgerBySequenceFn != nil {
		return m.getLedgerBySequenceFn(seq)
	}
	return m.mockLedgerService.GetLedgerBySequence(seq)
}

func (m *ledgerMock) GetLedgerData(ctx context.Context, ledgerIndex string, limit uint32, marker string) (*types.LedgerDataResult, error) {
	if m.getLedgerDataFn != nil {
		return m.getLedgerDataFn(ledgerIndex, limit, marker)
	}
	return m.mockLedgerService.GetLedgerData(ctx, ledgerIndex, limit, marker)
}

func (m *ledgerMock) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	if m.getLedgerByHashFn != nil {
		return m.getLedgerByHashFn(hash)
	}
	if hash == m.serverInfo.ClosedLedgerHash {
		return m.GetLedgerBySequence(m.closedLedgerIndex)
	}
	return m.mockLedgerService.GetLedgerByHash(hash)
}

func (m *ledgerMock) GetLedgerByHashContext(ctx context.Context, hash [32]byte) (types.LedgerReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.GetLedgerByHash(hash)
}

// newDefaultLedgerReader creates a default mockLedgerReader with typical values
func newDefaultLedgerReader(seq uint32, validated bool) *mockLedgerReader {
	var hash [32]byte
	hash[0] = byte(seq)
	hash[31] = 0xAA

	var parentHash [32]byte
	if seq > 1 {
		parentHash[0] = byte(seq - 1)
		parentHash[31] = 0xAA
	}

	return &mockLedgerReader{
		seq:                 seq,
		hash:                hash,
		parentHash:          parentHash,
		closed:              validated || seq < 3,
		validated:           validated,
		totalDrops:          99999999999999980,
		closeTime:           776000030,
		closeTimeResolution: 10,
		closeFlags:          0,
		parentCloseTime:     776000020,
	}
}

func expectedLedgerHeaderHex(l *mockLedgerReader) string {
	data := make([]byte, 0, 118)
	data = binary.BigEndian.AppendUint32(data, l.Sequence())
	data = binary.BigEndian.AppendUint64(data, l.TotalDrops())
	parentHash := l.ParentHash()
	txHash := l.TxMapHash()
	stateHash := l.StateMapHash()
	data = append(data, parentHash[:]...)
	data = append(data, txHash[:]...)
	data = append(data, stateHash[:]...)
	data = binary.BigEndian.AppendUint32(data, uint32(l.ParentCloseTime()))
	data = binary.BigEndian.AppendUint32(data, uint32(l.CloseTime()))
	data = append(data, byte(l.CloseTimeResolution()), l.CloseFlags())
	return strings.ToUpper(hex.EncodeToString(data))
}

// TestLedgerBasicRequest tests basic ledger request with default params
// Based on rippled LedgerRPC_test.cpp testLedgerRequest()
func TestLedgerBasicRequest(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	reader := newDefaultLedgerReader(2, true)
	currentReader := newDefaultLedgerReader(3, false)
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		switch seq {
		case 2:
			return reader, nil
		case 3:
			return currentReader, nil
		}
		return nil, svcerr.ErrLedgerNotFound
	}
	mock.getLedgerDataFn = func(string, uint32, string) (*types.LedgerDataResult, error) {
		return &types.LedgerDataResult{}, nil
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("Default params returns closed and open summaries", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, nil)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		closed := resp["closed"].(map[string]any)["ledger"].(map[string]any)
		open := resp["open"].(map[string]any)["ledger"].(map[string]any)
		assert.Equal(t, true, closed["closed"])
		assert.Equal(t, "2", closed["ledger_index"])
		assert.Contains(t, closed, "ledger_hash")
		assert.Equal(t, map[string]any{
			"parent_hash":  handlers.FormatLedgerHash(currentReader.ParentHash()),
			"ledger_index": "3",
			"closed":       false,
		}, open)
	})

	t.Run("Default params ignore dump flags", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"full":true,"accounts":true,"transactions":true}`))
		require.Nil(t, rpcErr)
		resp := resultToMap(t, result)
		assert.Contains(t, resp, "closed")
		assert.Contains(t, resp, "open")
		assert.NotContains(t, resp, "ledger")
	})

	for _, params := range []string{
		`{"ledger_index":""}`,
		`{"ledger":""}`,
	} {
		t.Run("Empty index selects current "+params, func(t *testing.T) {
			result, rpcErr := method.Handle(ctx, json.RawMessage(params))
			require.Nil(t, rpcErr)
			resp := resultToMap(t, result)
			assert.NotContains(t, resp, "closed")
			assert.NotContains(t, resp, "open")
			assert.Equal(t, float64(3), resp["ledger_current_index"])
		})
	}

	for _, params := range []string{
		`{"ledger_index":null}`,
		`{"ledger_hash":""}`,
		`{"ledger_hash":null}`,
		`{"ledger":null}`,
	} {
		t.Run("Invalid present selector "+params, func(t *testing.T) {
			result, rpcErr := method.Handle(ctx, json.RawMessage(params))
			require.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		})
	}

	t.Run("Empty index does not bypass dump permission", func(t *testing.T) {
		_, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"","full":true}`))
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcNO_PERMISSION, rpcErr.Code)
	})

	t.Run("Malformed selector precedes dump permission", func(t *testing.T) {
		_, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_hash":"DEADBEEF","full":true}`))
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	})

	t.Run("Queue requires open ledger", func(t *testing.T) {
		_, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"validated","queue":true}`))
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)

		_, rpcErr = method.Handle(ctx, json.RawMessage(`{"ledger_index":"current","queue":true}`))
		require.Nil(t, rpcErr)
	})

	t.Run("Selected current response shape", func(t *testing.T) {
		for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
			ctx.ApiVersion = apiVersion
			result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"current"}`))
			require.Nil(t, rpcErr)
			ledgerIndex := any("3")
			if apiVersion > 1 {
				ledgerIndex = float64(3)
			}
			assert.Equal(t, map[string]any{
				"ledger": map[string]any{
					"parent_hash":  handlers.FormatLedgerHash(currentReader.ParentHash()),
					"ledger_index": ledgerIndex,
					"closed":       false,
				},
				"ledger_current_index": float64(3),
				"validated":            false,
			}, resultToMap(t, result))
		}
		ctx.ApiVersion = types.ApiVersion1
	})

	t.Run("Selected binary response shape", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"current","binary":true}`))
		require.Nil(t, rpcErr)
		assert.Equal(t, map[string]any{
			"ledger":               map[string]any{"closed": false},
			"ledger_current_index": float64(3),
			"validated":            false,
		}, resultToMap(t, result))

		result, rpcErr = method.Handle(ctx, json.RawMessage(`{"ledger_index":"validated","binary":true}`))
		require.Nil(t, rpcErr)
		assert.Equal(t, map[string]any{
			"ledger": map[string]any{
				"closed":      true,
				"ledger_data": expectedLedgerHeaderHex(reader),
			},
			"ledger_hash":  handlers.FormatLedgerHash(reader.Hash()),
			"ledger_index": float64(2),
			"validated":    true,
		}, resultToMap(t, result))
	})

	t.Run("Open full response omits closed", func(t *testing.T) {
		ctx.Role = types.RoleAdmin
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"current","full":true}`))
		require.Nil(t, rpcErr)
		closeTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(currentReader.CloseTime()) * time.Second)
		assert.Equal(t, map[string]any{
			"ledger": map[string]any{
				"accountState":          []any{},
				"account_hash":          handlers.FormatLedgerHash(currentReader.StateMapHash()),
				"close_flags":           float64(currentReader.CloseFlags()),
				"close_time":            float64(currentReader.CloseTime()),
				"close_time_human":      protocol.FormatCloseTimeHuman(closeTime),
				"close_time_iso":        closeTime.Format(time.RFC3339),
				"close_time_resolution": float64(currentReader.CloseTimeResolution()),
				"ledger_hash":           handlers.FormatLedgerHash(currentReader.Hash()),
				"ledger_index":          "3",
				"parent_close_time":     float64(currentReader.ParentCloseTime()),
				"parent_hash":           handlers.FormatLedgerHash(currentReader.ParentHash()),
				"total_coins":           "99999999999999980",
				"transaction_hash":      handlers.FormatLedgerHash(currentReader.TxMapHash()),
				"transactions":          []any{},
			},
			"ledger_current_index": float64(3),
			"validated":            false,
		}, resultToMap(t, result))
		ctx.Role = types.RoleGuest
	})

	t.Run("Deprecated type field emits warning", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"type":"ledger"}`))
		require.Nil(t, rpcErr)
		warnings := resultToMap(t, result)["warnings"].([]any)
		require.Len(t, warnings, 1)
		warning, ok := warnings[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(types.WarningFieldsDeprecated), warning["id"])
	})

	t.Run("Numeric ledger_index", func(t *testing.T) {
		params := map[string]any{
			"ledger_index": 2,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		ledger := resp["ledger"].(map[string]any)
		assert.Equal(t, true, ledger["closed"])
		assert.Equal(t, "2", ledger["ledger_index"])
	})

	t.Run("String numeric ledger_index", func(t *testing.T) {
		params := map[string]any{
			"ledger_index": "2",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		ledger := resp["ledger"].(map[string]any)
		assert.Equal(t, true, ledger["closed"])
		assert.Equal(t, "2", ledger["ledger_index"])
	})
}

// TestLedgerBadInput tests bad input handling for ledger method
// Based on rippled LedgerRPC_test.cpp testBadInput()
func TestLedgerBadInput(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	reader := newDefaultLedgerReader(2, true)
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		if seq <= 2 {
			return reader, nil
		}
		return nil, errors.New("ledger not found")
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name        string
		params      any
		expectError bool
	}{
		{
			name:        "Invalid string ledger_index (potato)",
			params:      map[string]any{"ledger_index": "potato"},
			expectError: true,
		},
		{
			name:        "Non-existent ledger_index",
			params:      map[string]any{"ledger_index": 10},
			expectError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(tc.params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			if tc.expectError {
				assert.Nil(t, result)
				require.NotNil(t, rpcErr, "Expected RPC error")
			}
		})
	}
}

// TestLedgerSelectorErrorPrecedesBooleanError mirrors rippled 3.5.0, where
// the ledger selector is parsed before the boolean options.
func TestLedgerSelectorErrorPrecedesBooleanError(t *testing.T) {
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: &ledgerMock{mockLedgerService: newMockLedgerService()}}),
	}
	tests := []struct {
		params  string
		message string
	}{
		{`{"ledger_index":{},"full":"yes"}`, "Invalid field 'ledger_index', not string or number."},
		{`{"ledger_index":"potato","transactions":1}`, "Invalid field 'ledger_index', not string or number."},
		{`{"ledger_hash":1,"expand":null}`, "Invalid field 'ledger_hash', not hex string."},
		{`{"ledger_index":1,"ledger_hash":"` + strings.Repeat("A", 64) + `","binary":"x"}`, "Exactly one of 'ledger_hash' or 'ledger_index' can be specified."},
		{`{"ledger_index":"validated","queue":"x"}`, "Invalid parameters."},
	}
	for _, tc := range tests {
		t.Run(tc.params, func(t *testing.T) {
			result, rpcErr := (&handlers.LedgerMethod{}).Handle(ctx, json.RawMessage(tc.params))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, "invalidParams", rpcErr.ErrorString)
			assert.Equal(t, tc.message, rpcErr.Message)
		})
	}
}

// TestLedgerCurrentRequest tests ledger_index "current" requests
// Based on rippled LedgerRPC_test.cpp testLedgerCurrent() and testLedgerRequest()
func TestLedgerCurrentRequest(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	currentReader := newDefaultLedgerReader(3, false)
	currentReader.closed = false
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		if seq == 3 {
			return currentReader, nil
		}
		return nil, errors.New("not found")
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := map[string]any{
		"ledger_index": "current",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
	require.NotNil(t, result)

	resp := resultToMap(t, result)
	ledger := resp["ledger"].(map[string]any)
	assert.Equal(t, false, ledger["closed"])
	assert.Equal(t, "3", ledger["ledger_index"])
	// Current ledger should not be validated
	assert.Equal(t, false, resp["validated"])
	assert.Equal(t, float64(3), resp["ledger_current_index"])
	assert.NotContains(t, resp, "ledger_hash")
	assert.NotContains(t, resp, "ledger_index")
}

// TestLedgerFullOption tests the full option with transactions and expand
// Based on rippled LedgerRPC_test.cpp testLedgerFull()
func TestLedgerFullOption(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	reader := newDefaultLedgerReader(2, true)
	// Add some mock transactions
	var txHash1, txHash2 [32]byte
	txHash1[0] = 0x01
	txHash2[0] = 0x02
	storedTxData, err := json.Marshal(handlers.StoredTransaction{
		TxJSON: map[string]any{
			"TransactionType": "Payment",
			"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination":     "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
			"Amount":          "100",
			"Fee":             "10",
			"Sequence":        1,
			"SigningPubKey":   "",
		},
		Meta: map[string]any{"TransactionResult": "tesSUCCESS"},
	})
	require.NoError(t, err)
	reader.transactions = []struct {
		hash [32]byte
		data []byte
	}{
		{hash: txHash1, data: storedTxData},
		{hash: txHash2, data: storedTxData},
	}

	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		if seq == 2 {
			return reader, nil
		}
		return nil, errors.New("not found")
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("Transactions true returns tx hashes", func(t *testing.T) {
		params := map[string]any{
			"ledger_index": 2,
			"transactions": true,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		ledger := resp["ledger"].(map[string]any)
		assert.Contains(t, ledger, "transactions")
		txs := ledger["transactions"].([]any)
		assert.Equal(t, 2, len(txs))
		// Without expand, should be hash strings
		_, isString := txs[0].(string)
		assert.True(t, isString, "Without expand, transactions should be hash strings")
	})

	t.Run("Transactions true with expand returns objects", func(t *testing.T) {
		params := map[string]any{
			"ledger_index": 2,
			"transactions": true,
			"expand":       true,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		ledger := resp["ledger"].(map[string]any)
		assert.Contains(t, ledger, "transactions")
		txs := ledger["transactions"].([]any)
		assert.Equal(t, 2, len(txs))
		// With expand, should be objects with hash field
		txObj, isMap := txs[0].(map[string]any)
		assert.True(t, isMap, "With expand, transactions should be objects")
		assert.Contains(t, txObj, "hash")
	})
}

func TestLedgerExpandedSyntheticMetadataForAccountDelete(t *testing.T) {
	storedTxData, err := json.Marshal(handlers.StoredTransaction{
		TxJSON: map[string]any{
			"TransactionType": "AccountDelete",
			"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination":     "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
			"Fee":             "10",
			"Sequence":        1,
			"SigningPubKey":   "",
		},
		Meta: map[string]any{
			"AffectedNodes":     []any{},
			"DeliveredAmount":   "25",
			"TransactionResult": "tesSUCCESS",
		},
	})
	require.NoError(t, err)

	reader := newDefaultLedgerReader(2, true)
	reader.transactions = []struct {
		hash [32]byte
		data []byte
	}{{hash: [32]byte{1}, data: storedTxData}}
	mock := &ledgerMock{mockLedgerService: newMockLedgerService()}
	mock.getLedgerBySequenceFn = func(sequence uint32) (types.LedgerReader, error) {
		require.Equal(t, uint32(2), sequence)
		return reader, nil
	}
	mock.getLedgerDataFn = func(string, uint32, string) (*types.LedgerDataResult, error) {
		return &types.LedgerDataResult{}, nil
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
	method := &handlers.LedgerMethod{}

	for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
		metaKey := "metaData"
		if apiVersion > 1 {
			metaKey = "meta"
		}
		for _, tc := range []struct {
			name   string
			role   types.Role
			params string
		}{
			{name: "expanded", role: types.RoleGuest, params: `{"ledger_index":2,"transactions":true,"expand":true}`},
			{name: "full admin", role: types.RoleAdmin, params: `{"ledger_index":2,"full":true}`},
		} {
			t.Run(tc.name+"/api_v"+strconv.Itoa(apiVersion), func(t *testing.T) {
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       tc.role,
					ApiVersion: apiVersion,
					Services:   services,
				}
				result, rpcErr := method.Handle(ctx, json.RawMessage(tc.params))
				require.Nil(t, rpcErr)
				ledger := result.(map[string]any)["ledger"].(map[string]any)
				transactions := ledger["transactions"].([]any)
				require.Len(t, transactions, 1)
				entry := transactions[0].(map[string]any)
				meta := entry[metaKey].(map[string]any)
				assert.Equal(t, "25", meta["delivered_amount"])
				assert.Equal(t, "tesSUCCESS", meta["TransactionResult"])
			})
		}
	}
}

func TestLedgerExpandedSyntheticMetadataForNFTAndMPT(t *testing.T) {
	nftTxJSON, nftMeta, _, nftMetaBlob, nftID := nftSyntheticRPCFixture(t)
	mptTxJSON, mptMeta, _, mptMetaBlob, mptID := mptSyntheticRPCFixture(t)

	fixtures := []struct {
		txJSON   map[string]any
		meta     map[string]any
		metaBlob []byte
		txType   string
		field    string
		want     string
	}{
		{
			txJSON:   nftTxJSON,
			meta:     nftMeta,
			metaBlob: nftMetaBlob,
			txType:   "NFTokenMint",
			field:    "nftoken_id",
			want:     nftID,
		},
		{
			txJSON:   mptTxJSON,
			meta:     mptMeta,
			metaBlob: mptMetaBlob,
			txType:   "MPTokenIssuanceCreate",
			field:    "mpt_issuance_id",
			want:     mptID,
		},
	}

	reader := newDefaultLedgerReader(2, true)
	reader.transactions = make([]struct {
		hash [32]byte
		data []byte
	}, len(fixtures))
	for i, fixture := range fixtures {
		stored, err := json.Marshal(handlers.StoredTransaction{
			TxJSON: fixture.txJSON,
			Meta:   fixture.meta,
		})
		require.NoError(t, err)
		reader.transactions[i] = struct {
			hash [32]byte
			data []byte
		}{hash: [32]byte{byte(i + 1)}, data: stored}
	}

	mock := &ledgerMock{mockLedgerService: newMockLedgerService()}
	mock.getLedgerBySequenceFn = func(sequence uint32) (types.LedgerReader, error) {
		require.Equal(t, uint32(2), sequence)
		return reader, nil
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
	method := &handlers.LedgerMethod{}

	for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
		t.Run("json/api_v"+strconv.Itoa(apiVersion), func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: apiVersion,
				Services:   services,
			}
			result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":2,"transactions":true,"expand":true}`))
			require.Nil(t, rpcErr)
			ledger := result.(map[string]any)["ledger"].(map[string]any)
			transactions := ledger["transactions"].([]any)
			require.Len(t, transactions, len(fixtures))

			for i, transaction := range transactions {
				fixture := fixtures[i]
				entry := transaction.(map[string]any)
				metaKey := "metaData"
				var txJSON map[string]any
				if apiVersion > 1 {
					metaKey = "meta"
					var ok bool
					txJSON, ok = entry["tx_json"].(map[string]any)
					require.True(t, ok)
				} else {
					txJSON = entry
					require.NotContains(t, entry, "tx_json")
				}

				assert.Equal(t, fixture.txType, txJSON["TransactionType"])
				meta, ok := entry[metaKey].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, fixture.want, meta[fixture.field])
				if fixture.field == "nftoken_id" {
					assert.NotContains(t, meta, "mpt_issuance_id")
				} else {
					assert.NotContains(t, meta, "nftoken_id")
				}
			}
		})

		t.Run("binary/api_v"+strconv.Itoa(apiVersion), func(t *testing.T) {
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: apiVersion,
				Services:   services,
			}
			result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":2,"transactions":true,"expand":true,"binary":true}`))
			require.Nil(t, rpcErr)
			ledger := result.(map[string]any)["ledger"].(map[string]any)
			transactions := ledger["transactions"].([]any)
			require.Len(t, transactions, len(fixtures))

			metaKey := "meta"
			if apiVersion > 1 {
				metaKey = "meta_blob"
			}
			for i, transaction := range transactions {
				entry := transaction.(map[string]any)
				require.Contains(t, entry, "tx_blob")
				metaBlob, ok := entry[metaKey].(string)
				require.True(t, ok)
				assert.Equal(t, strings.ToUpper(hex.EncodeToString(fixtures[i].metaBlob)), metaBlob)
				assert.NotContains(t, entry, "nftoken_id")
				assert.NotContains(t, entry, "mpt_issuance_id")
				if apiVersion > 1 {
					assert.NotContains(t, entry, "meta")
				} else {
					assert.NotContains(t, entry, "meta_blob")
				}
			}
		})
	}
}

func TestLedgerExpandedTransactionsStopAtMalformedLeaf(t *testing.T) {
	storedTxData, err := json.Marshal(handlers.StoredTransaction{
		TxJSON: map[string]any{
			"TransactionType": "Payment",
			"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination":     "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
			"Amount":          "100",
			"Fee":             "10",
			"Sequence":        1,
			"SigningPubKey":   "",
		},
		Meta: map[string]any{"TransactionResult": "tesSUCCESS"},
	})
	require.NoError(t, err)

	reader := newDefaultLedgerReader(2, true)
	reader.transactions = []struct {
		hash [32]byte
		data []byte
	}{
		{hash: [32]byte{1}, data: storedTxData},
		{hash: [32]byte{2}, data: []byte{0xff}},
		{hash: [32]byte{3}, data: storedTxData},
	}
	mock := &ledgerMock{mockLedgerService: newMockLedgerService()}
	mock.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) {
		return reader, nil
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	result, rpcErr := (&handlers.LedgerMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":2,"transactions":true,"expand":true}`))
	require.Nil(t, rpcErr)
	response := result.(map[string]any)
	ledgerResult := response["ledger"].(map[string]any)
	txs := ledgerResult["transactions"].([]any)
	require.Len(t, txs, 1)
	first := txs[0].(map[string]any)
	assert.Equal(t, "0100000000000000000000000000000000000000000000000000000000000000", first["hash"])
}

func TestLedgerExpandedDeliveredAmountHistoricalCloseTime(t *testing.T) {
	tests := []struct {
		name              string
		closeTime         int64
		expectedDelivered string
	}{
		{
			name:              "at close-time cutoff",
			closeTime:         446_000_000,
			expectedDelivered: "unavailable",
		},
		{
			name:              "after close-time cutoff",
			closeTime:         446_000_001,
			expectedDelivered: "100",
		},
	}

	for _, tc := range tests {
		for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
			apiName := "api_v1"
			metaKey := "metaData"
			if apiVersion == types.ApiVersion2 {
				apiName = "api_v2"
				metaKey = "meta"
			}
			t.Run(tc.name+"/"+apiName, func(t *testing.T) {
				txData, err := json.Marshal(handlers.StoredTransaction{
					TxJSON: map[string]any{
						"TransactionType": "Payment",
						"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"Destination":     "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
						"Amount":          "100",
						"Fee":             "10",
						"Sequence":        1,
						"SigningPubKey":   "",
					},
					Meta: map[string]any{"TransactionResult": "tesSUCCESS"},
				})
				require.NoError(t, err)

				reader := newDefaultLedgerReader(4_594_094, true)
				reader.closeTime = tc.closeTime
				reader.transactions = []struct {
					hash [32]byte
					data []byte
				}{
					{hash: [32]byte{1}, data: txData},
				}
				mock := &ledgerMock{mockLedgerService: newMockLedgerService()}
				mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
					require.Equal(t, uint32(4_594_094), seq)
					return reader, nil
				}
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: apiVersion,
					Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
				}
				params := json.RawMessage(`{"ledger_index":4594094,"transactions":true,"expand":true}`)

				result, rpcErr := (&handlers.LedgerMethod{}).Handle(ctx, params)
				require.Nil(t, rpcErr)
				response := result.(map[string]any)
				ledger := response["ledger"].(map[string]any)
				entry := ledger["transactions"].([]any)[0].(map[string]any)
				meta := entry[metaKey].(map[string]any)
				require.Equal(t, tc.expectedDelivered, meta["delivered_amount"])
			})
		}
	}
}

// TestLedgerAccountsOption tests the accounts option
// Based on rippled LedgerRPC_test.cpp testLedgerAccounts()
func TestLedgerAccountsOption(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	reader := newDefaultLedgerReader(2, true)
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		if seq == 2 {
			return reader, nil
		}
		return nil, errors.New("not found")
	}
	// One account-state node to dump on the permitted path.
	stateIndex := "00000000000000000000000000000000000000000000000000000000DEADBEEF"
	accountRootBlob, decErr := hex.DecodeString(
		"1100612200000000240000000125000000016240000000000F424081140000000000000000000000000000000000000001")
	require.NoError(t, decErr)
	var dataSelector string
	var dumpLimit uint32
	mock.getLedgerDataFn = func(ledgerIndex string, limit uint32, marker string) (*types.LedgerDataResult, error) {
		dataSelector = ledgerIndex
		dumpLimit = limit
		return &types.LedgerDataResult{
			LedgerIndex: 2,
			State: []types.LedgerDataItem{
				{Index: stateIndex, Data: accountRootBlob},
			},
		}, nil
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}

	// full implies expand + transactions + accounts, so the state dump is
	// expanded SLE JSON (LedgerToJson.cpp isFull/isExpanded).
	params := map[string]any{
		"ledger_index": 2,
		"full":         true,
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	// A non-unlimited (guest) role is denied: rippled gates accounts/full
	// behind isUnlimited else rpcNO_PERMISSION (LedgerHandler.cpp:66-72).
	guestCtx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}
	_, rpcErr := method.Handle(guestCtx, paramsJSON)
	require.NotNil(t, rpcErr, "guest must be denied the full/accounts dump")
	assert.Equal(t, rpcerrors.RpcNO_PERMISSION, rpcErr.Code)

	// An unlimited (admin) role is permitted and dumps the state into the
	// ledger object's accountState array.
	adminCtx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}
	result, rpcErr := method.Handle(adminCtx, paramsJSON)
	require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
	require.NotNil(t, result)

	resp := resultToMap(t, result)
	ledgerObj, ok := resp["ledger"].(map[string]any)
	require.True(t, ok, "ledger object present")
	state, ok := ledgerObj["accountState"].([]any)
	require.True(t, ok, "accountState array present")
	require.Len(t, state, 1)
	entry := state[0].(map[string]any)
	assert.Equal(t, stateIndex, entry["index"])
	assert.Equal(t, "AccountRoot", entry["LedgerEntryType"])
	wantSelector := hex.EncodeToString(reader.hash[:])
	assert.Equal(t, wantSelector, dataSelector)
	assert.Equal(t, uint32(256), dumpLimit, "full state walks must use a positive page size")

	openBase := newDefaultLedgerReader(3, false)
	openBase.closed = false
	openReader := &snapshotStateLedgerReader{
		mockLedgerReader: openBase,
		entries: map[[32]byte][]byte{
			{0x42}: accountRootBlob,
		},
	}
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		switch seq {
		case 2:
			return reader, nil
		case 3:
			return openReader, nil
		default:
			return nil, svcerr.ErrLedgerNotFound
		}
	}
	dataSelector = ""
	currentParams, err := json.Marshal(map[string]any{
		"ledger_index": "current",
		"accounts":     true,
		"expand":       true,
	})
	require.NoError(t, err)
	result, rpcErr = method.Handle(adminCtx, currentParams)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
	assert.Empty(t, dataSelector)
	assert.Equal(t, 1, openReader.calls)

	openReader.entries = map[[32]byte][]byte{{0x43}: {1, 2, 3}}
	result, rpcErr = method.Handle(adminCtx, currentParams)
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
}

func TestLedgerQueueRequiresOpenSelector(t *testing.T) {
	mock := &ledgerMock{mockLedgerService: newMockLedgerService()}
	closed := newDefaultLedgerReader(2, true)
	open := newDefaultLedgerReader(3, false)
	mock.getLedgerBySequenceFn = func(sequence uint32) (types.LedgerReader, error) {
		switch sequence {
		case 2:
			return closed, nil
		case 3:
			return open, nil
		default:
			return nil, errors.New("not found")
		}
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}
	method := &handlers.LedgerMethod{}

	result, rpcErr := method.Handle(ctx, json.RawMessage(`{"ledger_index":"validated","queue":true}`))
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Invalid parameters.", rpcErr.Message)

	result, rpcErr = method.Handle(ctx, json.RawMessage(`{"ledger_index":"current","queue":true}`))
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
}

// TestLedgerLookupByHash tests ledger lookup by hash
// Based on rippled LedgerRPC_test.cpp testLookupLedger() hash section
func TestLedgerLookupByHash(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	reader := newDefaultLedgerReader(2, true)
	var expectedHash [32]byte
	expectedHash[0] = 0x4B
	expectedHash[1] = 0xC5
	reader.hash = expectedHash

	mock.getLedgerByHashFn = func(hash [32]byte) (types.LedgerReader, error) {
		if hash == expectedHash {
			return reader, nil
		}
		return nil, svcerr.ErrLedgerNotFound
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	hashStr := hex.EncodeToString(expectedHash[:])

	t.Run("Valid hash lookup", func(t *testing.T) {
		params := map[string]any{
			"ledger_hash": hashStr,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		assert.Contains(t, resp, "ledger")
		assert.Contains(t, resp, "ledger_hash")
	})

	t.Run("case variants cannot override a ledger hash lookup", func(t *testing.T) {
		params, err := json.Marshal(map[string]any{
			"ledger_hash": hashStr, "LEDGER_INDEX": []int{}, "FULL": true,
		})
		require.NoError(t, err)
		result, rpcErr := method.Handle(ctx, params)
		require.Nil(t, rpcErr)
		assert.Contains(t, resultToMap(t, result), "ledger_hash")
	})

	t.Run("Invalid hash - too long", func(t *testing.T) {
		params := map[string]any{
			"ledger_hash": "DEADBEEF" + hashStr,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
	})

	t.Run("Invalid hash - non-hex characters", func(t *testing.T) {
		params := map[string]any{
			"ledger_hash": "2E81FC6EC0DD943197EGC7E3FBE9AE307F2775F2F7485BB37307984C3C0F2340",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
	})

	t.Run("Valid hash format but not found", func(t *testing.T) {
		params := map[string]any{
			"ledger_hash": "8C3EEDB3124D92E49E75D81A8826A2E65A75FD71FC3FD6F36FEB803C5F1D812D",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcLGR_NOT_FOUND, rpcErr.Code)
	})

	for _, tc := range []struct {
		name    string
		hash    string
		code    int
		message string
	}{
		{name: "zero hash is looked up", hash: "0", code: rpcerrors.RpcLGR_NOT_FOUND, message: "ledgerNotFound"},
		{name: "short hash is malformed", hash: "00", code: rpcerrors.RpcINVALID_PARAMS, message: "Invalid field 'ledger_hash', not hex string."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paramsJSON, err := json.Marshal(map[string]any{"ledger_hash": tc.hash})
			require.NoError(t, err)
			result, rpcErr := method.Handle(ctx, paramsJSON)
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.code, rpcErr.Code)
			assert.Equal(t, tc.message, rpcErr.Message)
		})
	}

	t.Run("Storage failure", func(t *testing.T) {
		mock.getLedgerByHashFn = func([32]byte) (types.LedgerReader, error) {
			return nil, errors.New("storage unavailable")
		}
		paramsJSON, err := json.Marshal(map[string]any{"ledger_hash": hashStr})
		require.NoError(t, err)
		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	})
}

// TestLedgerResponseStructure tests that the response contains all expected fields
// Based on rippled LedgerRPC_test.cpp testLookupLedger() verifying response shape
func TestLedgerResponseStructure(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	reader := newDefaultLedgerReader(2, true)

	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		if seq == 2 {
			return reader, nil
		}
		return nil, errors.New("not found")
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := map[string]any{
		"ledger_index": "validated",
	}
	result := handleSuccess(t, method, ctx, params)
	require.NotNil(t, result)

	closeTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(reader.CloseTime()) * time.Second)
	assert.Equal(t, map[string]any{
		"ledger": map[string]any{
			"account_hash":          handlers.FormatLedgerHash(reader.StateMapHash()),
			"close_flags":           float64(reader.CloseFlags()),
			"close_time":            float64(reader.CloseTime()),
			"close_time_human":      protocol.FormatCloseTimeHuman(closeTime),
			"close_time_iso":        closeTime.Format(time.RFC3339),
			"close_time_resolution": float64(reader.CloseTimeResolution()),
			"closed":                true,
			"ledger_hash":           handlers.FormatLedgerHash(reader.Hash()),
			"ledger_index":          "2",
			"parent_close_time":     float64(reader.ParentCloseTime()),
			"parent_hash":           handlers.FormatLedgerHash(reader.ParentHash()),
			"total_coins":           "99999999999999980",
			"transaction_hash":      handlers.FormatLedgerHash(reader.TxMapHash()),
		},
		"ledger_hash":  handlers.FormatLedgerHash(reader.Hash()),
		"ledger_index": float64(2),
		"validated":    true,
	}, resultToMap(t, result))
}

func TestLedgerExpandedTransactionMetadataDependsOnClosedState(t *testing.T) {
	const hashByte = 0xA1
	transactionData := marshalStoredTransaction(
		t,
		validStoredPaymentTransaction(),
		validStoredMetadata(),
		true,
	)
	wantTxBlob, err := binarycodec.Encode(validStoredPaymentTransaction())
	require.NoError(t, err)
	wantMetaBlob, err := binarycodec.Encode(validStoredMetadata())
	require.NoError(t, err)

	closed := newDefaultLedgerReader(2, true)
	closed.transactions = append(closed.transactions, struct {
		hash [32]byte
		data []byte
	}{hash: [32]byte{hashByte}, data: transactionData})
	open := newDefaultLedgerReader(3, false)
	open.transactions = append(open.transactions, struct {
		hash [32]byte
		data []byte
	}{hash: [32]byte{hashByte}, data: transactionData})

	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
		getLedgerBySequenceFn: func(seq uint32) (types.LedgerReader, error) {
			switch seq {
			case closed.seq:
				return closed, nil
			case open.seq:
				return open, nil
			default:
				return nil, svcerr.ErrLedgerNotFound
			}
		},
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
	method := &handlers.LedgerMethod{}

	for _, test := range []struct {
		name        string
		ledgerIndex string
		wantMeta    bool
	}{
		{name: "closed", ledgerIndex: "validated", wantMeta: true},
		{name: "open", ledgerIndex: "current", wantMeta: false},
	} {
		for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
			for _, binary := range []bool{false, true} {
				name := test.name
				if apiVersion > 1 {
					name += "/v2"
				} else {
					name += "/v1"
				}
				if binary {
					name += "/binary"
				} else {
					name += "/json"
				}
				t.Run(name, func(t *testing.T) {
					ctx := &types.RpcContext{
						Context:    context.Background(),
						Role:       types.RoleGuest,
						ApiVersion: apiVersion,
						Services:   services,
					}
					params, err := json.Marshal(map[string]any{
						"ledger_index": test.ledgerIndex,
						"transactions": true,
						"expand":       true,
						"binary":       binary,
					})
					require.NoError(t, err)

					result, rpcErr := method.Handle(ctx, params)
					require.Nil(t, rpcErr)
					response := resultToMap(t, result)
					ledgerJSON, ok := response["ledger"].(map[string]any)
					require.True(t, ok)
					transactions, ok := ledgerJSON["transactions"].([]any)
					require.True(t, ok)
					require.Len(t, transactions, 1)
					transaction, ok := transactions[0].(map[string]any)
					require.True(t, ok)
					if binary {
						assert.Equal(t, wantTxBlob, transaction["tx_blob"])
					} else if apiVersion > 1 {
						txJSON, ok := transaction["tx_json"].(map[string]any)
						require.True(t, ok)
						assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", txJSON["Account"])
						assert.Equal(t, "1000000", txJSON["DeliverMax"])
						assert.NotContains(t, txJSON, "Amount")
					} else {
						assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", transaction["Account"])
						assert.Equal(t, "1000000", transaction["Amount"])
					}
					if test.wantMeta {
						metaField := "metaData"
						if apiVersion > 1 {
							metaField = "meta"
						}
						if binary {
							if apiVersion > 1 {
								metaField = "meta_blob"
							} else {
								metaField = "meta"
							}
						}
						if binary {
							assert.Equal(t, wantMetaBlob, transaction[metaField])
						} else {
							metadata, ok := transaction[metaField].(map[string]any)
							require.True(t, ok)
							assert.Equal(t, "tesSUCCESS", metadata["TransactionResult"])
						}
						assert.Contains(t, transaction, metaField)
					} else {
						assert.NotContains(t, transaction, "meta")
						assert.NotContains(t, transaction, "meta_blob")
						assert.NotContains(t, transaction, "metaData")
					}
				})
			}
		}
	}
}

// TestLedgerServiceUnavailable tests behavior when ledger service is not available
func TestLedgerServiceUnavailable(t *testing.T) {
	method := &handlers.LedgerMethod{}

	t.Run("Nil services", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   nil,
		}

		result, rpcErr := method.Handle(ctx, nil)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})

	t.Run("Nil ledger in services", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: nil}),
		}

		result, rpcErr := method.Handle(ctx, nil)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})
}

// TestLedgerNilLedgerReturned tests behavior when GetLedgerBySequence returns nil
func TestLedgerNilLedgerReturned(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		return nil, errors.New("not found")
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	result, rpcErr := method.Handle(ctx, nil)
	assert.Nil(t, result)
	require.NotNil(t, rpcErr, "Expected error when no ledger is found")
}

// TestLedgerMethodMetadata tests the method's metadata
func TestLedgerMethodMetadata(t *testing.T) {
	method := &handlers.LedgerMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"ledger should be accessible to guests")
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// TestLedgerLookupByIndex tests ledger lookup by various ledger_index values
// Based on rippled LedgerRPC_test.cpp testLookupLedger() ledger_index section
func TestLedgerLookupByIndex(t *testing.T) {
	mock := &ledgerMock{
		mockLedgerService: newMockLedgerService(),
	}

	readers := map[uint32]*mockLedgerReader{
		1: newDefaultLedgerReader(1, true),
		2: newDefaultLedgerReader(2, true),
		3: newDefaultLedgerReader(3, false),
	}
	readers[3].closed = false

	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		if r, ok := readers[seq]; ok {
			return r, nil
		}
		return nil, errors.New("not found")
	}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	method := &handlers.LedgerMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	t.Run("closed keyword", func(t *testing.T) {
		params := map[string]any{"ledger_index": "closed"}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		assert.Contains(t, resp, "ledger")
		assert.Contains(t, resp, "ledger_hash")
	})

	t.Run("validated keyword", func(t *testing.T) {
		params := map[string]any{"ledger_index": "validated"}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		assert.Contains(t, resp, "ledger")
		assert.Contains(t, resp, "ledger_hash")
	})

	t.Run("current keyword", func(t *testing.T) {
		params := map[string]any{"ledger_index": "current"}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "Expected no error, got: %v", rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		ledger := resp["ledger"].(map[string]any)
		assert.Equal(t, "3", ledger["ledger_index"])
	})

	t.Run("invalid keyword", func(t *testing.T) {
		params := map[string]any{"ledger_index": "invalid"}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
	})

	t.Run("Numeric index 1", func(t *testing.T) {
		params := map[string]any{"ledger_index": 1}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		require.NotNil(t, result)

		resp := resultToMap(t, result)
		ledger := resp["ledger"].(map[string]any)
		assert.Equal(t, "1", ledger["ledger_index"])
	})

	t.Run("Numeric index out of range", func(t *testing.T) {
		params := map[string]any{"ledger_index": 7}
		paramsJSON, _ := json.Marshal(params)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcLGR_NOT_FOUND, rpcErr.Code, "Should return lgrNotFound error")
	})
}

// resultToMap is a test helper that converts a handler result to map[string]interface{}
func resultToMap(t *testing.T, result any) map[string]any {
	t.Helper()
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)
	return resp
}
