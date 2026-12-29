package rpc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

type pathLiquidityView struct {
	*pathFindSessionLedger
	seq uint32
}

func (v *pathLiquidityView) LedgerSeq() uint32 { return v.seq }

type pathLiquidityLedger struct {
	*pathFindWebSocketLedger
	open, validated *pathLiquidityView
}

func (l *pathLiquidityLedger) GetLedgerViewByShortcut(_ context.Context, which string) (types.LedgerStateView, types.LedgerReader, error) {
	if which == "validated" {
		return l.validated, nil, nil
	}
	return l.view, nil, nil
}
func (l *pathLiquidityLedger) GetLedgerViewBySeq(uint32) (types.LedgerStateView, types.LedgerReader, error) {
	return l.validated, nil, nil
}
func (l *pathLiquidityLedger) GetLedgerViewByHash([32]byte) (types.LedgerStateView, types.LedgerReader, error) {
	return l.validated, nil, nil
}
func (l *pathLiquidityLedger) GetOpenLedgerView() (types.LedgerStateView, types.LedgerReader, error) {
	return l.open, nil, nil
}

func TestPathFindCreateDuringRefresh(t *testing.T) {
	ws, conn, _, _, _, _ := newPathFindReserveHarness(t)
	validated := &pathLiquidityView{newPathFindSessionLedger(), 2}
	open := &pathLiquidityView{newPathFindSessionLedger(), 3}
	ledger := &pathLiquidityLedger{&pathFindWebSocketLedger{mockLedgerService: newMockLedgerService(), view: validated}, open, validated}
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ledger})
	manager := ws.ensurePathFindRefreshManager()
	choose := func(want *pathLiquidityView) {
		t.Helper()
		view, err := ws.pathFindCreateView(conn, services)()
		require.NoError(t, err)
		require.Same(t, want, view)
	}
	choose(validated)
	manager.running[conn] = pathFindRefreshJob{view: validated}
	choose(open)
	ledger.validatedLedgerIndex = 3
	ledger.validated = &pathLiquidityView{newPathFindSessionLedger(), 3}
	ledger.open = &pathLiquidityView{newPathFindSessionLedger(), 4}
	choose(ledger.validated)
	ledger.validatedLedgerIndex = 0
	choose(ledger.open)
}

func TestPathFindFirstFullUsesValidatedLiquidity(t *testing.T) {
	src, dst := pathFindSessionAccount(1), pathFindSessionAccount(2)
	view := func(seq uint32, trust bool, balance float64) *pathLiquidityView {
		ledger := newPathFindSessionLedger()
		pathFindSessionAddAccount(t, ledger, src)
		pathFindSessionAddAccount(t, ledger, dst)
		if trust {
			pathFindSessionAddRippleState(t, ledger, src, dst, "USD", balance)
		}
		return &pathLiquidityView{ledger, seq}
	}
	destination := pathFindSessionAccountAddress(dst)
	params := json.RawMessage(`{"subcommand":"create","source_account":"` + pathFindSessionAccountAddress(src) + `","destination_account":"` + destination + `","destination_amount":{"currency":"USD","issuer":"` + destination + `","value":"7"}}`)
	for _, tc := range []struct {
		name          string
		closed, open  *pathLiquidityView
		before, after int
	}{
		{"pending trust", view(2, false, 0), view(3, true, 0), 0, 1},
		{"pending spend", view(2, true, 0), view(3, true, -10000), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, conn, ctx := newSpecialDispatchHarness(t)
			defer ws.Close(t.Context())
			ledger := &pathLiquidityLedger{&pathFindWebSocketLedger{mockLedgerService: newMockLedgerService(), view: tc.closed}, tc.open, tc.closed}
			ws.services = types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ledger, Capabilities: types.RPCCapabilities{PathSearchMax: 3}})
			ctx.Services = ws.services
			ws.connectionsMutex.Lock()
			ws.connections[conn.ID()] = conn
			ws.connectionsMutex.Unlock()
			defer func() {
				ws.connectionsMutex.Lock()
				delete(ws.connections, conn.ID())
				ws.connectionsMutex.Unlock()
			}()
			for _, v := range []*pathLiquidityView{tc.closed, tc.open} {
				session, err := ParseAndCreateSession(params, nil)
				require.Nil(t, err)
				expected := tc.before
				if v == tc.open {
					expected = tc.after
				}
				require.Len(t, session.Execute(v, true).Alternatives, expected)
			}
			fast, rpcErr := ws.executePathFindCreate(conn, ctx, types.WebSocketCommand{Params: params})
			require.Nil(t, rpcErr)
			require.Len(t, fast.(*PathFindEvent).Alternatives, tc.before)
			check := func(expected int) {
				t.Helper()
				select {
				case raw := <-conn.Outbound():
					var event PathFindEvent
					require.NoError(t, json.Unmarshal(raw, &event))
					require.True(t, event.FullReply)
					require.Len(t, event.Alternatives, expected)
					require.Len(t, conn.pathFindSession.Status().Alternatives, expected)
				case <-time.After(5 * time.Second):
					t.Fatal("missing full path result")
				}
			}
			check(tc.before)
			ws.UpdatePathFindSessions(func() (types.LedgerStateView, error) { return tc.open, nil })
			check(tc.after)
			closed, rpcErr := ws.executePathFindClose(conn, ctx, types.WebSocketCommand{})
			require.Nil(t, rpcErr)
			require.Len(t, closed.(*PathFindEvent).Alternatives, tc.after)
		})
	}
}
