package rpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// queue_data spend values are capped at the initial XRP supply.
func TestAccountInfoQueueSpendIsClamped(t *testing.T) {
	mock := newMockLedgerService()
	mock.accountInfo = &types.AccountInfo{
		Account:     queueTestAccount,
		Balance:     "100000000000",
		Sequence:    5,
		LedgerIndex: 3,
		LedgerHash:  "4BC50C9B0D8515D3EAAE1E74B29A95804346C491EE1A95BF25E4AAB854A6A652",
	}
	services := &types.ServiceContainer{Ledger: mock, QueueAccountTxs: func([20]byte) []types.QueuedTxInfo {
		return []types.QueuedTxInfo{
			{SeqValue: 5, FeeLevel: 256, Fee: 10, MaxSpendDrops: 100_000_000_000_000_010},
			{SeqValue: 6, FeeLevel: 256, Fee: 10, MaxSpendDrops: 60_000_000_000_000_000},
			{SeqValue: 7, FeeLevel: 256, Fee: 10, MaxSpendDrops: 60_000_000_000_000_000},
		}
	}}
	ctx := &types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1, Services: types.NewTestServiceGraph(services)}
	params, err := json.Marshal(map[string]any{"account": queueTestAccount, "queue": true, "ledger_index": "current"})
	require.NoError(t, err)

	result, rpcErr := (&handlers.AccountInfoMethod{}).Handle(ctx, params)
	require.Nil(t, rpcErr)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var response struct {
		QueueData struct {
			Transactions []struct {
				MaxSpendDrops string `json:"max_spend_drops"`
			} `json:"transactions"`
			MaxSpendDropsTotal string `json:"max_spend_drops_total"`
		} `json:"queue_data"`
	}
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Len(t, response.QueueData.Transactions, 3)
	require.Equal(t, "100000000000000000", response.QueueData.Transactions[0].MaxSpendDrops)
	require.Equal(t, "60000000000000000", response.QueueData.Transactions[1].MaxSpendDrops)
	require.Equal(t, "100000000000000000", response.QueueData.MaxSpendDropsTotal)
}
