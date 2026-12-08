package rpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

// Every ledger entry type's RPC name, the two aliases and "index" must reach a
// selector parser rather than fall through to "no params".
func TestLedgerEntryDispatchesEverySelector(t *testing.T) {
	selectors := []string{"index", "account_root", "ripple_state"}
	for _, info := range protocol.LedgerEntryTypes() {
		if !info.Deprecated {
			selectors = append(selectors, info.RPCName)
		}
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion2,
		Services:   newLedgerEntryTestServices(newMockLedgerEntryService()),
	}
	for _, selector := range selectors {
		t.Run(selector, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{
				selector:       "A33EC6BB85FB5674074C4A3A43373BB17645308F3EAE1933E3E35252162B217D",
				"ledger_index": "validated",
			})
			require.NoError(t, err)
			_, rpcErr := (&handlers.LedgerEntryMethod{}).Handle(ctx, params)
			if rpcErr != nil {
				require.NotEqual(t, "No ledger_entry params provided.", rpcErr.Message, "ledger_entry ignores selector %q", selector)
			}
		})
	}
}
