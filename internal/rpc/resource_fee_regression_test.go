package rpc

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const resourceFeeRegressionClientIP = "192.0.2.90"

func newResourceFeeAdmission(t *testing.T) (*resource.Manager, *resource.Consumer, *types.RpcContext) {
	t.Helper()
	manager := resource.NewManager(nil, nil)
	consumer := manager.NewInboundEndpoint(resourceFeeRegressionClientIP)
	require.NotNil(t, consumer)
	t.Cleanup(consumer.Release)
	ctx := newRpcContext(
		context.Background(),
		types.RoleGuest,
		types.DefaultApiVersion,
		resourceFeeRegressionClientIP,
		nil,
		types.NewTestServiceGraph(types.NewServiceContainer(nil)),
		nil,
		nil,
	)
	ctx.ResourceConsumer = consumer
	admission, result := consumer.Admit(resource.FeeReferenceRPC())
	require.NotNil(t, admission)
	require.NotEqual(t, resource.Drop, result)
	ctx.ResourceAdmission = admission
	// Leave a remainder in the decaying sample so a 20-unit charge is visible
	// in the normalized balance; the old 100-unit charge lands in a different
	// bucket.
	consumer.Charge(resource.NewCharge(31999, "test baseline"), "")
	return manager, consumer, ctx
}

func assertReferenceFeeBalance(t *testing.T, consumer *resource.Consumer) {
	t.Helper()
	require.Equal(t, int64(1000), consumer.Balance())
}

func TestDisabledPublicRPCUsesReferenceFeeAcrossDispatchPaths(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		_, consumer, ctx := newResourceFeeAdmission(t)
		ctx.DisabledPublicRPCs = map[string]struct{}{"ping": {}}
		registry := mustTestMethodRegistry(t, map[string]types.MethodHandler{"ping": &stubHandler{}})
		resolution := resolveMethod(registry, "ping", ctx.ApiVersion)

		result, rpcErr := dispatchResolvedMethod(ctx.Services, ctx, "ping", nil, resolution, rpcLog())
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcNOT_SUPPORTED, rpcErr.Code)
		assertReferenceFeeBalance(t, consumer)
	})

	t.Run("nested", func(t *testing.T) {
		_, consumer, ctx := newResourceFeeAdmission(t)
		ctx.DisabledPublicRPCs = map[string]struct{}{"ping": {}}
		registry := mustTestMethodRegistry(t, map[string]types.MethodHandler{"ping": &stubHandler{}})

		result, rpcErr := dispatchNestedMethod(registry, ctx, "ping", nil, rpcLog())
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcNOT_SUPPORTED, rpcErr.Code)
		chargeLoad(ctx, "json", rpcCharge(ctx.LoadCost), rpcLog())
		assertReferenceFeeBalance(t, consumer)
	})

	t.Run("WebSocket special", func(t *testing.T) {
		manager := resource.NewManager(nil, nil)
		services := types.NewTestServiceGraph(types.NewServiceContainer(nil))
		ws := NewWebSocketServer(WebSocketServerOptions{
			Timeout:         time.Second,
			Services:        services,
			ResourceManager: manager,
			Registry: mustTestMethodRegistry(t, map[string]types.MethodHandler{
				"path_find": &stubHandler{},
			}),
		})
		conn := &websocketConnection{
			Connection: subscription.NewConnectionWithContext(context.Background(), "fee-special", make(chan []byte, 1)),
		}
		consumer := manager.NewInboundEndpoint(resourceFeeRegressionClientIP)
		require.NotNil(t, consumer)
		t.Cleanup(consumer.Release)
		ctx := newRpcContext(context.Background(), types.RoleGuest, types.DefaultApiVersion, resourceFeeRegressionClientIP, nil, services, nil, nil)
		ctx.DisabledPublicRPCs = map[string]struct{}{"path_find": {}}
		ctx.ResourceConsumer = consumer
		admission, result := consumer.Admit(resource.FeeReferenceRPC())
		require.NotNil(t, admission)
		require.NotEqual(t, resource.Drop, result)
		ctx.ResourceAdmission = admission
		consumer.Charge(resource.NewCharge(31999, "test baseline"), "")
		conn.resourceConsumer = consumer

		ws.handleSpecialCommand(conn, ctx, types.WebSocketCommand{
			Command: "path_find",
			ID:      int32(7),
			Request: map[string]any{"command": "path_find", "id": int32(7)},
		}, func(*websocketConnection, *types.RpcContext, types.WebSocketCommand) (any, *rpcerrors.RpcError) {
			t.Fatal("disabled special method reached its handler")
			return nil, nil
		})
		assertReferenceFeeBalance(t, consumer)
	})
}

func TestSingleHTTPInvalidAPIVersionUsesCredentialRoleForMalformedFee(t *testing.T) {
	manager := resource.NewManager(nil, nil)
	srv := newHardeningServer(t, time.Second, "ping", &stubHandler{})
	srv.resourceManager = manager
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
		`{"method":"ping","params":[{"api_version":99,"admin_user":"root","admin_password":"secret"}]}`,
	))
	req.RemoteAddr = "127.0.0.1:1234"
	req = req.WithContext(WithPortContext(req.Context(), credentialedAdminPort()))
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, rpcerrors.InvalidApiVersionToken+"\r\n", recorder.Body.String())
	// Valid admin credentials select the unlimited resource account before the
	// API-version rejection, so the inbound account must not receive 100 units.
	require.Equal(t, uint32(0), resourceLocalBalance(t, manager, "127.0.0.1"))
}

func TestBatchMalformedDropChargesDisconnectFeeAndStops(t *testing.T) {
	for name, raw := range map[string]string{
		"non-object":  `42`,
		"invalid API": `{"method":"ping","api_version":99}`,
	} {
		t.Run(name, func(t *testing.T) {
			manager := resource.NewManager(nil, nil)
			require.NoError(t, manager.ImportConsumers("batch-fee", resource.Gossip{Items: []resource.GossipItem{{
				Address: resourceFeeRegressionClientIP,
				Balance: resource.DropThreshold,
			}}}))
			srv := newBatchServer(t)
			srv.resourceManager = manager

			reply, stopped := srv.dispatchBatchElement(
				json.RawMessage(raw),
				context.Background(),
				types.RoleGuest,
				resourceFeeRegressionClientIP,
				resourceFeeRegressionClientIP,
			)
			require.True(t, stopped)
			require.NotNil(t, reply["error"])
			require.Equal(t, uint64(1), manager.Stats().Drops)
			require.Equal(t, uint32((resource.FeeMalformedRPC().Cost()+resource.FeeDrop().Cost())/resource.DecayWindowSeconds), resourceLocalBalance(t, manager, resourceFeeRegressionClientIP))
		})
	}
}

func TestMalformedWebSocketDropChargesDisconnectFee(t *testing.T) {
	manager := resource.NewManager(nil, nil)
	ws := NewWebSocketServer(WebSocketServerOptions{Timeout: time.Second, ResourceManager: manager})
	port := &PortContext{AdminNets: []net.IPNet{mustParseCIDR("10.0.0.0/8")}}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws.ServeHTTP(w, r.WithContext(WithPortContext(r.Context(), port)))
	}))
	defer httpServer.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ws.Close(ctx)
	}()

	require.NoError(t, manager.ImportConsumers("ws-fee", resource.Gossip{Items: []resource.GossipItem{{
		Address: "127.0.0.1",
		Balance: resource.DropThreshold,
	}}}))
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte("{")))
	require.NoError(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, _, err = client.ReadMessage()
	require.NoError(t, err)
	_, _, err = client.ReadMessage()
	closeErr, ok := err.(*websocket.CloseError)
	require.True(t, ok)
	require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
	require.Equal(t, uint64(1), manager.Stats().Drops)
	require.Equal(t, uint32((resource.FeeMalformedRPC().Cost()+resource.FeeDrop().Cost())/resource.DecayWindowSeconds), resourceLocalBalance(t, manager, "127.0.0.1"))
}
