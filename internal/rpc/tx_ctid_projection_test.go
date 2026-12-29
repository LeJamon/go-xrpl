package rpc

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestTxCompactIDMatchesHashProjection(t *testing.T) {
	const seq = 5
	reader := newCTIDTestReader(t, seq, true, true)
	tx := reader.transactions[0]
	hash := fmt.Sprintf("%X", tx.hash)
	svc := newMockLedgerServiceTx()
	configureCTIDMockPublishedRange(svc.mockLedgerService, 1, seq)
	svc.getLedgerBySequenceFn = func(sequence uint32) (types.LedgerReader, error) {
		require.EqualValues(t, seq, sequence)
		return reader, nil
	}
	svc.transactions[hash] = &types.TransactionInfo{
		LedgerIndex: seq, LedgerHash: handlers.FormatLedgerHash(reader.Hash()),
		TxData: tx.data, Validated: true,
	}
	graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: svc})
	for _, closeTime := range []int64{631152020, 0} {
		for _, version := range []int{1, 2, 3} {
			for _, binary := range []bool{false, true} {
				t.Run(fmt.Sprintf("v%d/binary=%t/date=%d", version, binary, closeTime), func(t *testing.T) {
					reader.closeTime = closeTime
					ctx := &types.RpcContext{Context: t.Context(), ApiVersion: version, Services: graph}
					lookup := func(key, id string) map[string]any {
						t.Helper()
						params, err := json.Marshal(map[string]any{key: id, "binary": binary})
						require.NoError(t, err)
						result, rpcErr := (&handlers.TxMethod{}).Handle(ctx, params)
						require.Nil(t, rpcErr)
						return resultToMap(t, result)
					}
					byHash := lookup("transaction", hash)
					byID := lookup("ctid", "C000000500000000")
					require.Equal(t, byHash, byID)
					require.EqualValues(t, seq, byID["ledger_index"])
					if version == 1 {
						require.EqualValues(t, seq, byID["inLedger"])
						if closeTime != 0 {
							require.EqualValues(t, closeTime, byID["date"])
						} else {
							require.NotContains(t, byID, "date")
						}
					} else {
						require.NotContains(t, byID, "inLedger")
						require.NotContains(t, byID, "date")
					}
				})
			}
		}
	}
}
