package rpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func pathFindResourceParams(source, destination string) string {
	return `{"source_account":"` + source + `","destination_account":"` + destination +
		`","destination_amount":"` +
		strconv.FormatInt(int64(drops.DefaultReserveBase), 10) +
		`","source_currencies":[{"currency":"XRP"}]}`
}

func pathFindResourceServices(view types.LedgerStateView) *types.ServiceGraph {
	ledger := newMockLedgerService()
	ledger.serverInfo.Standalone = false
	ledger.serverInfo.HaveValidated = true
	ledger.serverInfo.ValidatedLedgerCloseTime = time.Now().Unix() - protocol.RippleEpochUnix
	return types.NewTestServiceGraph(&types.ServiceContainer{
		Ledger: &pathFindWebSocketLedger{
			mockLedgerService: ledger,
			view:              view,
		},
		Capabilities: types.RPCCapabilities{PathSearchMax: 3},
	})
}

func TestRipplePathFindResourceChargesHTTP(t *testing.T) {
	view, source, destination := newPathFindReserveFixture(t)
	for _, tc := range []struct {
		name, params, status string
		extraCost            int
	}{
		{"completed search", pathFindResourceParams(pathFindSessionAccountAddress(source), pathFindSessionAccountAddress(destination)), "success", 50},
		{"invalid request", "{}", "error", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := resource.NewManager(nil, nil)
			server := NewServer(ServerOptions{Services: pathFindResourceServices(view), ResourceManager: manager})
			const clientIP = "192.0.2.10"
			consumer := manager.NewInboundEndpoint(clientIP)
			require.NotNil(t, consumer)
			t.Cleanup(consumer.Release)
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"method":"ripple_path_find","params":[`+tc.params+`]}`))
			request.RemoteAddr = clientIP + ":1234"
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)

			require.Equal(t, http.StatusOK, response.Code)
			var envelope struct{ Result struct{ Status string } }
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
			require.Equal(t, tc.status, envelope.Result.Status)
			require.Equal(t, int64((resource.FeeHeavyBurdenRPC().Cost()+tc.extraCost)/resource.DecayWindowSeconds), consumer.Balance())
		})
	}
}

func TestRipplePathFindChargesBaseAndPathUpdateWebSocket(t *testing.T) {
	ws, conn, ctx := newSpecialDispatchHarness(t)
	view, source, destination := newPathFindReserveFixture(t)
	services := pathFindResourceServices(view)
	ws.services = services
	ctx.Services = services
	ws.methodRegistry = defaultMethodRegistry()
	ctx.ResourceAdmission.Cancel()
	ctx.ResourceAdmission = nil
	cmd := types.WebSocketCommand{
		Command: "ripple_path_find",
		ID:      int32(7),
		Params: json.RawMessage(pathFindResourceParams(
			pathFindSessionAccountAddress(source), pathFindSessionAccountAddress(destination))),
		Request: map[string]any{"command": "ripple_path_find", "id": int32(7)},
	}

	ws.handleRPCMethod(conn, ctx, cmd)
	response := specialDispatchResponse(t, conn)
	require.Equal(t, "success", response["status"])
	require.Equal(t,
		int64((resource.FeeHeavyBurdenRPC().Cost()+resource.FeePathFind(1).Cost())/resource.DecayWindowSeconds),
		conn.resourceConsumer.Balance(),
	)
}

func TestPathFindCreateChargesBaseAndPathUpdate(t *testing.T) {
	ws, conn, ctx, _, source, destination := newPathFindReserveHarness(t)
	ws.ensurePathFindRefreshManager().shutdown()
	cmd := specialDispatchCommand("path_find")
	cmd.Params = pathFindReserveCreateParams(pathFindSessionAccountAddress(source), pathFindSessionAccountAddress(destination), int64(drops.DefaultReserveBase))

	ws.handleSpecialCommand(conn, ctx, cmd, ws.executePathFind)
	response := specialDispatchResponse(t, conn)
	require.Equal(t, "success", response["status"])
	require.Equal(t,
		int64((resource.FeeHeavyBurdenRPC().Cost()+resource.FeePathFind(1).Cost())/resource.DecayWindowSeconds),
		conn.resourceConsumer.Balance(),
	)
}

func TestPathFindRefreshChargesOnlyCompletedSearches(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failed   bool
		wantCost int64
	}{
		{"empty alternatives", false, 50},
		{"failed search", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, connections := newPathFindRefreshTestServer(t, 1)
			manager := ws.ensurePathFindRefreshManager()
			defer func() { require.NoError(t, manager.wait(context.Background())) }()
			conn := connections[0]
			conn.resourceConsumer = ws.resourceManager.NewInboundEndpoint("192.0.2.1")
			require.NotNil(t, conn.resourceConsumer)
			t.Cleanup(conn.resourceConsumer.Release)
			conn.pathFindSession.computeFn = func(tx.LedgerView) *pathfinder.PathRequestResult {
				return &pathfinder.PathRequestResult{Failed: tc.failed}
			}

			ws.UpdatePathFindSessions(func() (types.LedgerStateView, error) { return testLedgerView(), nil })
			select {
			case data := <-conn.Outbound():
				var event struct{ Error string }
				require.NoError(t, json.Unmarshal(data, &event))
				require.Equal(t, tc.failed, event.Error != "")
			case <-time.After(time.Second):
				t.Fatal("path-find refresh did not publish")
			}
			require.Equal(t, tc.wantCost/resource.DecayWindowSeconds, conn.resourceConsumer.Balance())
		})
	}
}

func TestPathFindRefreshChargesAfterDisconnect(t *testing.T) {
	ws, connections := newPathFindRefreshTestServer(t, 1)
	manager := ws.ensurePathFindRefreshManager()
	t.Cleanup(func() { require.NoError(t, manager.wait(context.Background())) })

	connection := connections[0]
	consumer := ws.resourceManager.NewInboundEndpoint("192.0.2.3")
	require.NotNil(t, consumer)
	t.Cleanup(consumer.Release)
	connection.resourceConsumer = consumer
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	connection.pathFindSession.computeFn = func(tx.LedgerView) *pathfinder.PathRequestResult {
		close(started)
		<-release
		return &pathfinder.PathRequestResult{SourceAssetCount: 5}
	}

	ws.UpdatePathFindSessions(func() (types.LedgerStateView, error) { return testLedgerView(), nil })
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("path-find refresh did not start")
	}
	ws.closeConnection(connection)
	unblock()
	require.NoError(t, manager.wait(t.Context()))
	reconnected := ws.resourceManager.NewInboundEndpoint("192.0.2.3")
	require.NotNil(t, reconnected)
	t.Cleanup(reconnected.Release)
	require.Equal(t, int64(resource.FeePathFind(5).Cost()/resource.DecayWindowSeconds), reconnected.Balance())
}

func TestPathFindResourceWarningStopsRefreshAndRetainsRequest(t *testing.T) {
	ws, connections := newPathFindRefreshTestServer(t, 1)
	conn := connections[0]
	now := time.Now()
	consumer := resource.NewManager(func() time.Time { return now }, nil).NewInboundEndpoint("192.0.2.4")
	t.Cleanup(consumer.Release)
	conn.resourceConsumer = consumer
	consumer.Charge(resource.NewCharge(resource.WarningThreshold*resource.DecayWindowSeconds, "load"), "")

	target, ok := conn.snapshotPathFindUpdate()
	require.True(t, ok)
	target.session.computeFn = func(tx.LedgerView) *pathfinder.PathRequestResult {
		t.Fatal("warned request ran a path search")
		return nil
	}
	manager := ws.ensurePathFindRefreshManager()
	manager.runJob(pathFindRefreshJob{target: target, view: testLedgerView()})
	require.False(t, target.current())
	_, ok = conn.snapshotPathFindUpdate()
	require.False(t, ok)

	status, rpcErr := ws.executePathFindStatus(conn, nil, types.WebSocketCommand{})
	require.Nil(t, rpcErr)
	require.Equal(t, "success", status.(*PathFindEvent).Status)
	closed, rpcErr := ws.executePathFindClose(conn, nil, types.WebSocketCommand{})
	require.Nil(t, rpcErr)
	require.True(t, closed.(*PathFindEvent).Closed)
	conn.installPathFindSession(&PathFindSession{})
	_, ok = conn.snapshotPathFindUpdate()
	require.True(t, ok)
}
