package rpc

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

func TestAccountTxStandalonePublication(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode service.StartupMode
	}{
		{"normal", service.StartupNormal},
		{"fresh", service.StartupFresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			index := &failingLedgerIndex{RepositoryManager: db}
			svc, err := service.New(service.Config{
				Standalone:    true,
				Startup:       service.StartupConfig{Mode: tc.mode},
				GenesisConfig: genesis.DefaultConfig(),
				RelationalDB:  index,
			})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			ctx := &types.RpcContext{
				Context: t.Context(), ApiVersion: types.ApiVersion2,
				Services: types.NewTestServiceGraph(types.NewServiceContainer(rpcadapter.NewLedgerServiceAdapter(svc))),
			}
			master := jtx.MasterAccount()
			params := map[string]any{"account": master.Address}
			checkRange := func(last uint32) {
				t.Helper()
				out := handleSuccess(t, &handlers.AccountTxMethod{}, ctx, params).(map[string]any)
				require.Equal(t, uint32(2), out["ledger_index_min"])
				require.Equal(t, last, out["ledger_index_max"])
				require.Empty(t, out["transactions"])
			}
			checkRange(2)

			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			pay := payment.Pay(master, jtx.NewAccount("failed-index"), 50_000_000).Sequence(1).Build()
			env.SignWith(pay, master)
			blob, err := tx.SerializeTransaction(pay)
			require.NoError(t, err)
			hash, err := tx.ComputeTransactionHash(pay)
			require.NoError(t, err)
			submitted, err := svc.SubmitTransaction(pay, blob, false)
			require.NoError(t, err)
			require.True(t, submitted.Applied)

			published := make(chan uint32, 1)
			svc.SetEventSink(service.EventSinkFunc(func(event *service.LedgerAcceptedEvent) error {
				published <- event.Ledger.Sequence()
				return nil
			}))
			index.failSeq.Store(3)
			t.Cleanup(func() { index.failSeq.Store(0) })
			seq, err := svc.AcceptLedger(t.Context())
			require.NoError(t, err)
			select {
			case got := <-published:
				require.Equal(t, seq, got)
			case <-time.After(5 * time.Second):
				t.Fatal("ledger publication did not complete")
			}
			require.Equal(t, "2", svc.GetServerInfo().CompleteLedgers)
			params["ledger_index_max"] = seq
			checkRange(seq)
			ctid, ok := handlers.EncodeCTID(seq, 0, 0)
			require.True(t, ok)
			out := handleSuccess(t, &handlers.TxMethod{}, ctx, map[string]any{"ctid": ctid}).(map[string]any)
			require.Equal(t, protocol.Hash256Hex(hash), out["hash"])
		})
	}
}

func TestAccountTxMarkerWithPendingRange(t *testing.T) {
	db, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc, err := service.New(service.Config{RelationalDB: db})
	require.NoError(t, err)
	adapter := rpcadapter.NewLedgerServiceAdapter(svc)
	mock := newAccountTxMock()
	mock.getAccountTransactionsFn = adapter.GetAccountTransactions
	mock.getAccountTransactionsWithDelegateFn = adapter.GetAccountTransactionsWithDelegate
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion2,
		Services: newTestServicesAccountTx(mock),
	}
	master := jtx.MasterAccount()
	actor := relationaldb.AccountID(master.ID)
	delegate := jtx.NewAccount("pending-range-delegate")
	for i, seq := range []relationaldb.LedgerIndex{509, 510, 510, 511} {
		row := relationaldb.TransactionInfo{
			Hash: relationaldb.Hash{byte(i + 1)}, LedgerSeq: seq, Status: "V",
			RawTxn: encodeSyntheticRPCObject(t, map[string]any{
				"TransactionType": "AccountSet", "Account": master.Address,
				"Delegate": delegate.Address, "Sequence": uint32(i + 1),
			}),
			TxnMeta: []byte{1},
		}
		if i == 2 {
			row.TxnSeq = 1
		}
		require.NoError(t, db.Transaction().SaveTransaction(t.Context(), row))
		require.NoError(t, db.AccountTransaction().SaveAccountTransaction(t.Context(), actor, row))
	}
	mock.serverInfo.ValidatedRangeMin, mock.serverInfo.ValidatedRangeMax = 509, 511
	first := handleSuccess(t, &handlers.AccountTxMethod{}, ctx, map[string]any{
		"account": master.Address, "binary": true, "limit": 2,
	}).(map[string]any)
	require.Equal(t, map[string]any{"ledger": uint32(510), "seq": uint32(0)}, first["marker"])
	mock.serverInfo.ValidatedRangeMin, mock.serverInfo.ValidatedRangeMax = 0, 0
	for _, tc := range []struct {
		name     string
		forward  bool
		delegate bool
		want     []int
	}{
		{"descending", false, false, []int{510, 509}},
		{"ascending", true, false, []int{510, 510}},
		{"delegated descending", false, true, []int{509}},
		{"delegated ascending", true, true, []int{510}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := map[string]any{"ledger": 510, "seq": 0}
			params := map[string]any{
				"account": master.Address, "binary": true, "forward": tc.forward, "marker": marker,
			}
			if tc.delegate {
				marker["delegate"] = true
				params["delegate"] = map[string]string{"delegate_filter": "actor"}
			}
			page := func() map[string]any {
				t.Helper()
				return resultToMapData(t, handleSuccess(t, &handlers.AccountTxMethod{}, ctx, params))
			}
			out := page()
			require.EqualValues(t, 0, out["ledger_index_min"])
			require.EqualValues(t, 0, out["ledger_index_max"])
			rows := out["transactions"].([]any)
			require.Len(t, rows, len(tc.want))
			for i, seq := range tc.want {
				require.EqualValues(t, seq, rows[i].(map[string]any)["ledger_index"])
			}
			marker["seq"] = 9
			require.Empty(t, page()["transactions"])
			delete(params, "marker")
			require.Empty(t, page()["transactions"])
		})
	}
}
