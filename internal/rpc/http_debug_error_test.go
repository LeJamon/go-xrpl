package rpc

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/stretchr/testify/require"
)

func TestHTTPDebugErrorMember(t *testing.T) {
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	server := &Server{registry: reg, services: types.NewTestServiceGraph(&types.ServiceContainer{BetaRPCAPI: true})}
	previous := xrpllog.Root()
	t.Cleanup(func() { xrpllog.SetRoot(previous) })
	for _, tc := range []struct {
		name     string
		level    xrpllog.Level
		override map[string]xrpllog.Level
		debug    bool
	}{
		{"normal", xrpllog.LevelError, nil, false},
		{"debug", xrpllog.LevelDebug, nil, true},
		{"enabled", xrpllog.LevelError, map[string]xrpllog.Level{xrpllog.PartitionRPC: xrpllog.LevelDebug}, true},
		{"disabled", xrpllog.LevelDebug, map[string]xrpllog.Level{xrpllog.PartitionRPC: xrpllog.LevelInfo}, false},
	} {
		cfg := &xrpllog.Config{Level: tc.level, Output: io.Discard, Partitions: tc.override}
		xrpllog.SetRoot(xrpllog.New(xrpllog.NewHandler(cfg), cfg))
		for _, rpc := range []string{"1.0", "2.0", "3.0"} {
			for api := 1; api <= 3; api++ {
				t.Run(fmt.Sprintf("%s/%s/v%d", tc.name, rpc, api), func(t *testing.T) {
					batch := make([]string, 0, 3)
					for i, method := range []string{"unregistered", "version", "account_info"} {
						fields := fmt.Sprintf(`"id":%d,"jsonrpc":"2.0","ripplerpc":"%s","api_version":%d`, i+1, rpc, api)
						batch = append(batch, fmt.Sprintf(`{"method":"%s",%s}`, method, fields))
						rr := postTransportRequest(t, server, fmt.Sprintf(`{"method":"%s","params":[{%s}]}`, method, fields))
						status := http.StatusOK
						if rpc == "3.0" {
							status = []int{http.StatusMethodNotAllowed, http.StatusOK, http.StatusBadRequest}[i]
						}
						require.Equal(t, status, rr.Code)
						var reply map[string]any
						require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reply))
						checkDebugErrorMember(t, reply, i, rpc, tc.debug)
					}
					rr := postTransportRequest(t, server, `{"method":"batch","params":[`+strings.Join(batch, ",")+`]}`)
					require.Equal(t, http.StatusOK, rr.Code)
					var replies []map[string]any
					require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &replies))
					require.Len(t, replies, 3)
					for i, reply := range replies {
						checkDebugErrorMember(t, reply, i, rpc, tc.debug)
					}
				})
			}
		}
	}
}

func checkDebugErrorMember(t *testing.T, reply map[string]any, index int, rpc string, debug bool) {
	t.Helper()
	require.Equal(t, float64(index+1), reply["id"])
	require.Equal(t, rpc, reply["ripplerpc"])
	if index == 1 {
		require.NotContains(t, reply, "error")
		require.Contains(t, reply["result"], "version")
		require.NotContains(t, reply["result"], "error_message")
		return
	}
	message := []string{"Unknown method.", "", "Missing field 'account'."}[index]
	if rpc == "1.0" {
		require.NotContains(t, reply, "error")
		require.Equal(t, message, reply["result"].(map[string]any)["error_message"])
		return
	}
	code := []float64{32, 0, 31}[index]
	name := []string{"unknownCmd", "", "invalidParams"}[index]
	want := map[string]any{"error": name, "error_code": code, "code": code, "message": message, "status": "error"}
	if debug {
		want["error_message"] = nil
	}
	require.Equal(t, want, reply["error"])
}
