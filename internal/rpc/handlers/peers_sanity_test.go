package handlers_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestPeersSanityPerRequest(t *testing.T) {
	source := &fakePeerSource{peers: []map[string]any{
		{"track": "diverged"}, {"track": "unknown"}, {"address": "192.0.2.1:51235"},
	}}
	read := func(version int) []map[string]any {
		t.Helper()
		ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, PeerSource: source}
		result, rpcErr := (&handlers.PeersMethod{}).Handle(ctx, nil)
		require.Nil(t, rpcErr)
		return result.(map[string]any)["peers"].([]map[string]any)
	}
	original := []map[string]any{{"track": "diverged"}, {"track": "unknown"}, {"address": "192.0.2.1:51235"}}
	legacy := []map[string]any{
		{"track": "diverged", "sanity": "insane"},
		{"track": "unknown", "sanity": "unknown"},
		{"address": "192.0.2.1:51235"},
	}
	require.Equal(t, legacy, read(types.DefaultApiVersion))
	require.Equal(t, legacy, read(types.ApiVersion1))
	require.Equal(t, original, read(types.ApiVersion2))
	require.Equal(t, original, read(types.ApiVersion3))
	require.Equal(t, original, source.peers)
}
