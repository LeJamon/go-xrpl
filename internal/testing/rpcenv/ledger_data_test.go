package rpcenv

import (
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
)

func TestLedgerDataBooleanLimits(t *testing.T) {
	env := New(t)
	env.Fund(jtx.NewAccount("alice"))
	env.Close()

	firstPage := func(limit bool) map[string]any {
		t.Helper()
		result, rpcErr := env.RPC("ledger_data", map[string]any{
			"ledger_index": "validated", "marker": "0", "limit": limit,
		})
		require.Nil(t, rpcErr)
		return result.(map[string]any)
	}
	empty := firstPage(false)
	require.Empty(t, empty["state"])
	require.NotEmpty(t, empty["marker"])

	one := firstPage(true)
	require.Len(t, one["state"], 1)
	require.NotEmpty(t, one["marker"])
	require.NotEqual(t, empty["marker"], one["marker"])
}
