package rpc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogLevelReadIgnoresPartition(t *testing.T) {
	services := types.NewTestServiceGraph(&types.ServiceContainer{BetaRPCAPI: true})
	s := NewServer(ServerOptions{Services: services, Timeout: time.Second})
	ws := NewWebSocketServer(WebSocketServerOptions{Services: services, Timeout: time.Second})
	defer ws.Close(t.Context())
	server := httptest.NewServer(PortMiddleware(loopbackAdminPortContext(), ws))
	defer server.Close()
	conn, _, err := dialTransport(t, server, "", "", "")
	require.NoError(t, err)
	defer conn.Close()

	global, partitions := xrpllog.Levels()
	checkUnchanged := func() {
		t.Helper()
		gotGlobal, gotPartitions := xrpllog.Levels()
		assert.Equal(t, global, gotGlobal)
		assert.Equal(t, partitions, gotPartitions)
	}
	for _, version := range []int{0, 1, 2, 3} {
		var want map[string]any
		for _, tc := range []struct {
			name  string
			value any
		}{
			{"omitted", nil},
			{"null", nil},
			{"string", "base"},
			{"array", []any{}},
			{"object", map[string]any{}},
		} {
			params := map[string]any{}
			if version != 0 {
				params["api_version"] = version
			}
			if tc.name != "omitted" {
				params["partition"] = tc.value
			}
			raw, err := json.Marshal(map[string]any{"method": "log_level", "params": []any{params}})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
			req.RemoteAddr = "127.0.0.1:1234"
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, withLoopbackAdmin(req))
			checkUnchanged()
			require.Equal(t, http.StatusOK, rr.Code)
			var reply struct {
				Result map[string]any `json:"result"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reply))
			if tc.name == "omitted" {
				want = reply.Result["levels"].(map[string]any)
				require.IsType(t, "", want["base"])
			}
			assert.Equal(t, "success", reply.Result["status"], "HTTP API %d %s", version, tc.name)
			assert.Equal(t, want, reply.Result["levels"], "HTTP API %d %s", version, tc.name)

			params["command"] = "log_level"
			socket := wsCall(t, conn, params)
			checkUnchanged()
			assert.Equal(t, "success", socket["status"], "WS API %d %s", version, tc.name)
			assert.Equal(t, map[string]any{"levels": want}, socket["result"], "WS API %d %s", version, tc.name)
		}
	}
}
