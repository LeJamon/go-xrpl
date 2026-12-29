package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestLedgerCloseTimeHuman(t *testing.T) {
	want := "2020-Jan-01 00:00:20.000000000 UTC"
	switch runtime.GOOS {
	case "darwin", "ios":
		want = "2020-Jan-01 00:00:20.000000 UTC"
	case "windows":
		want = "2020-Jan-01 00:00:20.0000000 UTC"
	}
	for _, version := range []int{1, 2, 3} {
		for _, seconds := range []int64{0, 631152020} {
			t.Run(fmt.Sprintf("v%d/%d", version, seconds), func(t *testing.T) {
				reader := newDefaultLedgerReader(2, true)
				reader.closeTime = seconds
				page := &selectedLedgerDataReader{LedgerReader: reader, getLedgerDataFn: func(context.Context, uint32, string) (*types.LedgerDataResult, error) {
					return &types.LedgerDataResult{}, nil
				}}
				mock := &ledgerMock{
					mockLedgerService:     newMockLedgerService(),
					getLedgerBySequenceFn: func(uint32) (types.LedgerReader, error) { return page, nil },
					getLedgerByHashFn:     func([32]byte) (types.LedgerReader, error) { return page, nil },
				}
				ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})}
				check := func(result any) {
					t.Helper()
					data := result.(map[string]any)["ledger"].(map[string]any)
					require.EqualValues(t, seconds, data["close_time"])
					if seconds == 0 {
						require.NotContains(t, data, "close_time_human")
						require.NotContains(t, data, "close_time_iso")
						return
					}
					require.Equal(t, want, data["close_time_human"])
					require.Equal(t, "2020-01-01T00:00:20Z", data["close_time_iso"])
				}
				params := json.RawMessage(`{"ledger_index":2}`)
				result, rpcErr := (&handlers.LedgerMethod{}).Handle(ctx, params)
				require.Nil(t, rpcErr)
				check(result)
				if version == 1 {
					result, rpcErr = (&handlers.LedgerHeaderMethod{}).Handle(ctx, params)
					require.Nil(t, rpcErr)
					check(result)
				}
				byHash := json.RawMessage(fmt.Sprintf(`{"ledger_hash":"%X"}`, reader.Hash()))
				result, rpcErr = (&handlers.LedgerRequestMethod{}).Handle(ctx, byHash)
				require.Nil(t, rpcErr)
				check(result)
				data := &handlers.LedgerDataMethod{}
				result, rpcErr = data.Handle(ctx, params)
				require.Nil(t, rpcErr)
				check(result)
				result, rpcErr = data.Handle(ctx, json.RawMessage(`{"ledger_index":2,"marker":"`+strings.Repeat("A", 64)+`"}`))
				require.Nil(t, rpcErr)
				require.NotContains(t, result, "ledger")
			})
		}
	}
}
