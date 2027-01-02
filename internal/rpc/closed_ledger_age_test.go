package rpc

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestServerInfoClosedLedgerAgeUsesCloseClock(t *testing.T) {
	const wallTime = 780000020
	for _, version := range []int{1, 2, 3} {
		for _, offset := range []int64{-60, -59, -2, 0, 2, 59, 60} {
			for _, elapsed := range []int64{-1, 0, 1, 999999, 1000000, 1000001} {
				t.Run(fmt.Sprintf("v%d/offset%d/elapsed%d", version, offset, elapsed), func(t *testing.T) {
					mock := newMockLedgerServiceServerInfo()
					mock.validatedLedgerIndex = 0
					mock.closedLedgerIndex = 65
					closeTime := wallTime + offset - elapsed
					mock.serverInfo.ClosedLedgerCloseTime = closeTime
					container := mutableServicesForServerInfo(mock)
					container.SystemTime = func() time.Time { return protocol.FromRippleTime(wallTime) }
					samples := 0
					container.CloseTimeOffset = func() time.Duration {
						samples++
						return time.Duration(offset) * time.Second
					}
					ctx := &types.RpcContext{
						Context: t.Context(), Role: types.RoleGuest, ApiVersion: version,
						Services: types.NewTestServiceGraph(container),
					}

					ledger := callServerStatus(t, ctx, true)["closed_ledger"].(map[string]any)
					require.Equal(t, 1, samples)
					switch {
					case elapsed < 0:
						require.NotContains(t, ledger, "age")
					case elapsed >= 1000000:
						require.Equal(t, int64(0), ledger["age"])
					default:
						require.Equal(t, elapsed, ledger["age"])
					}
					if offset <= -60 || offset >= 60 {
						require.Equal(t, uint32(offset), ledger["close_time_offset"])
					} else {
						require.NotContains(t, ledger, "close_time_offset")
					}

					state := callServerStatus(t, ctx, false)["closed_ledger"].(map[string]any)
					require.Equal(t, closeTime, state["close_time"])
					require.NotContains(t, state, "age")
					require.NotContains(t, state, "close_time_offset")
				})
			}
		}
	}
}
