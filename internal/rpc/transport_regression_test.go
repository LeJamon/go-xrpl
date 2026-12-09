package rpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const transportRegressionClientIP = "203.0.113.5"

type wrappedURLSubscriptionService struct {
	types.URLSubscriptionService
}

func postTransportRegressionRequest(t *testing.T, server *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.RemoteAddr = transportRegressionClientIP + ":1234"
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, req)
	return recorder
}

func newTransportRegressionServer(t *testing.T) *Server {
	t.Helper()
	server := NewServer(ServerOptions{
		Timeout:  time.Second,
		Services: types.NewTestServiceGraph(types.NewServiceContainer(nil)),
		Registry: mustTestMethodRegistry(t, map[string]types.MethodHandler{
			"ping": &stubHandler{},
			"stop": &stubHandler{role: types.RoleAdmin},
			"fail": &stubHandler{
				handle: func(*types.RpcContext, json.RawMessage) (any, *rpcerrors.RpcError) {
					return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
				},
			},
			"gated": &condStubHandler{cond: types.NeedsNetworkConnection},
		}),
	})
	server.resourceManager = resource.NewManager(nil, nil)
	return server
}

func TestRPCResponseIDsUseValidUTF8(t *testing.T) {
	httpServer := newTransportRegressionServer(t)
	ws := NewWebSocketServer(WebSocketServerOptions{
		Registry: mustTestMethodRegistry(t, map[string]types.MethodHandler{"ping": &stubHandler{}}),
	})
	for _, tc := range []struct {
		name, escapedID, wantID string
	}{
		{"ordinary escapes", `prefix\u0041\u03A9suffix`, "^prefixAΩsuffix$"},
		{"unpaired low surrogate", `prefix\uDC00suffix`, "^prefix�+suffix$"},
		{"valid surrogate pair", `prefix\uD83D\uDE00suffix`, "^prefix😀suffix$"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpReply := postTransportRegressionRequest(t, httpServer, `{"method":"ping","params":[{"id":"`+tc.escapedID+`"}]}`)
			require.Equal(t, http.StatusOK, httpReply.Code)
			wsReply := wsRawRoundTrip(t, ws, `{"command":"ping","id":"`+tc.escapedID+`"}`)
			for transport, raw := range map[string][]byte{"HTTP": httpReply.Body.Bytes(), "WebSocket": wsReply} {
				require.True(t, utf8.Valid(raw), "%s reply contains invalid UTF-8: %x", transport, raw)
				var reply struct {
					ID string `json:"id"`
				}
				require.NoError(t, json.Unmarshal(raw, &reply), transport)
				require.Regexp(t, tc.wantID, reply.ID, transport)
			}
		})
	}
}

func TestTransportConstructorsShareInjectedResourceManager(t *testing.T) {
	manager := resource.NewManager(nil, nil)
	httpServer := NewServer(ServerOptions{Timeout: time.Second, Services: nil, ResourceManager: manager})
	wsServer := NewWebSocketServer(WebSocketServerOptions{Timeout: time.Second, Services: nil, ResourceManager: manager})

	require.Same(t, manager, httpServer.resourceManager)
	require.Same(t, manager, wsServer.resourceManager)
	consumer := manager.NewInboundEndpoint("192.0.2.1")
	require.NotNil(t, consumer)
	consumer.Charge(resource.FeeMalformedRPC(), "shared-client")
	assert.Greater(t, consumer.Balance(), int64(0))
	consumer.Release()

	defaultHTTP := NewServer(ServerOptions{Timeout: time.Second})
	defaultWS := NewWebSocketServer(WebSocketServerOptions{Timeout: time.Second})
	require.NotNil(t, defaultHTTP.resourceManager)
	require.NotNil(t, defaultWS.resourceManager)
	require.NotSame(t, defaultHTTP.resourceManager, defaultWS.resourceManager)
}

func TestLedgerDataLimitErrorAccounting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		params   string
		token    string
		cost     int
		finished uint64
		errored  uint64
	}{
		{"integer overflow", `{"ledger_index":"current","limit":2147483648}`, "internal", resource.FeeExceptionRPC().Cost(), 0, 1},
		{"real with structured ID", `{"ledger_index":"current","id":{},"limit":2147483648.0}`, "invalidParams", resource.FeeReferenceRPC().Cost(), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diagnostics := NewRPCDiagnostics()
			server := NewServer(ServerOptions{
				Timeout: time.Second,
				Services: types.NewTestServiceGraph(&types.ServiceContainer{
					Ledger:         &ledgerDataMock{mockLedgerService: newMockLedgerService()},
					RPCDiagnostics: diagnostics,
				}),
				ResourceManager: resource.NewManager(nil, nil),
				Registry: mustTestMethodRegistry(t, map[string]types.MethodHandler{
					"ledger_data": &handlers.LedgerDataMethod{},
				}),
			})

			response := postTransportRegressionRequest(t, server, `{"method":"ledger_data","params":[`+tc.params+`]}`)
			assert.Equal(t, tc.token, decodeEnvelope(t, response.Body.Bytes())["error"])
			assert.Equal(t, uint32(tc.cost/resource.DecayWindowSeconds), transportRegressionLocalBalance(t, server.resourceManager))
			stats := diagnostics.Snapshot().Methods["ledger_data"]
			assert.Equal(t, uint64(1), stats.Started)
			assert.Equal(t, tc.finished, stats.Finished)
			assert.Equal(t, tc.errored, stats.Errored)
		})
	}
}

func TestRPCConstructorsUseExplicitDependencies(t *testing.T) {
	container := types.NewServiceContainer(nil)
	clientLoad := types.NewClientLoadShedder()
	container.ClientLoad = clientLoad
	services := types.NewTestServiceGraph(container)
	manager := subscription.NewManager()
	provider := stubLedgerInfoProvider{ledgerAvailable: true}
	peerSource := &stubPeerSource{}

	httpServer := NewServer(ServerOptions{
		Timeout:         time.Second,
		Services:        services,
		ResourceManager: resource.NewManager(nil, nil),
		PeerSource:      peerSource,
	})
	wsServer := NewWebSocketServer(WebSocketServerOptions{
		Timeout:             time.Second,
		Services:            services,
		ResourceManager:     httpServer.resourceManager,
		PeerSource:          peerSource,
		PingInterval:        5 * time.Second,
		LedgerInfoProvider:  provider,
		SubscriptionManager: manager,
	})

	if container.ClientLoad != clientLoad {
		t.Fatal("RPC constructors mutated the service container")
	}
	clientLoad.Begin()
	if httpServer.services.ClientLoad().InFlight() != 1 || wsServer.services.ClientLoad().InFlight() != 1 {
		t.Fatal("HTTP and WebSocket servers did not observe the shared client-load shedder")
	}
	if wsServer.SubscriptionManager() != manager {
		t.Fatal("WebSocket server did not retain the explicitly supplied subscription manager")
	}
	if wsServer.pingInterval != 5*time.Second || wsServer.ledgerInfoProvider != provider {
		t.Fatal("WebSocket options were not applied")
	}
	if _, ok := httpServer.registry.Get("ping"); !ok {
		t.Fatal("HTTP method registry was not ready at construction return")
	}
	if _, ok := wsServer.methodRegistry.Get("ping"); !ok {
		t.Fatal("WebSocket method registry was not ready at construction return")
	}

	registryManager := subscription.NewManager()
	urlSubscriptions := NewURLSubscriptionService(registryManager, services, provider)
	sharedWS := NewWebSocketServer(WebSocketServerOptions{
		Services:            services,
		SubscriptionManager: subscription.NewManager(),
		URLSubscriptions:    urlSubscriptions,
	})
	require.Same(t, registryManager, sharedWS.SubscriptionManager())
	require.Same(t, urlSubscriptions, sharedWS.URLSubscriptionService())

	custom := &wrappedURLSubscriptionService{URLSubscriptionService: urlSubscriptions}
	customManager := subscription.NewManager()
	customWS := NewWebSocketServer(WebSocketServerOptions{
		Services:            services,
		SubscriptionManager: customManager,
		URLSubscriptions:    custom,
	})
	require.Same(t, customManager, customWS.SubscriptionManager())
	require.Same(t, custom, customWS.URLSubscriptionService())

	var nilRegistry *urlSubscriptionRegistry
	var nilWrapped *wrappedURLSubscriptionService
	for name, service := range map[string]types.URLSubscriptionService{
		"registry": nilRegistry,
		"wrapped":  nilWrapped,
	} {
		t.Run("typed nil "+name, func(t *testing.T) {
			typedNilHTTP := NewServer(ServerOptions{
				Services:         services,
				URLSubscriptions: service,
			})
			require.Nil(t, typedNilHTTP.urlSubscriptions)

			typedNilWS := NewWebSocketServer(WebSocketServerOptions{
				Services:            services,
				SubscriptionManager: manager,
				URLSubscriptions:    service,
			})
			require.Same(t, manager, typedNilWS.SubscriptionManager())
			require.NotNil(t, typedNilWS.URLSubscriptionService())
		})
	}
}

func seedTransportRegressionLoad(manager *resource.Manager, balance int) {
	_ = manager.ImportConsumers("transport-regression", resource.Gossip{Items: []resource.GossipItem{{
		Address: transportRegressionClientIP,
		Balance: uint32(balance),
	}}})
}

func transportRegressionLocalBalance(t *testing.T, manager *resource.Manager) uint32 {
	return resourceLocalBalance(t, manager, transportRegressionClientIP)
}

func resourceLocalBalance(t *testing.T, manager *resource.Manager, address string) uint32 {
	t.Helper()
	consumer := manager.NewInboundEndpoint(address)
	require.NotNil(t, consumer)
	defer consumer.Release()
	for _, entry := range manager.Snapshot(0) {
		if entry.Address == "IP Address: "+address && entry.Type == resource.KindInbound.String() {
			return uint32(entry.Local)
		}
	}
	return 0
}

func batchRegressionResult(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var replies []map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &replies))
	require.Len(t, replies, 1)
	result, ok := replies[0]["result"].(map[string]any)
	require.True(t, ok, "batch response has no result: %v", replies[0])
	return result
}

func batchRegressionError(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var replies []map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &replies))
	require.Len(t, replies, 1)
	return nestedBatchError(t, replies[0])
}

func TestHTTPAdmissionOrderingAtTransportBoundary(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		body := `{"method":"ping","params":[{"api_version":99}]}`
		if batch {
			name = "batch"
			body = `{"method":"batch","params":[{"method":"ping","api_version":99}]}`
		}
		t.Run("invalid API precedes overload/"+name, func(t *testing.T) {
			server := newTransportRegressionServer(t)
			seedTransportRegressionLoad(server.resourceManager, resource.DropThreshold)

			recorder := postTransportRegressionRequest(t, server, body)

			if batch {
				assert.Equal(t, http.StatusOK, recorder.Code)
				errorObject := batchRegressionError(t, recorder)
				assert.Equal(t, float64(rpcerrors.WrongVersionJSONRPCCode), errorObject["code"])
				assert.Equal(t, rpcerrors.InvalidApiVersionToken, errorObject["message"])
			} else {
				assert.Equal(t, http.StatusBadRequest, recorder.Code)
				assert.Equal(t, rpcerrors.InvalidApiVersionToken+"\r\n", recorder.Body.String())
			}
			assert.Greater(t, transportRegressionLocalBalance(t, server.resourceManager), uint32(0))
		})
	}

	overloadCases := []struct {
		name  string
		body  string
		batch bool
	}{
		{name: "single forbidden", body: `{"method":"stop","params":[{}]}`},
		{name: "single malformed method", body: `{"method":7,"params":[{}]}`},
		{name: "single malformed params", body: `{"method":"ping","params":[1]}`},
		{name: "single malformed ripplerpc", body: `{"method":"ping","params":[{"ripplerpc":2}]}`},
		{name: "batch forbidden", body: `{"method":"batch","params":[{"method":"stop"}]}`, batch: true},
		{name: "batch malformed method", body: `{"method":"batch","params":[{"method":7}]}`, batch: true},
		{name: "batch malformed ripplerpc", body: `{"method":"batch","params":[{"method":"ping","ripplerpc":2}]}`, batch: true},
	}
	for _, test := range overloadCases {
		t.Run("overload precedes "+test.name, func(t *testing.T) {
			server := newTransportRegressionServer(t)
			seedTransportRegressionLoad(server.resourceManager, resource.DropThreshold)

			recorder := postTransportRegressionRequest(t, server, test.body)

			if test.batch {
				assert.Equal(t, http.StatusOK, recorder.Code)
				errorObject := batchRegressionError(t, recorder)
				assert.Equal(t, float64(serverOverloadedJSONRPCCode), errorObject["code"])
				assert.Equal(t, "Server is overloaded", errorObject["message"])
			} else {
				assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				assert.Equal(t, "Server is overloaded\r\n", recorder.Body.String())
			}
			assert.Equal(t, uint32(resource.FeeDrop().Cost()/resource.DecayWindowSeconds), transportRegressionLocalBalance(t, server.resourceManager))
		})
	}
}

func TestHTTPForbiddenPrecedesMalformedTransportFields(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		batch bool
	}{
		{name: "single params", body: `{"method":"stop","params":[1]}`},
		{name: "single ripplerpc", body: `{"method":"stop","params":[{"ripplerpc":2}]}`},
		{name: "batch ripplerpc", body: `{"method":"batch","params":[{"method":"stop","ripplerpc":2}]}`, batch: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTransportRegressionServer(t)

			recorder := postTransportRegressionRequest(t, server, test.body)

			if test.batch {
				assert.Equal(t, http.StatusOK, recorder.Code)
				errorObject := batchRegressionError(t, recorder)
				assert.Equal(t, float64(forbiddenJSONRPCCode), errorObject["code"])
				assert.Equal(t, "Forbidden", errorObject["message"])
			} else {
				assert.Equal(t, http.StatusForbidden, recorder.Code)
				assert.Equal(t, "Forbidden\r\n", recorder.Body.String())
			}
			assert.Equal(t, uint32(resource.FeeMalformedRPC().Cost()/resource.DecayWindowSeconds), transportRegressionLocalBalance(t, server.resourceManager))
		})
	}
}

func TestHTTPMalformedAndForbiddenExactLoadCharge(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "single malformed method", body: `{"method":7,"params":[{}]}`},
		{name: "single malformed params", body: `{"method":"ping","params":[1]}`},
		{name: "single malformed ripplerpc", body: `{"method":"ping","params":[{"ripplerpc":2}]}`},
		{name: "single forbidden", body: `{"method":"stop","params":[{}]}`},
		{name: "batch malformed method", body: `{"method":"batch","params":[{"method":7}]}`},
		{name: "batch malformed ripplerpc", body: `{"method":"batch","params":[{"method":"ping","ripplerpc":2}]}`},
		{name: "batch forbidden", body: `{"method":"batch","params":[{"method":"stop"}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTransportRegressionServer(t)

			postTransportRegressionRequest(t, server, test.body)

			assert.Equal(t, uint32(resource.FeeMalformedRPC().Cost()/resource.DecayWindowSeconds), transportRegressionLocalBalance(t, server.resourceManager))
		})
	}
}

func TestHTTPEarlyDispatchErrorsChargeReferenceAndWarn(t *testing.T) {
	tests := []struct {
		name   string
		method string
		token  string
		setup  func(*Server)
	}{
		{
			name:   "busy",
			method: "ping",
			token:  "tooBusy",
			setup: func(server *Server) {
				server.services = types.NewTestServiceGraph(&types.ServiceContainer{ClientLoad: saturatedShedder()})
			},
		},
		{name: "unknown", method: "does_not_exist", token: "unknownCmd", setup: func(*Server) {}},
		{
			name:   "condition",
			method: "gated",
			token:  "noNetwork",
			setup: func(server *Server) {
				server.services = types.NewTestServiceGraph(&types.ServiceContainer{Ledger: newMockLedgerService()})
			},
		},
	}
	for _, test := range tests {
		for _, batch := range []bool{false, true} {
			name := "single"
			body := `{"method":"` + test.method + `","params":[{}]}`
			if batch {
				name = "batch"
				body = `{"method":"batch","params":[{"method":"` + test.method + `"}]}`
			}
			t.Run(test.name+"/"+name, func(t *testing.T) {
				server := newTransportRegressionServer(t)
				test.setup(server)
				seedTransportRegressionLoad(server.resourceManager, resource.WarningThreshold)

				recorder := postTransportRegressionRequest(t, server, body)

				assert.Equal(t, http.StatusOK, recorder.Code)
				var result map[string]any
				if batch {
					result = batchRegressionResult(t, recorder)
				} else {
					result = decodeEnvelope(t, recorder.Body.Bytes())
				}
				assert.Equal(t, test.token, result["error"])
				assert.Equal(t, "load", result["warning"])
				assert.Equal(t, uint32((resource.FeeReferenceRPC().Cost()+resource.FeeWarning().Cost())/resource.DecayWindowSeconds), transportRegressionLocalBalance(t, server.resourceManager))
			})
		}
	}
}

const recursiveCredentialFields = `"SeCrEt":"private-1","nested":{"SEED":"private-2","items":[{"PassPhrase":"private-3","Seed_Hex":"private-4"},{"SeedHex":"private-5","Password":"private-6","public":"visible"}],"deeper":{"Url_Password":"private-7","UrlPassword":"private-8","Admin_Password":"private-9","AdminPassword":"private-10"}}`

func assertRecursiveCredentialRedaction(t *testing.T, body []byte) {
	t.Helper()
	for _, secret := range []string{
		"private-1", "private-2", "private-3", "private-4", "private-5",
		"private-6", "private-7", "private-8", "private-9", "private-10",
	} {
		assert.NotContains(t, string(body), secret)
	}
	assert.Contains(t, string(body), "visible")

	var value any
	require.NoError(t, json.Unmarshal(body, &value))
	credentialNames := map[string]struct{}{
		"SeCrEt":         {},
		"SEED":           {},
		"PassPhrase":     {},
		"Seed_Hex":       {},
		"SeedHex":        {},
		"Password":       {},
		"Url_Password":   {},
		"UrlPassword":    {},
		"Admin_Password": {},
		"AdminPassword":  {},
	}
	masked := 0
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for key, item := range value {
				if _, credential := credentialNames[key]; credential {
					masked++
					assert.Equal(t, maskedValue, item, "credential %s was not masked", key)
					continue
				}
				walk(item)
			}
		case []any:
			for _, item := range value {
				walk(item)
			}
		}
	}
	walk(value)
	assert.Equal(t, len(credentialNames), masked)
}

func TestBatchAllErrorEchoesRecursivelyRedactCredentials(t *testing.T) {
	tests := []struct {
		name       string
		element    string
		overloaded bool
	}{
		{name: "non-object", element: `[{` + recursiveCredentialFields + `}]`},
		{name: "invalid API", element: `{"method":"ping","api_version":99,` + recursiveCredentialFields + `}`},
		{name: "overload", element: `{"method":"ping",` + recursiveCredentialFields + `}`, overloaded: true},
		{name: "forbidden", element: `{"method":"stop",` + recursiveCredentialFields + `}`},
		{name: "missing method", element: `{` + recursiveCredentialFields + `}`},
		{name: "null method", element: `{"method":null,` + recursiveCredentialFields + `}`},
		{name: "non-string method", element: `{"method":7,` + recursiveCredentialFields + `}`},
		{name: "empty method", element: `{"method":"",` + recursiveCredentialFields + `}`},
		{name: "malformed ripplerpc", element: `{"method":"ping","ripplerpc":2,` + recursiveCredentialFields + `}`},
		{name: "unknown method", element: `{"method":"does_not_exist",` + recursiveCredentialFields + `}`},
		{name: "handler error", element: `{"method":"fail",` + recursiveCredentialFields + `}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTransportRegressionServer(t)
			if test.overloaded {
				seedTransportRegressionLoad(server.resourceManager, resource.DropThreshold)
			}
			body := `{"method":"batch","params":[` + test.element + `]}`

			recorder := postTransportRegressionRequest(t, server, body)

			assert.Equal(t, http.StatusOK, recorder.Code)
			assertRecursiveCredentialRedaction(t, recorder.Body.Bytes())
		})
	}
}

func TestBuildXrplResponseBodyDoesNotMutateHandlerResult(t *testing.T) {
	result := map[string]any{
		"value":  7,
		"nested": map[string]any{"ok": true},
	}
	want := map[string]any{
		"value":  7,
		"nested": map[string]any{"ok": true},
	}

	response := buildXrplResponseBody(nil, result, nil, &jsonRPCResponseOptions{Warning: "load"})

	assert.True(t, reflect.DeepEqual(want, result), "handler result mutated: %v", result)
	assert.NotContains(t, result, "status")
	assert.NotContains(t, result, "warning")
	responseResult, ok := response["result"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "success", responseResult["status"])
	assert.Equal(t, "load", responseResult["warning"])
}

func TestBuildXrplResponseBodyHandlesTypedNilMap(t *testing.T) {
	var result map[string]any

	response := buildXrplResponseBody(nil, result, nil, nil)

	responseResult, ok := response["result"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"status": "success"}, responseResult)
	assert.NotContains(t, responseResult, "data")
}

func TestTransportJSONNumberBoundsAndCanonicalization(t *testing.T) {
	valid := []struct {
		raw       string
		wantType  reflect.Type
		canonical string
	}{
		{raw: `-2147483648`, wantType: reflect.TypeOf(int32(0)), canonical: `-2147483648`},
		{raw: `2147483647`, wantType: reflect.TypeOf(int32(0)), canonical: `2147483647`},
		{raw: `2147483648`, wantType: reflect.TypeOf(uint32(0)), canonical: `2147483648`},
		{raw: `4294967295`, wantType: reflect.TypeOf(uint32(0)), canonical: `4294967295`},
		{raw: `-0`, wantType: reflect.TypeOf(int32(0)), canonical: `0`},
		{raw: `1.0`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `1`},
		{raw: `1e0`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `1`},
		{raw: `1.25e2`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `125`},
		{raw: `999999999999999.0`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `999999999999999`},
		{raw: `1000000000000000.0`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `1000000000000000`},
		{raw: `10000000000000000.0`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `1e+16`},
		{raw: `0.0001`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `0.0001`},
		{raw: `0.00001`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `1e-05`},
		{raw: `1e20`, wantType: reflect.TypeOf(jsonReal(0)), canonical: `1e+20`},
	}
	for _, test := range valid {
		t.Run(test.raw, func(t *testing.T) {
			var value any
			require.NoError(t, decodeJSONUseNumber([]byte(test.raw), &value))
			assert.Equal(t, test.wantType, reflect.TypeOf(value))
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			assert.Equal(t, test.canonical, string(encoded))
		})
	}

	for _, raw := range []string{`4294967296`, `-2147483649`} {
		t.Run("reject "+raw, func(t *testing.T) {
			var value any
			err := decodeJSONUseNumber([]byte(raw), &value)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "exceeds the allowable range")
		})
	}
}

func TestTransportJsonCppMemberNames(t *testing.T) {
	handler := &stubHandler{handle: func(_ *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
		var fields struct {
			Rows []map[string]json.RawMessage `json:"rows"`
		}
		if err := json.Unmarshal(params, &fields); err != nil || len(fields.Rows) != 1 {
			return nil, rpcerrors.RpcErrorInvalidParams("missing rows")
		}
		return map[string]any{"number": string(fields.Rows[0]["number"]), "value": fields.Rows[0]["value"]}, nil
	}}
	httpServer := newHardeningServer(t, time.Second, "inspect", handler)
	ws := NewWebSocketServer(WebSocketServerOptions{Timeout: time.Second, Registry: mustTestMethodRegistry(t, map[string]types.MethodHandler{"inspect": handler})})
	const fields = `"id":{},"rows\u0000tail":[{"number\u0000tail":1.0,"value":"hi\u0000tail"}]`
	reply := postTransportRegressionRequest(t, httpServer, `{"method\u0000tail":"inspect","params\u0000tail":[{`+fields+`}]}`)
	require.Equal(t, http.StatusOK, reply.Code)
	result := decodeEnvelope(t, reply.Body.Bytes())
	assert.Equal(t, "1.0", result["number"])
	assert.Equal(t, "hi", result["value"])

	reply = postTransportRegressionRequest(t, httpServer, `{"Method":"inspect","params":[{`+fields+`}]}`)
	assert.Equal(t, http.StatusBadRequest, reply.Code)
	assert.Equal(t, "Null method\r\n", reply.Body.String())

	reply = postTransportRegressionRequest(t, httpServer, `{"method":"batch","params":[{"method\u0000tail":"inspect",`+fields+`}]}`)
	require.Equal(t, http.StatusOK, reply.Code)
	result = batchRegressionResult(t, reply)
	assert.Equal(t, "1.0", result["number"])
	assert.Equal(t, "hi", result["value"])

	wsReply := wsRawRoundTrip(t, ws, `{"command":"inspect",`+fields+`}`)
	result = decodeEnvelope(t, wsReply)
	assert.Equal(t, "1.0", result["number"])
	assert.Equal(t, "hi", result["value"])

	// The reader reports the duplicate with the decoded member name
	// (json_reader.cpp:446) after the parse prefix (ServerHandler.cpp:673-683).
	for _, duplicate := range []struct{ request, name string }{
		{`"rows":[],"rows\u0000tail":[]`, "rows\x00tail"},
		{`"rows":[],"rows":[]`, "rows"},
	} {
		reply := postTransportRegressionRequest(t, httpServer, `{"method":"inspect","params":[{`+duplicate.request+`}]}`)
		assert.Equal(t, http.StatusBadRequest, reply.Code)
		assert.Equal(t, unableToParseRequest+"* Line 1, Column 42\n  Key '"+duplicate.name+"' appears twice.\n\r\n", reply.Body.String())
		// jsonInvalid echoes the request bytes as sent (ServerHandler.cpp:368-372).
		request := `{"command":"inspect",` + duplicate.request + `}`
		want, err := json.Marshal(map[string]string{"error": "jsonInvalid", "type": "error", "value": request})
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(wsRawRoundTrip(t, ws, request)))
	}
}

func TestRPCConversionExceptionCharge(t *testing.T) {
	server := newHardeningServer(t, time.Second, "convert", &stubHandler{
		handle: func(*types.RpcContext, json.RawMessage) (any, *rpcerrors.RpcError) {
			return nil, rpcerrors.RpcErrorHandlerException()
		},
	})
	server.resourceManager = resource.NewManager(nil, nil)
	response := postTransportRegressionRequest(t, server, `{"method":"convert"}`)
	assert.Equal(t, "internal", decodeEnvelope(t, response.Body.Bytes())["error"])
	assert.Equal(t, uint32(resource.FeeExceptionRPC().Cost()/resource.DecayWindowSeconds), transportRegressionLocalBalance(t, server.resourceManager))
}

func TestHTTPJSONIntegerBoundsAndCanonicalization(t *testing.T) {
	server := newHardeningServer(t, time.Second, "ping", &stubHandler{})
	for _, rawID := range []string{`4294967296`, `-2147483649`} {
		t.Run("reject "+rawID, func(t *testing.T) {
			body := `{"method":"ping","params":[{"id":` + rawID + `}]}`

			recorder := postTransportRegressionRequest(t, server, body)

			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.Contains(t, recorder.Body.String(), unableToParseRequest)
			assert.Contains(t, recorder.Body.String(), rawID)
		})
	}

	valid := []struct {
		rawID string
		want  string
	}{
		{rawID: `4294967295`, want: "{\"id\":4294967295,\"result\":{\"ok\":true,\"status\":\"success\"}}\n\r\n"},
		{rawID: `-2147483648`, want: "{\"id\":-2147483648,\"result\":{\"ok\":true,\"status\":\"success\"}}\n\r\n"},
		{rawID: `1e0`, want: "{\"id\":1,\"result\":{\"ok\":true,\"status\":\"success\"}}\n\r\n"},
		{rawID: `1e20`, want: "{\"id\":1e+20,\"result\":{\"ok\":true,\"status\":\"success\"}}\n\r\n"},
	}
	for _, test := range valid {
		t.Run("accept "+test.rawID, func(t *testing.T) {
			body := `{"method":"ping","params":[{"id":` + test.rawID + `}]}`

			recorder := postTransportRegressionRequest(t, server, body)

			assert.Equal(t, http.StatusOK, recorder.Code)
			assert.Equal(t, test.want, recorder.Body.String())
		})
	}
}

func TestHTTPParseBoundaryUsesFixedResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{not json`},
		{name: "empty object", body: `{}`},
		{name: "duplicate member", body: `{"method":"sign","params":[{"tx_json":{"Fee":"10","Fee":"20"}}]}`},
		{name: "duplicate after NUL", body: `{"method":"sign","params":[{"tx_json":{"Fee\u0000one":"10","Fee\u0000two":"20"}}]}`},
		{name: "invalid escape before literal NUL", body: `{"method":"ping\` + "\x00" + `"}`},
		{name: "null", body: `null`},
		{name: "boolean", body: `true`},
		{name: "number", body: `7`},
		{name: "string", body: `"request"`},
		{name: "array", body: `[{"method":"ping"}]`},
		{name: "integer below range", body: `{"method":"ping","params":[{"id":-2147483649}]}`},
		{name: "integer above range", body: `{"method":"ping","params":[{"id":4294967296}]}`},
		{name: "real out of range", body: `{"method":"ping","params":[{"id":1e999}]}`},
		{name: "too deeply nested", body: nestedJSONObject(26)},
		{name: "oversized", body: strings.Repeat(" ", maxRequestBytes+1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTransportRegressionServer(t)
			seedTransportRegressionLoad(server.resourceManager, resource.DropThreshold)

			recorder := postTransportRegressionRequest(t, server, test.body)

			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.Equal(t, jsonContentType, recorder.Header().Get("Content-Type"))
			switch test.name {
			case "null", "array", "oversized":
				assert.Equal(t, unableToParseRequest+"\r\n", recorder.Body.String())
			default:
				assert.Contains(t, recorder.Body.String(), unableToParseRequest)
			}
			assert.Greater(t, transportRegressionLocalBalance(t, server.resourceManager), uint32(0))
		})
	}
}

func TestRPCMemberNamesAtNUL(t *testing.T) {
	server := newHardeningServer(t, time.Second, "ping", &stubHandler{})
	response := postTransportRegressionRequest(t, server, `{"method\u0000tail":"ping","params":[{"id\u0000tail":1e0,"id\\u0000tail":2}]}`)
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"id":1,"result":{"ok":true,"status":"success"}}`, response.Body.String())
	response = postTransportRegressionRequest(t, server, "{\"method\x00tail\":\"ping\"}")
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"result":{"ok":true,"status":"success"}}`, response.Body.String())

	ws := callManifestWebSocket(t, nil, `{"command":"manifest","public_key\u0000tail":"invalid"}`)
	assert.Equal(t, "invalid", ws["requested"])
}

func TestRPCMethodNamesAtNUL(t *testing.T) {
	server := newHardeningServer(t, time.Second, "ping", &stubHandler{})
	response := postTransportRegressionRequest(t, server, "{\"method\":\"ping\x00tail\"}")
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"result":{"ok":true,"status":"success"}}`, response.Body.String())

	response = postTransportRegressionRequest(t, server, `{"method":"batch\u0000tail","params":[{"method":"ping\u0000suffix"}]}`)
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `[{"result":{"ok":true,"status":"success"}}]`, response.Body.String())

	response = postTransportRegressionRequest(t, server, `{"Method\u0000tail":"ping"}`)
	require.Equal(t, http.StatusBadRequest, response.Code)
	assert.Equal(t, "Null method\r\n", response.Body.String())

	ws := callManifestWebSocket(t, nil, `{"command":"manifest\u0000one","method":"manifest\u0000two","public_key":"invalid"}`)
	assert.Equal(t, "invalid", ws["requested"])
}

func TestHTTPTrailingRawNULUsesCompletedRequest(t *testing.T) {
	received := make(chan json.RawMessage, 3)
	server := newHardeningServer(t, time.Second, "capture", &stubHandler{
		handle: func(_ *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
			received <- append(json.RawMessage(nil), params...)
			return map[string]any{"ok": true}, nil
		},
	})

	tests := []struct {
		name       string
		request    string
		wantParams string
	}{
		{
			name:       "bare NUL",
			request:    `{"method":"capture","params":[{"value":"kept"}]}` + "\x00",
			wantParams: `{"value":"kept"}`,
		},
		{
			name:       "bytes after NUL",
			request:    `{"method":"capture","params":[{"value":"kept"}]}` + "\x00ignored",
			wantParams: `{"value":"kept"}`,
		},
		{
			name:       "quoted NUL before sentinel",
			request:    `{"method":"capture","params":[{"value":"keep` + "\x00" + `tail"}]}` + "\x00ignored",
			wantParams: `{"value":"keep"}`,
		},
		{
			// The reader stops after the root value (json_reader.cpp:96-115).
			name:       "bytes after the root value",
			request:    `{"method":"capture","params":[{"value":"kept"}]}trailing` + "\x00",
			wantParams: `{"value":"kept"}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := postTransportRegressionRequest(t, server, test.request)
			require.Equal(t, http.StatusOK, response.Code)
			require.JSONEq(t, `{"result":{"ok":true,"status":"success"}}`, response.Body.String())
			select {
			case params := <-received:
				assert.JSONEq(t, test.wantParams, string(params))
			case <-time.After(time.Second):
				t.Fatal("capture handler was not called")
			}
		})
	}

	response := postTransportRegressionRequest(t, server, `{"method":"capture","params":[{"value":"kept"`+"\x00"+`}]}`)
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Equal(t, unableToParseRequest+"* Line 1, Column 46\n  Missing ',' or '}' in object declaration\n\r\n", response.Body.String())
}

func nestedJSONObject(containers int) string {
	return strings.Repeat(`{"a":`, containers) + `0` + strings.Repeat(`}`, containers)
}

func TestBatchFallsBackToTopLevelAPIVersion(t *testing.T) {
	server := newBatchServer(t)
	body := `{"method":"batch","params":[
		{"method":"ping","api_version":2,"params":[{}]},
		{"method":"ping","api_version":2,"params":[{"api_version":1}]}
	]}`

	recorder := postTransportRegressionRequest(t, server, body)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var replies []map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &replies))
	require.Len(t, replies, 2)
	for i, reply := range replies {
		result, ok := reply["result"].(map[string]any)
		require.True(t, ok, "reply %d has no result: %v", i, reply)
		assert.Equal(t, float64(types.ApiVersion2), result["api_version"])
	}
}
