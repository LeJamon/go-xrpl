package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type receiptIndexService struct {
	*mockLedgerServiceTE
	indexed [32]byte
}

func (s *receiptIndexService) GetLedgerContext(_ context.Context, seq uint32) (*types.LedgerContext, error) {
	if seq != 2 || s.indexed == ([32]byte{}) {
		return nil, svcerr.ErrLedgerNotFound
	}
	return &types.LedgerContext{Hash: s.indexed}, nil
}

func TestTransactionEntrySequenceIndex(t *testing.T) {
	txID := strings.Repeat("AB", 32)
	payment, err := json.Marshal(map[string]any{"tx_json": validStoredPaymentTransaction(), "meta": validStoredMetadata()})
	require.NoError(t, err)
	closed := newMockLedgerReaderTE(2)
	headerHash := handlers.FormatLedgerHash(closed.hash)
	for _, tc := range []struct {
		name      string
		indexed   [32]byte
		validated bool
	}{
		{"pending", [32]byte{}, false},
		{"indexed", closed.hash, false},
		{"sibling", [32]byte{0xFE}, false},
		{"validated", closed.hash, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &receiptIndexService{newMockLedgerServiceTE(), tc.indexed}
			closed.validated = tc.validated
			svc.addLedger(closed)
			svc.transactions[txID] = &types.TransactionInfo{TxData: payment, LedgerIndex: 2, Validated: tc.validated}
			graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: svc})
			for _, version := range []int{1, 2, 3} {
				ctx := &types.RpcContext{Context: context.Background(), ApiVersion: version, Services: graph}
				for _, selector := range []map[string]any{{"ledger_hash": headerHash}, {"ledger_index": "closed"}, {"ledger_index": 2}} {
					for _, id := range []string{txID, "bad", strings.Repeat("CD", 32)} {
						selector["tx_hash"] = id
						request, err := json.Marshal(selector)
						require.NoError(t, err)
						result, rpcErr := (&handlers.TransactionEntryMethod{}).Handle(ctx, request)
						label := fmt.Sprintf("v%d %s", version, request)
						if id != txID {
							require.NotNil(t, rpcErr, label)
							assert.Equal(t, headerHash, rpcErr.Extra["ledger_hash"], label)
							assert.Equal(t, uint32(2), rpcErr.Extra["ledger_index"], label)
							continue
						}
						require.Nil(t, rpcErr, label)
						fields := resultToMap(t, result)
						wantHash, meta := headerHash, "metadata"
						if version > 1 {
							wantHash, meta = handlers.FormatLedgerHash(tc.indexed), "meta"
						}
						assert.Equal(t, float64(2), fields["ledger_index"], label)
						assert.Equal(t, wantHash, fields["ledger_hash"], label)
						assert.Equal(t, tc.validated, fields["validated"], label)
						assert.Contains(t, fields, meta, label)
						_, hasTime := fields["close_time_iso"]
						assert.Equal(t, tc.validated && version > 1, hasTime, label)
					}
				}
			}
		})
	}
}
