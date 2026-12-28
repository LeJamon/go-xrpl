package rpc

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

type observedListener struct {
	net.Listener
	accepted chan *observedConn
}

func (l *observedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	observed := &observedConn{Conn: conn, writing: make(chan struct{}, 1), release: make(chan struct{})}
	l.accepted <- observed
	return observed, nil
}

type observedConn struct {
	net.Conn
	stalled atomic.Bool
	writing chan struct{}
	release chan struct{}
}

func (c *observedConn) Write(data []byte) (int, error) {
	if c.stalled.Load() {
		select {
		case c.writing <- struct{}{}:
		default:
		}
		<-c.release
	}
	return c.Conn.Write(data)
}

func (c *observedConn) Close() error {
	if c.stalled.Load() {
		<-c.release
	}
	return c.Conn.Close()
}

func dialObservedWebSocket(t *testing.T, options WebSocketServerOptions) (*WebSocketServer, *observedConn, *websocketConnection) {
	t.Helper()
	ws := NewWebSocketServer(options)
	server := httptest.NewUnstartedServer(PortMiddleware(&PortContext{SendQueue: 1}, http.HandlerFunc(ws.ServeHTTP)))
	listener := &observedListener{Listener: server.Listener, accepted: make(chan *observedConn, 1)}
	server.Listener = listener
	server.Start()
	t.Cleanup(func() {
		server.Close()
		_ = ws.Close(context.Background())
	})

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	var connection *websocketConnection
	require.Eventually(t, func() bool {
		ws.connectionsMutex.RLock()
		defer ws.connectionsMutex.RUnlock()
		for _, candidate := range ws.connections {
			connection = candidate
		}
		return connection != nil
	}, 5*time.Second, time.Millisecond)
	return ws, <-listener.accepted, connection
}

func TestSlowWebSocketConsumerDoesNotBlockPublisher(t *testing.T) {
	ws, conn, connection := dialObservedWebSocket(t, WebSocketServerOptions{Timeout: time.Second})
	manager := ws.subscriptionManager
	require.Nil(t, manager.HandleSubscribe(connection.registration, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubLedger},
	}, false))

	conn.stalled.Store(true)
	manager.BroadcastToStream(types.SubLedger, []byte(`{"n":1}`))
	<-conn.writing
	manager.BroadcastToStream(types.SubLedger, []byte(`{"n":2}`))

	published := make(chan struct{})
	go func() {
		defer close(published)
		manager.BroadcastToStream(types.SubLedger, []byte(`{"n":3}`))
	}()
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Error("the publisher waits for the socket of a slow consumer")
	}
	close(conn.release)
	<-published
	require.Equal(t, uint64(1), manager.Metrics().DeliveryDisconnects)
}
