package rpc

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestPrintUsesOnlyFirstParameter(t *testing.T) {
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	services := types.NewServiceContainer(newMockLedgerService())
	services.BetaRPCAPI = true
	services.JqTransOverflow = func() uint64 { return 9 }
	server := NewServer(ServerOptions{
		Registry: reg, Services: types.NewTestServiceGraph(services), Timeout: time.Second,
	})
	for _, api := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("v%d", api), func(t *testing.T) {
			query := func(fields string) map[string]any {
				t.Helper()
				body := fmt.Sprintf(`{"method":"print","params":[{"api_version":%d,%s}]}`, api, fields)
				return printOverWire(t, server, body)
			}
			full := query(`"params":[]`)
			require.Contains(t, full, "ledger")
			require.Contains(t, full, "counters")
			unknown := query(`"params":["no-such-section"]`)
			require.Equal(t, map[string]any{"status": "success"}, unknown)
			known := query(`"params":["counters"]`)
			require.Contains(t, known, "counters")
			require.NotContains(t, known, "ledger")

			for _, extra := range []string{`"other"`, "1", "false", "{}", "[]", "null"} {
				require.Equal(t, unknown, query(`"params":["no-such-section",`+extra+`]`), extra)
				require.Equal(t, known, query(`"params":["counters",`+extra+`]`), extra)
			}
			for _, first := range []string{"1", "false", "{}", "[]", "null"} {
				require.Equal(t, full, query(`"params":[`+first+`,"counters"]`), first)
			}
			require.Equal(t, full, query(`"Params":["no-such-section"]`))
			require.Equal(t, known, query(`"params":["counters"],"PARAMS":["no-such-section"]`))
			require.Equal(t, known, query(`"params":["counters\u0000more"]`))
		})
	}
}
