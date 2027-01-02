package rpc

import (
	"encoding/json"
	"fmt"
	"net"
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

func TestPingUnlimitedConsumer(t *testing.T) {
	local := []net.IPNet{mustParseCIDR("127.0.0.0/8")}
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		port      PortContext
		user      string
		unlimited bool
	}{
		{"guest", PortContext{}, "", false},
		{"proxy", PortContext{SecureGatewayNets: local}, "", false},
		{"admin", PortContext{AdminNets: local}, "", true},
		{"identified", PortContext{SecureGatewayNets: local}, "alice", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services := types.NewTestServiceGraph(&types.ServiceContainer{BetaRPCAPI: true})
			srv := &Server{registry: reg, services: services}
			ws := NewWebSocketServer(WebSocketServerOptions{Services: services, Registry: reg})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws.ServeHTTP(w, r.WithContext(WithPortContext(r.Context(), &tc.port)))
			}))
			defer server.Close()
			defer ws.Close(t.Context())
			headers := http.Header{}
			if tc.user != "" {
				headers.Set("X-User", tc.user)
			}
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), headers)
			require.NoError(t, err)
			defer client.Close()
			for api := 1; api <= 3; api++ {
				body := fmt.Sprintf(`{"method":"ping","params":[{"api_version":%d}]}`, api)
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				req.RemoteAddr = "127.0.0.1:51000"
				req.Header = headers.Clone()
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, req.WithContext(WithPortContext(req.Context(), &tc.port)))
				require.Equal(t, http.StatusOK, rr.Code)
				var reply struct {
					Result map[string]any `json:"result"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reply))
				require.Equal(t, "success", reply.Result["status"])
				require.NotContains(t, reply.Result, "unlimited")

				require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
				require.NoError(t, client.WriteJSON(map[string]any{"command": "ping", "id": "test", "api_version": api}))
				var envelope map[string]any
				require.NoError(t, client.ReadJSON(&envelope))
				require.Equal(t, "test", envelope["id"])
				require.Equal(t, "response", envelope["type"])
				require.Equal(t, "success", envelope["status"])
				require.Equal(t, float64(api), envelope["api_version"])
				result, ok := envelope["result"].(map[string]any)
				require.True(t, ok)
				if tc.unlimited {
					require.Equal(t, true, result["unlimited"])
				} else {
					require.NotContains(t, result, "unlimited")
				}
			}
		})
	}
}
