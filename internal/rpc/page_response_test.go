package rpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestLedgerDataRawEntryProjection(t *testing.T) {
	mock := &ledgerDataMock{mockLedgerService: newMockLedgerService()}
	mock.getLedgerDataFn = func(string, uint32, string) (*types.LedgerDataResult, error) {
		return &types.LedgerDataResult{
			State: []types.LedgerDataItem{
				{Index: strings.Repeat("a", 64), Data: []byte{0x11, 0x00, 0x61, 0xAF}},
				{Index: strings.Repeat("b", 64)},
			},
			Marker: strings.Repeat("C", 64),
		}, nil
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}
	for _, tc := range []struct {
		params string
		count  int
	}{
		{`{"binary":true}`, 2},
		{`{"binary":false}`, 2},
		{`{"binary":true,"type":"account"}`, 1},
		{`{"binary":true,"type":"offer"}`, 0},
	} {
		t.Run(tc.params, func(t *testing.T) {
			result, rpcErr := (&handlers.LedgerDataMethod{}).Handle(ctx, json.RawMessage(tc.params))
			require.Nil(t, rpcErr)
			response := resultToMapData(t, result)
			want := []any{
				map[string]any{"index": strings.Repeat("A", 64), "data": "110061AF"},
				map[string]any{"index": strings.Repeat("B", 64), "data": ""},
			}
			require.Equal(t, want[:tc.count], response["state"])
			require.Equal(t, strings.Repeat("C", 64), response["marker"])
		})
	}
}

func TestAccountTxProjectionKeepsPaymentAmountForMetadata(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	payment := encodeSyntheticRPCObject(t, map[string]any{
		"TransactionType": "Payment", "Account": account, "Amount": "42",
		"Destination": "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv",
		"Fee":         "10", "Sequence": uint32(1), "SigningPubKey": "",
	})
	meta := encodeSyntheticRPCObject(t, map[string]any{
		"TransactionResult": "tesSUCCESS", "TransactionIndex": uint32(1), "AffectedNodes": []any{},
	})
	mock := newAccountTxMock()
	mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
		return &types.AccountTxResult{Transactions: []types.AccountTransaction{
			{LedgerIndex: 5_000_000, TxBlob: payment, Meta: meta},
			{LedgerIndex: 5_000_000, TxBlob: []byte{0xAF}},
			{LedgerIndex: 5_000_000, TxBlob: payment, Meta: []byte{0xAF}},
		}}, nil
	}
	lookups := 0
	mock.getLedgerBySequenceFn = func(seq uint32) (types.LedgerReader, error) {
		lookups++
		return &mockLedgerReader{seq: seq, closeTime: 123}, nil
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion2,
		Services:   newTestServicesAccountTx(mock),
	}
	result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(`{"account":"`+account+`"}`))
	require.Nil(t, rpcErr)
	require.Equal(t, 1, lookups)
	rows := resultToMapData(t, result)["transactions"].([]any)
	require.Len(t, rows, 2)
	first := rows[0].(map[string]any)
	tx := first["tx_json"].(map[string]any)
	require.NotContains(t, tx, "Amount")
	require.Equal(t, "42", tx["DeliverMax"])
	require.Equal(t, "42", first["meta"].(map[string]any)["delivered_amount"])
	require.Equal(t, "AF", rows[1].(map[string]any)["meta"])
}

func TestAccountTxBinaryRows(t *testing.T) {
	mock := newAccountTxMock()
	mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
		return &types.AccountTxResult{Transactions: []types.AccountTransaction{
			{LedgerIndex: 5, TxBlob: []byte{0xAB}, Meta: []byte{0xCD}},
			{LedgerIndex: 4, TxBlob: []byte{0x00}},
		}}, nil
	}
	mock.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) {
		t.Fatal("binary account history requested a ledger header")
		return nil, nil
	}
	for _, tc := range []struct {
		version int
		key     string
	}{
		{types.ApiVersion1, "meta"},
		{types.ApiVersion2, "meta_blob"},
		{types.ApiVersion3, "meta_blob"},
	} {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			ApiVersion: tc.version,
			Services:   newTestServicesAccountTx(mock),
		}
		result, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","binary":true}`))
		require.Nil(t, rpcErr)
		response := resultToMapData(t, result)
		require.Equal(t, []any{
			map[string]any{"ledger_index": float64(5), "tx_blob": "AB", tc.key: "CD", "validated": true},
			map[string]any{"ledger_index": float64(4), "tx_blob": "00", tc.key: "", "validated": true},
		}, response["transactions"])
	}
}
