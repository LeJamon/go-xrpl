package rpc

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestOperatorRPCSelection(t *testing.T) {
	for _, name := range []string{"ledger_range", "replay_recover"} {
		registry, err := handlers.BuildRegistryWithOperators([]string{name})
		require.NoError(t, err)
		handler, ok := registry.Get(name)
		require.True(t, ok)
		require.Equal(t, types.RoleAdmin, handler.RequiredRole())
		require.ElementsMatch(t, append(defaultMethodRegistry().List(), name), registry.List())
	}
	_, err := handlers.BuildRegistryWithOperators([]string{"json"})
	require.ErrorContains(t, err, "unknown operator RPC")
}

func TestDefaultRPCUnknownCommands(t *testing.T) {
	for _, role := range []struct {
		name string
		port *PortContext
	}{
		{"guest", &PortContext{}}, {"admin", loopbackAdminPortContext()},
	} {
		t.Run(role.name, func(t *testing.T) {
			graph := types.NewTestServiceGraph(&types.ServiceContainer{BetaRPCAPI: true})
			server := NewServer(ServerOptions{Services: graph, Timeout: time.Second})
			ws := NewWebSocketServer(WebSocketServerOptions{Services: graph, Timeout: time.Second})
			defer ws.Close(t.Context())
			srv := httptest.NewServer(PortMiddleware(role.port, ws))
			defer srv.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.Close()
			post := func(method string, args map[string]any) *httptest.ResponseRecorder {
				t.Helper()
				raw, err := json.Marshal(map[string]any{"method": method, "params": []any{args}})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
				req.RemoteAddr = "127.0.0.1:5000"
				rr := httptest.NewRecorder()
				server.ServeHTTP(rr, req.WithContext(WithPortContext(req.Context(), role.port)))
				return rr
			}
			for _, tc := range []struct{ name, method, fields string }{
				{"unregistered", "no_such_command", `{}`},
				{"empty", "ledger_range", `{}`},
				{"valid", "ledger_range", `{"start_ledger":2,"stop_ledger":5}`},
				{"sparse", "ledger_range", `{"start_ledger":1,"stop_ledger":97}`},
				{"reversed", "ledger_range", `{"start_ledger":5,"stop_ledger":2}`},
				{"oversized", "ledger_range", `{"start_ledger":1,"stop_ledger":1002}`},
				{"literal", "json", `{}`},
				{"wrapped", "json", `{"params":{"method":"version"}}`},
				{"missing", "replay_recover", `{}`},
				{"unusable", "replay_recover", `{"fault_id":false}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					for version := 0; version <= 3; version++ {
						var args map[string]any
						require.NoError(t, json.Unmarshal([]byte(tc.fields), &args))
						args["id"] = float64(7)
						if version != 0 {
							args["api_version"] = float64(version)
						}
						request := maps.Clone(args)
						request["command"] = tc.method
						want := map[string]any{"status": "error", "error": "unknownCmd", "error_code": float64(32), "error_message": "Unknown method.", "request": request}
						reply := post(tc.method, args)
						require.Equal(t, http.StatusOK, reply.Code)
						require.Equal(t, want, decodeEnvelope(t, reply.Body.Bytes()))
						want["type"], want["id"] = "response", float64(7)
						if version != 0 {
							want["api_version"] = float64(version)
						}
						require.Equal(t, want, wsCall(t, conn, request))
						args["ripplerpc"] = "3.0"
						reply = post(tc.method, args)
						require.Equal(t, http.StatusMethodNotAllowed, reply.Code)
						require.JSONEq(t, `{"id":7,"ripplerpc":"3.0","error":{"code":32,"error":"unknownCmd","error_code":32,"message":"Unknown method.","status":"error"}}`, reply.Body.String())
					}
				})
			}
			require.Equal(t, "success", wsCall(t, conn, map[string]any{"command": "version"})["status"])
			require.Equal(t, "missingCommand", wsCall(t, conn, map[string]any{"command": "json", "method": "version"})["error"])
		})
	}
}

func TestDefaultRPCBetaPrecedesLookup(t *testing.T) {
	graph := types.NewTestServiceGraph(&types.ServiceContainer{})
	server := NewServer(ServerOptions{Services: graph, Timeout: time.Second})
	ws := NewWebSocketServer(WebSocketServerOptions{Services: graph, Timeout: time.Second})
	defer ws.Close(t.Context())
	for _, name := range []string{"ledger_range", "json", "replay_recover"} {
		reply := postTransportRequest(t, server, fmt.Sprintf(`{"method":%q,"params":[{"api_version":3}]}`, name))
		require.Equal(t, http.StatusBadRequest, reply.Code)
		require.Contains(t, reply.Body.String(), "invalid_API_version")
		response := wsRoundTrip(t, ws, fmt.Sprintf(`{"command":%q,"api_version":3}`, name))
		require.Equal(t, "invalid_API_version", response.Error)
	}
}
