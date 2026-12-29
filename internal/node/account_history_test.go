package node

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func newAccountHistoryRuntime(t *testing.T, tables bool) *nodeRuntime {
	t.Helper()
	cfg := service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()}
	if tables {
		db, err := sqlite.NewRepositoryManager(t.Context(), t.TempDir(), sqlite.Settings{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		cfg.RelationalDB = db
	}
	svc, err := service.New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	ad := adapter.NewLedgerServiceAdapter(svc)
	app := &config.Config{BetaRPCAPI: 1}
	rt := &nodeRuntime{
		ctx: t.Context(), appConfig: app, standalone: true,
		ledger: svc, ledgerAdapter: ad, services: newRPCServiceGraphBuilder(ad, app),
		serverLog: xrpllog.Discard(), shutdownCh: make(chan struct{}, 1), shutdowner: types.ShutdownFunc(func() {}),
	}
	require.NoError(t, rt.bindRPC())
	t.Cleanup(rt.resourceManager.Stop)
	t.Cleanup(func() { require.NoError(t, rt.wsServer.Close(context.Background())) })
	require.NoError(t, rt.bindStreams())
	return rt
}

func TestAccountHistoryRegistration(t *testing.T) {
	_, local, err := net.ParseCIDR("127.0.0.1/32")
	require.NoError(t, err)
	for _, tables := range []bool{false, true} {
		rt := newAccountHistoryRuntime(t, tables)
		for _, admin := range []bool{false, true} {
			port := &rpc.PortContext{}
			if admin {
				port.AdminNets = []net.IPNet{*local}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rt.wsServer.ServeHTTP(w, r.WithContext(rpc.WithPortContext(r.Context(), port)))
			}))
			t.Cleanup(server.Close)
			for _, version := range []int{0, 1, 2, 3} {
				client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = client.Close() })
				require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
				account := jtx.NewAccount("history-subscriber").Address
				for _, tc := range []struct {
					account any
					code    int
				}{{nil, 31}, {12, 31}, {"bad", 31}, {account, 0}, {account, 31}} {
					request := map[string]any{"command": "subscribe", "account_history_tx_stream": map[string]any{"account": tc.account}}
					if version != 0 {
						request["api_version"] = version
					}
					require.NoError(t, client.WriteJSON(request))
					var reply map[string]any
					require.NoError(t, client.ReadJSON(&reply))
					switch {
					case !admin:
						require.Equal(t, float64(6), reply["error_code"])
					case !tables:
						require.Equal(t, float64(12), reply["error_code"])
					case tc.code != 0:
						require.Equal(t, float64(tc.code), reply["error_code"])
					default:
						require.Equal(t, map[string]any{"warning": "account_history_tx_stream is an experimental feature and likely to be removed in the future"}, reply["result"])
					}
				}
			}
		}
	}
}

func TestAccountHistoryReplayAndLive(t *testing.T) {
	rt := newAccountHistoryRuntime(t, true)
	history := rt.serviceGraph.AccountHistorySubscriptions()
	require.NotNil(t, history)
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master, alice := jtx.MasterAccount(), jtx.NewAccount("history-payee")
	seq := uint32(0)
	closePayments := func(count int) {
		t.Helper()
		for range count {
			seq++
			txn := payment.Pay(master, alice, 10_000_000).Sequence(seq).Build()
			env.SignWith(txn, master)
			fields, err := txn.Flatten()
			require.NoError(t, err)
			blob, err := binarycodec.EncodeBytes(fields)
			require.NoError(t, err)
			result, err := rt.ledger.SubmitTransaction(txn, blob, false)
			require.NoError(t, err)
			require.True(t, result.Applied, "%d: %s", seq, result.Result)
		}
		_, err := rt.ledger.AcceptLedger(t.Context())
		require.NoError(t, err)
		rt.ledger.FlushPersists()
	}
	open := func(id string) *subscription.Connection {
		conn := subscription.NewConnectionWithContext(t.Context(), id, make(chan []byte, 256))
		conn.SetAPIVersion(2)
		t.Cleanup(conn.Cancel)
		return conn
	}
	read := func(conn *subscription.Connection) map[string]any {
		t.Helper()
		select {
		case raw := <-conn.Outbound():
			var msg map[string]any
			require.NoError(t, json.Unmarshal(raw, &msg))
			return msg
		case <-time.After(5 * time.Second):
			t.Fatal("missing transaction on " + conn.ID())
		}
		return nil
	}
	check := func(conn *subscription.Connection, idx int, first, boundary bool, ordinary map[string]any) {
		t.Helper()
		msg := read(conn)
		require.Equal(t, float64(idx), msg["account_history_tx_index"], "%v", msg)
		require.Equal(t, first, msg["account_history_tx_first"] == true)
		require.Equal(t, boundary, msg["account_history_boundary"] == true)
		delete(msg, "account_history_tx_index")
		delete(msg, "account_history_tx_first")
		delete(msg, "account_history_boundary")
		require.Equal(t, ordinary, msg)
	}
	account := open("ordinary")
	manager := rt.wsServer.SubscriptionManager()
	reg, ok := manager.Attach(account)
	require.True(t, ok)
	defer manager.Detach(reg)
	require.Nil(t, manager.HandleSubscribe(reg, types.SubscriptionRequest{ApiVersion: 2, Accounts: []string{alice.Address}}, true))
	before := open("before-funding")
	history.Subscribe(before, alice.Address)
	genesisConn := open("genesis")
	history.Subscribe(genesisConn, master.Address)
	history.Unsubscribe(before, alice.Address, true)
	closePayments(2)
	ordinary := make([]map[string]any, 0, 203)
	ordinary = append(ordinary, read(account), read(account))
	check(before, 0, true, false, ordinary[0])
	check(before, 1, false, true, ordinary[1])
	check(genesisConn, 0, true, false, ordinary[0])
	check(genesisConn, 1, false, true, ordinary[1])
	history.RemoveConnection(genesisConn)
	history.Subscribe(genesisConn, master.Address)
	check(genesisConn, -1, false, false, ordinary[1])
	check(genesisConn, -2, true, true, ordinary[0])
	history.RemoveConnection(genesisConn)
	history.Unsubscribe(before, alice.Address, false)
	require.False(t, history.HasSubscriptions(before))
	closePayments(201)
	for range 201 {
		ordinary = append(ordinary, read(account))
	}
	require.Empty(t, before.Outbound())
	replay := open("replay")
	history.Subscribe(replay, alice.Address)
	history.Subscribe(before, alice.Address)
	for i := 1; i <= 203; i++ {
		check(replay, -i, i == 203, i == 200 || i == 201 || i == 203, ordinary[len(ordinary)-i])
		check(before, -i, i == 203, i == 200 || i == 201 || i == 203, ordinary[len(ordinary)-i])
	}
	for i := 0; i < 10; i += 5 {
		if i == 5 {
			history.Unsubscribe(replay, alice.Address, true)
		}
		closePayments(5)
		for j := 0; j < 5; j++ {
			msg := read(account)
			check(replay, i+j, false, j == 4, msg)
			check(before, i+j, false, j == 4, msg)
		}
	}
	history.RemoveConnection(replay)
	require.False(t, history.HasSubscriptions(replay))
	closePayments(1)
	check(before, 10, false, true, read(account))
	require.Empty(t, replay.Outbound())
}
