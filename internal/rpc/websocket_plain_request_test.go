package rpc

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const wantStatusPage = "<!DOCTYPE html><html><head><title>Test page for go-xrpl</title></head>" +
	"<body><h1>Test</h1><p>This page shows go-xrpl http(s) connectivity is working.</p></body></html>"

func TestWebSocketPortAnswersPlainRequests(t *testing.T) {
	ws := NewWebSocketServer(WebSocketServerOptions{Timeout: time.Second})
	t.Cleanup(func() { _ = ws.Close(context.Background()) })
	server := httptest.NewServer(ws)
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		contentType, want        string
	}{
		{"status page", http.MethodGet, "/", "", http.StatusOK, "text/html", wantStatusPage},
		{"other path", http.MethodGet, "/health", "", http.StatusForbidden, jsonContentType, "Forbidden\r\n"},
		{"query", http.MethodGet, "/?a=b", "", http.StatusForbidden, jsonContentType, "Forbidden\r\n"},
		{"body", http.MethodGet, "/", "x", http.StatusForbidden, jsonContentType, "Forbidden\r\n"},
		{"post", http.MethodPost, "/", `{"method":"ping"}`, http.StatusForbidden, jsonContentType, "Forbidden\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := http.NewRequest(tc.method, server.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != tc.status || string(body) != tc.want {
				t.Errorf("got %d %q, want %d %q", response.StatusCode, body, tc.status, tc.want)
			}
			if got := response.Header.Get("Content-Type"); got != tc.contentType {
				t.Errorf("Content-Type = %q, want %q", got, tc.contentType)
			}
			if !response.Close {
				t.Error("connection kept open")
			}
		})
	}
}

func TestWebSocketPortStatusPageNeedsThePassword(t *testing.T) {
	ws := NewWebSocketServer(WebSocketServerOptions{Timeout: time.Second})
	t.Cleanup(func() { _ = ws.Close(context.Background()) })
	port := PortMiddleware(&PortContext{User: "operator", Password: "secret"}, ws)

	for _, tc := range []struct {
		name, password string
		want           int
	}{
		{"without credentials", "", http.StatusUnauthorized},
		{"wrong password", "wrong", http.StatusUnauthorized},
		{"right password", "secret", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.password != "" {
				request.SetBasicAuth("operator", tc.password)
			}
			recorder := httptest.NewRecorder()
			port.ServeHTTP(recorder, request)
			if recorder.Code != tc.want {
				t.Errorf("status = %d, want %d", recorder.Code, tc.want)
			}
			if got := recorder.Body.String() == wantStatusPage; got != (tc.want == http.StatusOK) {
				t.Errorf("status page served = %t, body %q", got, recorder.Body)
			}
		})
	}
}
