package rpc

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestGetAggregatePriceSignedHistory(t *testing.T) {
	service := newAggregatePriceLedgerService()
	const owner = ownerForAggregatePriceTest
	oracles := make([]map[string]any, 0, 4)
	for i, price := range []uint64{math.MaxInt64, math.MaxUint64, uint64(math.MaxInt64) + 1, math.MaxUint64} {
		document := uint32(i + 1)
		oracles = append(oracles, map[string]any{"account": owner, "oracle_document_id": document})
		key, data := aggregateOracleNode(t, owner, document, 100, "XRP", "USD", price, 0, "", 0)
		if i == 3 {
			first, second := strings.Repeat("A", 64), strings.Repeat("B", 64)
			key, data = aggregateOracleNode(t, owner, document, 102, "XRP", "CAD", 10, 1, first, 2)
			service.transactions[aggregateHash(t, first)] = &types.TransactionInfo{
				LedgerIndex: 2, TxData: aggregateOracleMetadata(t, aggregateHistoricalOracleFields(101, "XRP", "EUR", 10, 1), second, 1),
			}
			service.transactions[aggregateHash(t, second)] = &types.TransactionInfo{
				LedgerIndex: 1, TxData: aggregateOracleMetadata(t, aggregateHistoricalOracleFields(100, "XRP", "USD", price, 0), "", 0),
			}
		}
		service.entries[key] = &types.LedgerEntryResult{Node: data}
	}
	request := map[string]any{"base_asset": "XRP", "quote_asset": "USD", "oracles": oracles, "trim": 25}
	result := callAggregatePrice(t, service, request)
	require.Equal(t, "-1", result["median"])
	require.Equal(t, map[string]any{"size": uint16(4), "mean": "0", "standard_deviation": "7530851732716320910"}, result["entire_set"])
	require.Equal(t, map[string]any{"size": uint16(2), "mean": "-1", "standard_deviation": "0"}, result["trimmed_set"])
	request["oracles"] = oracles[:3]
	require.Equal(t, "-1", callAggregatePrice(t, service, request)["median"])
}
