package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

const historyAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func historyPage(t testing.TB, count int) (*accountTxMock, *types.AccountTxResult, *mockLedgerReader) {
	t.Helper()
	tx, err := binarycodec.EncodeBytes(map[string]any{
		"TransactionType": "Payment", "Account": historyAccount, "Amount": "42",
		"Destination": "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv", "Fee": "10", "Sequence": uint32(1), "SigningPubKey": "",
	})
	require.NoError(t, err)
	meta, err := binarycodec.EncodeBytes(map[string]any{
		"TransactionResult": "tesSUCCESS", "TransactionIndex": uint32(0), "AffectedNodes": []any{},
	})
	require.NoError(t, err)
	ledger := &mockLedgerReader{seq: 2, closeTime: 123, hash: [32]byte{0xFE}, validated: true, closed: true}
	page := &types.AccountTxResult{Account: historyAccount, Validated: true, Transactions: make([]types.AccountTransaction, count)}
	for i := range page.Transactions {
		page.Transactions[i] = types.AccountTransaction{Hash: [32]byte{byte(i + 1)}, LedgerIndex: 2, TxnSeq: uint32(i), TxBlob: tx, Meta: meta}
	}
	mock := newAccountTxMock()
	mock.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) { return ledger, nil }
	mock.getAccountTransactionsFn = func(context.Context, string, int64, int64, uint32, *types.AccountTxMarker, bool) (*types.AccountTxResult, error) {
		return page, nil
	}
	return mock, page, ledger
}

func TestAccountTxCachedWireParity(t *testing.T) {
	mock, page, ledger := historyPage(t, 1)
	ctx := &types.RpcContext{Context: t.Context(), Services: newTestServicesAccountTx(mock), ApiVersion: 1}
	params := json.RawMessage(`{"account":"` + historyAccount + `"}`)
	method := &handlers.AccountTxMethod{}
	render := func(m *handlers.AccountTxMethod) ([]byte, any) {
		result, rpcErr := m.Handle(ctx, params)
		require.Nil(t, rpcErr)
		var buf bytes.Buffer
		require.NoError(t, writeJSONRPCBody(&buf, result))
		ws, err := marshalWebSocketJSON(result)
		require.NoError(t, err)
		require.Equal(t, string(ws)+"\n\r\n", buf.String())
		return buf.Bytes(), result.(map[string]any)["transactions"].([]any)[0]
	}
	check := func(wantCached bool) {
		t.Helper()
		want, _ := render(&handlers.AccountTxMethod{})
		for i := range 3 {
			got, first := render(method)
			require.Equal(t, want, got)
			raw, cached := first.(json.RawMessage)
			if i == 2 {
				require.Equal(t, wantCached, cached)
			}
			if cached {
				raw[0] = '!'
			}
		}
	}
	for _, v := range []int{1, 2, 3, 2, 1} {
		ctx.ApiVersion = v
		check(true)
	}
	ctx.ApiVersion = 2
	mock.serverInfo.NetworkID = 17
	check(true)
	ledger.closeTime = 500_000_000
	check(true)
	ledger.hash[0]++
	check(true)
	page.Transactions[0].TxnSeq++
	check(true)
	page.Transactions[0].Hash[1]++
	check(true)
	page.Transactions[0].LedgerIndex++
	check(true)
	page.Transactions[0].Meta = encodeSyntheticRPCObject(t, map[string]any{
		"TransactionResult": "tesSUCCESS", "TransactionIndex": uint32(0), "AffectedNodes": []any{}, "DeliveredAmount": "23",
	})
	check(true)
	page.Transactions[0].TxBlob = encodeSyntheticRPCObject(t, map[string]any{"TransactionType": "AccountSet", "Sequence": uint32(7)})
	check(true)
	page.Marker = &types.AccountTxMarker{LedgerSeq: 2, TxnSeq: 8}
	check(true)
	page.Validated = false
	check(false)
	page.Validated = true
	ledger.hash = [32]byte{}
	check(false)
	mock.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) { return nil, nil }
	check(false)
}

func TestAccountTxConcurrentProjection(t *testing.T) {
	mock, _, _ := historyPage(t, 12)
	services := newTestServicesAccountTx(mock)
	params := json.RawMessage(`{"account":"` + historyAccount + `"}`)
	method := &handlers.AccountTxMethod{}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			ctx := &types.RpcContext{Context: t.Context(), Services: services, ApiVersion: 1 + i%3}
			var want []byte
			for range 10 {
				result, rpcErr := method.Handle(ctx, params)
				if rpcErr != nil {
					t.Errorf("account_tx: %v", rpcErr)
					return
				}
				raw, err := json.Marshal(result)
				if err != nil {
					t.Error(err)
					return
				}
				if want == nil {
					want = raw
				} else if !bytes.Equal(want, raw) {
					t.Error("account history changed on reuse")
					return
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkAccountTxJSONPage(b *testing.B) {
	for _, name := range []string{"repeat", "scan"} {
		b.Run(name, func(b *testing.B) {
			mock, page, _ := historyPage(b, 200)
			ctx := &types.RpcContext{Context: b.Context(), Services: newTestServicesAccountTx(mock), ApiVersion: 2}
			params := json.RawMessage(`{"account":"` + historyAccount + `"}`)
			method := &handlers.AccountTxMethod{}
			b.ReportAllocs()
			for b.Loop() {
				if name == "scan" {
					for i := range page.Transactions {
						page.Transactions[i].LedgerIndex++
					}
				}
				result, rpcErr := method.Handle(ctx, params)
				if rpcErr != nil {
					b.Fatal(rpcErr)
				}
				if err := writeJSONRPCBody(io.Discard, result); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
