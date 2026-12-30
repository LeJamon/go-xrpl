package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPeersResponseStructure tests that peers returns the expected response structure.
// Based on rippled Peers_test.cpp testRequest() - basic structure check
func TestPeersResponseStructure(t *testing.T) {
	method := &handlers.PeersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
	}

	result, rpcErr := method.Handle(ctx, nil)

	require.Nil(t, rpcErr, "Expected no error for peers call")
	require.NotNil(t, result, "Expected result")

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Response should contain "peers" key
	assert.Contains(t, resp, "peers", "Response should contain 'peers' key")
}

func TestPeersTransports(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  types.PeerSource
		want any
	}{
		{"absent", nil, nil},
		{"empty", &stubPeerSource{peers: []map[string]any{}}, nil},
		{"populated", &stubPeerSource{peers: []map[string]any{{"public_key": "nABC"}}}, []any{map[string]any{"public_key": "nABC"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services := types.NewTestServiceGraph(&types.ServiceContainer{BetaRPCAPI: true})
			s := NewServer(ServerOptions{Services: services, Timeout: time.Second, PeerSource: tc.src})
			ws := NewWebSocketServer(WebSocketServerOptions{Services: services, Timeout: time.Second, PeerSource: tc.src})
			defer ws.Close(t.Context())
			server := httptest.NewServer(PortMiddleware(loopbackAdminPortContext(), ws))
			defer server.Close()
			conn, _, err := dialTransport(t, server, "", "", "")
			require.NoError(t, err)
			defer conn.Close()

			for _, version := range []int{0, 1, 2, 3} {
				params := map[string]any{}
				if version != 0 {
					params["api_version"] = version
				}
				raw, err := json.Marshal(map[string]any{"method": "peers", "params": []any{params}})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
				req.RemoteAddr = "127.0.0.1:1234"
				rr := httptest.NewRecorder()
				s.ServeHTTP(rr, withLoopbackAdmin(req))
				require.Equal(t, http.StatusOK, rr.Code)
				var reply map[string]any
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reply))

				params["command"] = "peers"
				socket := wsCall(t, conn, params)
				require.Equal(t, "success", socket["status"])
				for _, response := range []map[string]any{reply, socket} {
					result := response["result"].(map[string]any)
					require.Contains(t, result, "peers")
					assert.Equal(t, tc.want, result["peers"], "version %d", version)
					assert.Equal(t, map[string]any{}, result["cluster"])
				}
			}
		})
	}
}

// TestPeersWithEmptyParams tests that peers works with empty params.
func TestPeersWithEmptyParams(t *testing.T) {
	method := &handlers.PeersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
	}

	paramsJSON, err := json.Marshal(map[string]any{})
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr, "Expected no error with empty params")
	require.NotNil(t, result, "Expected result")

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	assert.Contains(t, resp, "peers")
}

// TestPeersMethodMetadata tests the method's metadata functions.
// Verifies admin-only access requirement.
func TestPeersMethodMetadata(t *testing.T) {
	method := &handlers.PeersMethod{}

	t.Run("RequiredRole is Admin", func(t *testing.T) {
		assert.Equal(t, types.RoleAdmin, method.RequiredRole(),
			"peers should require admin role")
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}
