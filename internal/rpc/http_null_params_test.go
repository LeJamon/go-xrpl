package rpc

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestHTTPSingleNullParameter(t *testing.T) {
	reg, err := handlers.BuildRegistry()
	require.NoError(t, err)
	srv := &Server{registry: reg, services: types.NewTestServiceGraph(&types.ServiceContainer{})}
	admin := &PortContext{AdminNets: []net.IPNet{mustParseCIDR("127.0.0.0/8")}}
	for _, tc := range []struct {
		method string
		field  string
		guest  bool
	}{
		{"fetch_info", "info", false},
		{"feature", "features", true},
		{"log_level", "levels", false},
		{"can_delete", "error", false},
	} {
		for _, port := range []*PortContext{admin, {}} {
			t.Run(fmt.Sprintf("%s/admin=%t", tc.method, port == admin), func(t *testing.T) {
				var baseline map[string]any
				for _, params := range []string{"", "null", "[]", "[{}]", "[null]", "[ null ]"} {
					body := `{"method":"` + tc.method + `"`
					if params != "" {
						body += `,"params":` + params
					}
					req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body+"}"))
					req.RemoteAddr = "127.0.0.1:51000"
					rr := httptest.NewRecorder()
					srv.ServeHTTP(rr, req.WithContext(WithPortContext(req.Context(), port)))
					if port != admin && !tc.guest {
						require.Equal(t, http.StatusForbidden, rr.Code, params)
						continue
					}
					require.Equal(t, http.StatusOK, rr.Code, params)
					var res struct {
						Result map[string]any `json:"result"`
					}
					require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &res))
					if tc.method == "can_delete" {
						require.Equal(t, "error", res.Result["status"], params)
						require.Equal(t, "notEnabled", res.Result["error"], params)
					} else {
						require.Equal(t, "success", res.Result["status"], params)
						require.IsType(t, map[string]any{}, res.Result[tc.field])
					}
					if params == "" {
						baseline = res.Result
					}
					require.Equal(t, baseline, res.Result, params)
				}
			})
		}
	}
}
