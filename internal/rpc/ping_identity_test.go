package rpc

import (
	"encoding/json"
	"fmt"
	"maps"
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

func TestPingGatewayIdentity(t *testing.T) {
	local := []net.IPNet{mustParseCIDR("127.0.0.0/8")}
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		port PortContext
		user string
		role string
	}{
		{"guest", PortContext{}, "ignored", ""},
		{"admin", PortContext{AdminNets: local}, "ignored", "admin"},
		{"proxy", PortContext{SecureGatewayNets: local}, "", "proxied"},
		{"identified", PortContext{SecureGatewayNets: local}, "xrposhi", "identified"},
	} {
		for _, ip := range []string{"", "192.0.2.10", "2001:db8:3333:4444:5555:6666:7777:8888", "127.0.0.1"} {
			t.Run(tc.name+"/"+ip, func(t *testing.T) {
				checkPingIdentity(t, reg, &tc.port, tc.user, tc.role, ip)
			})
		}
	}
}

func checkPingIdentity(t *testing.T, reg *types.MethodRegistry, port *PortContext, user, role, ip string) {
	t.Helper()
	services := types.NewTestServiceGraph(&types.ServiceContainer{BetaRPCAPI: true})
	srv := &Server{registry: reg, services: services}
	ws := NewWebSocketServer(WebSocketServerOptions{Services: services, Registry: reg})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws.ServeHTTP(w, r.WithContext(WithPortContext(r.Context(), port)))
	}))
	defer server.Close()
	defer ws.Close(t.Context())
	headers := http.Header{}
	if user != "" {
		headers.Set("X-User", user)
	}
	if ip != "" {
		headers.Set("X-Forwarded-For", ip)
	}
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), headers)
	require.NoError(t, err)
	defer client.Close()
	want := map[string]any{}
	if role != "" {
		want["role"] = role
	}
	if role == "identified" {
		want["username"] = user
	}
	if ip != "" && (role == "identified" || role == "proxied") {
		want["ip"] = ip
	}
	for api := 1; api <= 3; api++ {
		t.Run(fmt.Sprintf("ws/v%d", api), func(t *testing.T) {
			require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
			require.NoError(t, client.WriteJSON(map[string]any{"command": "ping", "id": "test", "api_version": api}))
			var envelope map[string]any
			require.NoError(t, client.ReadJSON(&envelope))
			result, ok := envelope["result"].(map[string]any)
			require.True(t, ok)
			if flag, present := result["unlimited"]; present {
				require.True(t, role == "admin" || role == "identified")
				require.Equal(t, true, flag)
				delete(result, "unlimited")
			}
			require.Equal(t, map[string]any{"type": "response", "status": "success", "api_version": float64(api), "id": "test", "result": want}, envelope)
		})
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("http/v%d/batch=%t", api, batch), func(t *testing.T) {
				checkPingHTTP(t, srv, port, headers, api, batch, want)
			})
		}
	}
}

func checkPingHTTP(t *testing.T, srv *Server, port *PortContext, headers http.Header, api int, batch bool, want map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"method":"ping","params":[{"api_version":%d}]}`, api)
	if batch {
		body = `{"method":"batch","params":[` + body + `]}`
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:51000"
	req.Header = headers.Clone()
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req.WithContext(WithPortContext(req.Context(), port)))
	require.Equal(t, http.StatusOK, rr.Code)
	var reply any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reply))
	wantResult := maps.Clone(want)
	wantResult["status"] = "success"
	var expected any = map[string]any{"result": wantResult}
	if batch {
		expected = []any{expected}
	}
	require.Equal(t, expected, reply)
}
