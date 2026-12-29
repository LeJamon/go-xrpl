package rpc

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestPrintPropertyPaths(t *testing.T) {
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	services := types.NewServiceContainer(newMockLedgerService())
	services.BetaRPCAPI = true
	services.JqTransOverflow = func() uint64 { return 7 }
	server := NewServer(ServerOptions{
		Registry: reg, Services: types.NewTestServiceGraph(services), Timeout: time.Second,
	})
	for _, api := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("v%d", api), func(t *testing.T) {
			query := func(params string) map[string]any {
				t.Helper()
				body := fmt.Sprintf(`{"method":"print","params":[{"api_version":%d,"params":[%s]}]}`, api, params)
				response := printOverWire(t, server, body)
				require.Equal(t, "success", response["status"])
				delete(response, "status")
				return response
			}
			full := query("")
			require.Contains(t, full, "ledger")
			require.Contains(t, full, "counters")
			for _, path := range []string{"/", ""} {
				require.Equal(t, map[string]any{"app": map[string]any{}}, query(fmt.Sprintf("%q", path)), path)
			}
			for _, path := range []string{"*", "/*"} {
				require.Equal(t, map[string]any{"app": full}, query(fmt.Sprintf("%q", path)), path)
			}
			for _, path := range []string{"ledger", "/ledger", "ledger/", "ledger*", "/ledger/*", "ledger//ignored"} {
				require.Equal(t, map[string]any{"ledger": full["ledger"]}, query(fmt.Sprintf("%q", path)), path)
			}
			for _, path := range []string{"no-such-section", "/no-such-section/*", "ledger/missing", "**", "*/"} {
				require.Empty(t, query(fmt.Sprintf("%q", path)), path)
			}
		})
	}
}
