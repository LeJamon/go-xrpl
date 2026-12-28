package rpc

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/stretchr/testify/require"
)

type pathFindSequenceView struct {
	*pathFindReserveView
	seq uint32
}

func (v *pathFindSequenceView) LedgerSeq() uint32 { return v.seq }

type pathFindOpenLedger struct {
	*pathFindWebSocketLedger
	open types.LedgerStateView
}

func (l *pathFindOpenLedger) GetOpenLedgerView() (types.LedgerStateView, types.LedgerReader, error) {
	return l.open, nil, nil
}

func (l *pathFindOpenLedger) GetLedgerViewBySeq(uint32) (types.LedgerStateView, types.LedgerReader, error) {
	return l.view, nil, nil
}

func (l *pathFindOpenLedger) GetLedgerViewByHash([32]byte) (types.LedgerStateView, types.LedgerReader, error) {
	return l.view, nil, nil
}

var _ types.LedgerViewSource = (*pathFindOpenLedger)(nil)

type pathFindCreateHarness struct {
	ws       *WebSocketServer
	ledger   *pathFindOpenLedger
	view     *pathFindReserveView
	other    *websocketConnection
	searches chan uint32
	create   func()
}

func (h *pathFindCreateHarness) setOpen(seq uint32) {
	h.ledger.open = &pathFindSequenceView{pathFindReserveView: h.view, seq: seq}
}

func (h *pathFindCreateHarness) closeLedger(seq uint32) {
	h.ws.UpdatePathFindSessions(func() (types.LedgerStateView, error) {
		return &pathFindSequenceView{pathFindReserveView: h.view, seq: seq}, nil
	})
}

func receiveWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("nothing received")
		panic("unreachable")
	}
}

func newPathFindCreateHarness(t *testing.T) *pathFindCreateHarness {
	t.Helper()
	ws, _, ctx, view, source, destination := newPathFindReserveHarness(t)
	h := &pathFindCreateHarness{
		ws:       ws,
		ledger:   &pathFindOpenLedger{pathFindWebSocketLedger: &pathFindWebSocketLedger{mockLedgerService: newMockLedgerService(), view: view}},
		view:     view,
		searches: make(chan uint32, 16),
	}
	h.setOpen(10)
	services := types.NewTestServiceGraph(&types.ServiceContainer{
		Ledger:       h.ledger,
		Capabilities: types.RPCCapabilities{PathSearchMax: 3},
	})
	ws.services, ctx.Services = services, services
	params := pathFindReserveCreateParams(pathFindSessionAccountAddress(source), pathFindSessionAccountAddress(destination), int64(drops.DefaultReserveBase))

	newConnection := func(id string) *websocketConnection {
		return &websocketConnection{Connection: subscription.NewConnection(id, make(chan []byte, 16))}
	}
	h.create = func() {
		t.Helper()
		conn := newConnection("creator")
		_, rpcErr := ws.executePathFindCreate(conn, ctx, types.WebSocketCommand{ID: "create", Params: params})
		require.Nil(t, rpcErr)
		receiveWithin(t, conn.Outbound())
	}

	h.other = newConnection("other")
	session, rpcErr := ParseAndCreateSession(params, "other")
	require.Nil(t, rpcErr)
	session.computeFn = func(view tx.LedgerView) *pathfinder.PathRequestResult {
		h.searches <- view.LedgerSeq()
		return &pathfinder.PathRequestResult{}
	}
	h.other.installPathFindSession(session)
	ws.connectionsMutex.Lock()
	ws.connections["other"] = h.other
	ws.connectionsMutex.Unlock()
	t.Cleanup(func() {
		ws.connectionsMutex.Lock()
		delete(ws.connections, "other")
		ws.connectionsMutex.Unlock()
	})
	return h
}

func TestPathFindCreateServesOthersOncePerLedger(t *testing.T) {
	h := newPathFindCreateHarness(t)
	requireServed := func(seq uint32) {
		t.Helper()
		require.Equal(t, seq, receiveWithin(t, h.searches))
		receiveWithin(t, h.other.Outbound())
	}

	h.create()
	requireServed(10)
	h.create()
	h.setOpen(11)
	h.create()
	requireServed(11)
	h.create()
	h.closeLedger(11)
	requireServed(11)
	h.create()
	h.setOpen(12)
	h.create()
	requireServed(12)
}

func TestPathFindCreateKeepsRunningSearches(t *testing.T) {
	h := newPathFindCreateHarness(t)
	release := make(chan struct{}, 1)
	defer close(release)
	h.other.pathFindSession.computeFn = func(view tx.LedgerView) *pathfinder.PathRequestResult {
		h.searches <- view.LedgerSeq()
		<-release
		return &pathfinder.PathRequestResult{}
	}
	h.closeLedger(9)
	require.Equal(t, uint32(9), receiveWithin(t, h.searches))
	h.create()
	h.create()
	release <- struct{}{}
	receiveWithin(t, h.other.Outbound())
	require.Empty(t, h.searches)
}
