package rpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestNestedMethodHasToMatchTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"absent", `{"method":"ping","params":[{}]}`, ""},
		{"same", `{"method":"ping","params":[{"method":"ping"}]}`, ""},
		{"same up to a NUL", `{"method":"ping","params":[{"method":"ping\u0000x"}]}`, ""},
		{"other", `{"method":"ping","params":[{"method":"ledger"}]}`, "unknownCmd"},
		{"number", `{"method":"ping","params":[{"method":5}]}`, "unknownCmd"},
		{"null", `{"method":"ping","params":[{"method":null}]}`, "unknownCmd"},
		{"object", `{"method":"ping","params":[{"method":{}}]}`, "internal"},
		{"array", `{"method":"ping","params":[{"method":["ping"]}]}`, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran := false
			srv := newHardeningServer(t, time.Second, "ping", &stubHandler{handle: func(*types.RpcContext, json.RawMessage) (any, *rpcerrors.RpcError) {
				ran = true
				return map[string]any{}, nil
			}})
			recorder := httptest.NewRecorder()
			srv.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body)
			}
			got, _ := decodeEnvelope(t, recorder.Body.Bytes())["error"].(string)
			if got != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
			if ran != (tc.want == "") {
				t.Errorf("handler ran = %v", ran)
			}
		})
	}
}

func TestBatchEntryIgnoresMethodInsideParams(t *testing.T) {
	srv := newHardeningServer(t, time.Second, "ping", &stubHandler{})
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/",
		strings.NewReader(`{"method":"batch","params":[{"method":"ping","params":[{"method":"ledger"}]}]}`)))
	if body := recorder.Body.String(); strings.Contains(body, "unknownCmd") || !strings.Contains(body, `"ok":true`) {
		t.Errorf("body = %s", body)
	}
}
