package rpc

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestPathFindNestedID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      any
		include bool
	}{
		{"absent", nil, false}, {"null", nil, false}, {"empty", "", false},
		{"zero", float64(0), true}, {"false", false, true}, {"text", "request", true},
		{"space", " ", true}, {"nbsp", "\u00a0", true}, {"empty array", []any{}, false},
		{"empty object", map[string]any{}, false}, {"object", map[string]any{"id": true}, true},
	} {
		for api := 1; api <= 3; api++ {
			for _, method := range []string{"ripple_path_find", "path_find"} {
				t.Run(fmt.Sprintf("%s/v%d/%s", method, api, tc.name), func(t *testing.T) {
					ws, conn, ctx, view, src, dst := newPathFindReserveHarness(t)
					ws.ensurePathFindRefreshManager().shutdown()
					if method == "ripple_path_find" {
						ws.methodRegistry = defaultMethodRegistry()
						ws.services = pathFindResourceServices(view)
						ctx.Services = ws.services
					}
					ctx.ApiVersion = api
					var params map[string]any
					require.NoError(t, json.Unmarshal([]byte(pathFindResourceParams(pathFindSessionAccountAddress(src), pathFindSessionAccountAddress(dst))), &params))
					if method == "path_find" {
						params["subcommand"] = "create"
					}
					if tc.name != "absent" {
						params["id"] = tc.id
					}
					raw, err := json.Marshal(params)
					require.NoError(t, err)
					cmd := types.WebSocketCommand{Command: method, Params: raw, ID: tc.id, Request: params}
					if method == "path_find" {
						ws.handleSpecialCommand(conn, ctx, cmd, ws.executePathFind)
					} else {
						ws.handleRPCMethod(conn, ctx, cmd)
					}
					reply := specialDispatchResponse(t, conn)
					require.Equal(t, "success", reply["status"], reply)
					outer, present := reply["id"]
					require.Equal(t, tc.name != "absent", present)
					require.Equal(t, tc.id, outer)
					check := func(result any) {
						t.Helper()
						data, err := json.Marshal(result)
						require.NoError(t, err)
						var fields map[string]any
						require.NoError(t, json.Unmarshal(data, &fields))
						id, ok := fields["id"]
						require.Equal(t, tc.include, ok)
						if ok {
							require.Equal(t, tc.id, id)
						}
					}
					check(reply["result"])
					if method == "path_find" {
						session := conn.pathFindSession
						require.NotNil(t, session)
						check(session.Execute(view, true))
						check(session.Status())
						check(session.Close())
					}
				})
			}
		}
	}
}
