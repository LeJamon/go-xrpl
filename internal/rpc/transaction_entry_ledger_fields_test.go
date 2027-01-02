package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestTransactionEntryCarriesLedgerFields(t *testing.T) {
	const (
		known   = "E2FE8D4AF3FCC3944DDF6CD8CDDC5E3F0AD50863EF8919AFEF10CB6408CD4D05"
		unknown = "F2FE8D4AF3FCC3944DDF6CD8CDDC5E3F0AD50863EF8919AFEF10CB6408CD4D05"
	)
	mock := newMockLedgerServiceTE()
	mock.validatedLedgerIndex = 1
	mock.serverInfo.ValidatedLedgerSeq = 1
	closed := newMockLedgerReaderTE(2)
	closed.validated = false
	mock.addLedger(closed)
	open := newMockLedgerReaderTE(3)
	open.closed, open.validated = false, false
	mock.addLedger(open)
	stored, err := json.Marshal(map[string]any{"tx_json": validStoredPaymentTransaction(), "meta": validStoredMetadata()})
	require.NoError(t, err)
	hash, err := hex.DecodeString(known)
	require.NoError(t, err)
	closed.txs[[32]byte(hash)] = stored
	mock.transactions[known] = &types.TransactionInfo{TxData: stored, LedgerIndex: 2}

	closedFields := map[string]any{
		"ledger_index": float64(2),
		"ledger_hash":  strings.ToUpper(hex.EncodeToString(closed.hash[:])),
		"validated":    false,
	}
	openFields := map[string]any{"ledger_current_index": float64(3), "validated": false}
	for _, tc := range []struct {
		name, params, errorString string
		want                      map[string]any
	}{
		{"found", `{"tx_hash":"` + known + `","ledger_index":"closed"}`, "", closedFields},
		{"no hash", `{"ledger_index":"closed"}`, "fieldNotFoundTransaction", closedFields},
		{"malformed hash", `{"tx_hash":"DEADBEEF","ledger_index":"closed"}`, "malformedRequest", closedFields},
		{"unknown transaction", `{"tx_hash":"` + unknown + `","ledger_index":"closed"}`, "transactionNotFound", closedFields},
		{"open ledger", `{"tx_hash":"` + known + `","ledger_index":"current"}`, "notYetImplemented", openFields},
	} {
		for _, version := range []int{types.ApiVersion1, types.ApiVersion2} {
			t.Run(fmt.Sprintf("%s v%d", tc.name, version), func(t *testing.T) {
				ctx := &types.RpcContext{
					Context:    context.Background(),
					Role:       types.RoleGuest,
					ApiVersion: version,
					Services:   newTransactionEntryTestServices(mock),
				}
				result, rpcErr := (&handlers.TransactionEntryMethod{}).Handle(ctx, json.RawMessage(tc.params))
				if tc.errorString != "" {
					require.NotNil(t, rpcErr)
					require.Equal(t, tc.errorString, rpcErr.ErrorString)
					result = rpcErr.Extra
				} else {
					require.Nil(t, rpcErr)
				}
				fields := resultToMap(t, result)
				got := map[string]any{}
				for _, name := range []string{"ledger_index", "ledger_current_index", "ledger_hash", "validated", "close_time_iso"} {
					if value, ok := fields[name]; ok {
						got[name] = value
					}
				}
				require.Equal(t, tc.want, got)
			})
		}
	}
}
