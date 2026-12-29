package rpc

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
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
			lookups := []map[string]any{{"ctid": ctid}, {"transaction": protocol.Hash256Hex(hash)}}
			for _, lookup := range lookups {
				raw, err := json.Marshal(lookup)
				require.NoError(t, err)
				out, rpcErr := (&handlers.TxMethod{}).Handle(ctx, raw)
				require.Nil(t, out)
				require.Equal(t, rpcerrors.RpcErrorTxnNotFound("Transaction not found."), rpcErr)
			}

			index.failSeq.Store(0)
			require.True(t, svc.RequeueResidentLedger(seq, svc.GetValidatedLedger().Hash()))
			svc.FlushPersists()
			for _, lookup := range lookups {
				out := handleSuccess(t, &handlers.TxMethod{}, ctx, lookup).(map[string]any)
				require.Equal(t, protocol.Hash256Hex(hash), out["hash"])
				require.Equal(t, true, out["validated"])
			}
		})
	}
}

func TestAccountTxAfterLastMajorityEviction(t *testing.T) {
	t.Run("SQL only", func(t *testing.T) { testAccountTxAfterLastMajorityEviction(t, false) })
	t.Run("backed", func(t *testing.T) { testAccountTxAfterLastMajorityEviction(t, true) })
}

func testAccountTxAfterLastMajorityEviction(t *testing.T, backed bool) {
	db, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	cfg := service.Config{
		Standalone: true, GenesisConfig: genesis.DefaultConfig(), RelationalDB: db, LedgerCacheSize: 1,
	}
	if backed {
		nodes, err := nodestore.NewKVDatabase(memorydb.New(), nodestore.DatabaseConfig{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, nodes.Close()) })
		cfg.NodeStore = nodes
		cfg.SHAMapFamily = backend.New(nodes)
	}
	svc, err := service.New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	pay := payment.Pay(master, jtx.NewAccount("indexed-history"), 50_000_000).Sequence(1).Build()
	env.SignWith(pay, master)
	blob, err := tx.SerializeTransaction(pay)
	require.NoError(t, err)
	submitted, err := svc.SubmitTransaction(pay, blob, false)
	require.NoError(t, err)
	require.True(t, submitted.Applied)
	paymentSeq, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	svc.FlushPersists()
	paymentHash := svc.GetValidatedLedger().Hash()

	id := amendment.FeatureFixBatchV1_2
	vote := func(gain bool) {
		t.Helper()
		parent := svc.GetClosedLedger()
		in := amendmentvote.Inputs{UpcomingSeq: parent.Sequence() + 1, TrustedValidations: 1}
		if gain {
			in.Stances = map[[32]byte]amendmentvote.Stance{id: amendmentvote.VoteUp}
			in.Votes = map[[32]byte]int{id: 1}
		} else {
			in.Majority = map[[32]byte]time.Time{id: parent.ParentCloseTime()}
		}
		blobs, err := amendmentvote.DoVoting(in)
		require.NoError(t, err)
		require.Len(t, blobs, 1)
		at := parent.CloseTime().Add(10 * time.Second)
		seq, err := svc.AcceptConsensusResult(t.Context(), parent, blobs, nil, at, true)
		require.NoError(t, err)
		svc.SetValidatedLedgerAt(seq, svc.GetClosedLedger().Hash(), at)
		svc.FlushPersists()
		require.Equal(t, seq, svc.GetValidatedLedgerIndex())
	}
	vote(true)
	vote(false)
	loss := svc.GetValidatedLedger()
	require.True(t, loss.HasResidentOnlyState())
	tip, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	svc.FlushPersists()
	require.Eventually(t, func() bool {
		return svc.GetServerInfo().PublishedLedgerSeq == tip
	}, 5*time.Second, time.Millisecond)
	_, held := svc.GetCachedLedgerByHash(loss.Hash())
	require.False(t, held)
	require.False(t, svc.HasCompleteLedgerHash(loss.Sequence(), loss.Hash()))

	ctx := &types.RpcContext{
		Context: t.Context(), ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(types.NewServiceContainer(rpcadapter.NewLedgerServiceAdapter(svc))),
	}
	out := resultToMapData(t, handleSuccess(t, &handlers.AccountTxMethod{}, ctx, map[string]any{
		"account": master.Address, "binary": true,
	}))
	require.EqualValues(t, 2, out["ledger_index_min"])
	require.EqualValues(t, tip, out["ledger_index_max"])
	rows := out["transactions"].([]any)
	require.Len(t, rows, 1)
	row := rows[0].(map[string]any)
	require.EqualValues(t, paymentSeq, row["ledger_index"])
	require.Equal(t, protocol.UpperHex(blob), row["tx_blob"])

	method := &handlers.AccountTxMethod{}
	want := handleSuccess(t, method, ctx, map[string]any{
		"account": master.Address, "ledger_index_min": loss.Sequence(), "ledger_index_max": loss.Sequence(),
	})
	selectors := []map[string]any{
		{"account": master.Address, "ledger_index": loss.Sequence()},
		{"account": master.Address, "ledger_hash": protocol.Hash256Hex(loss.Hash())},
	}
	evictLoss := func() {
		t.Helper()
		if backed {
			_, err := svc.GetLedgerByHash(paymentHash)
			require.NoError(t, err)
		}
		_, cached := svc.GetCachedLedgerByHash(loss.Hash())
		require.False(t, cached)
	}
	if backed {
		for _, params := range selectors {
			evictLoss()
			require.Equal(t, want, handleSuccess(t, method, ctx, params))
			reopened, err := svc.GetLedgerByHash(loss.Hash())
			require.NoError(t, err)
			require.True(t, reopened.HasResidentOnlyState())
			require.False(t, svc.HasCompleteLedgerHash(loss.Sequence(), loss.Hash()))
		}
	}

	vote(true)
	require.False(t, svc.GetValidatedLedger().HasResidentOnlyState())
	evictLoss()
	requireError := func(params map[string]any, code int) {
		t.Helper()
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		_, rpcErr := method.Handle(ctx, raw)
		require.NotNil(t, rpcErr)
		require.Equal(t, code, rpcErr.Code)
	}
	for _, params := range selectors {
		requireError(params, rpcerrors.RpcLGR_NOT_FOUND)
	}
	advance := func(distance uint32) {
		t.Helper()
		last := loss.Sequence() + distance
		for svc.GetValidatedLedgerIndex() < last {
			_, err := svc.AcceptLedger(t.Context())
			require.NoError(t, err)
		}
		svc.FlushPersists()
		require.Eventually(t, func() bool {
			return svc.GetServerInfo().PublishedLedgerSeq == last
		}, 5*time.Second, time.Millisecond)
	}
	advance(256)
	requireError(selectors[0], rpcerrors.RpcLGR_NOT_FOUND)
	require.EqualValues(t, 2, svc.GetServerInfo().ValidatedRangeMin)
	advance(257)
	requireError(selectors[1], rpcerrors.RpcLGR_NOT_FOUND)
	require.EqualValues(t, 2, svc.GetServerInfo().ValidatedRangeMin)
	requireError(selectors[0], rpcerrors.RpcLGR_NOT_FOUND)
	out = resultToMapData(t, handleSuccess(t, method, ctx, map[string]any{
		"account": master.Address, "binary": true,
	}))
	require.EqualValues(t, loss.Sequence()+257, out["ledger_index_max"])
	if !backed {
		require.EqualValues(t, 2, out["ledger_index_min"])
		require.Len(t, out["transactions"], 1)
		return
	}
	require.EqualValues(t, loss.Sequence()+1, out["ledger_index_min"])
	require.Empty(t, out["transactions"])
	require.Equal(t, "2-4,6-262", svc.GetServerInfo().CompleteLedgers)
	requireError(map[string]any{"account": master.Address, "ledger_index_min": loss.Sequence()}, rpcerrors.RpcLGR_IDX_MALFORMED)
}

func newAccountTxHistory(t *testing.T) (*sqlitedb.RepositoryManager, *accountTxMock) {
	t.Helper()
	db, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc, err := service.New(service.Config{RelationalDB: db})
	require.NoError(t, err)
	adapter := rpcadapter.NewLedgerServiceAdapter(svc)
	mock := newAccountTxMock()
	mock.getAccountTransactionsFn = adapter.GetAccountTransactions
	mock.getAccountTransactionsWithDelegateFn = adapter.GetAccountTransactionsWithDelegate
	return db, mock
}

func TestAccountTxPageLimits(t *testing.T) {
	db, mock := newAccountTxHistory(t)
	mock.serverInfo.ValidatedRangeMax = 512
	master := jtx.MasterAccount()
	delegate := jtx.NewAccount("page-limit-delegate")
	rows := make([]relationaldb.TransactionInfo, mock.serverInfo.ValidatedRangeMax)
	for i := range rows {
		seq := uint32(i + 1)
		rows[i] = relationaldb.TransactionInfo{
			Hash:      relationaldb.Hash{byte(seq >> 8), byte(seq)},
			LedgerSeq: relationaldb.LedgerIndex(seq),
			Status:    "V",
			RawTxn: encodeSyntheticRPCObject(t, map[string]any{
				"TransactionType": "AccountSet", "Account": master.Address,
				"Delegate": delegate.Address, "Sequence": seq,
			}),
			TxnMeta: []byte{1},
		}
	}
	err := db.WithTransaction(t.Context(), func(repos relationaldb.TransactionRepositories) error {
		for _, row := range rows {
			if err := repos.Transaction().SaveTransaction(t.Context(), row); err != nil {
				return err
			}
			if err := repos.AccountTransaction().SaveAccountTransaction(t.Context(), relationaldb.AccountID(master.ID), row); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		role      types.Role
		binary    bool
		delegated bool
		limit     uint32
		echo      uint32
		pageSize  int
	}{
		{"default binary", types.RoleGuest, true, false, 0, 200, 200},
		{"guest JSON", types.RoleGuest, false, false, 300, 300, 200},
		{"guest binary", types.RoleGuest, true, false, 300, 300, 300},
		{"guest clamped", types.RoleGuest, true, false, math.MaxUint32, 400, 400},
		{"admin JSON", types.RoleAdmin, false, false, 300, 300, 300},
		{"identified binary", types.RoleIdentified, true, false, 510, 510, 510},
		{"admin maximum JSON", types.RoleAdmin, false, false, math.MaxUint32, math.MaxUint32, 200},
		{"admin maximum binary", types.RoleAdmin, true, false, math.MaxUint32, math.MaxUint32, 500},
		{"guest delegated", types.RoleGuest, false, true, 300, 300, 200},
		{"admin delegated", types.RoleAdmin, false, true, 300, 300, 300},
		{"admin delegated large limit", types.RoleAdmin, true, true, math.MaxUint32 - 1, math.MaxUint32 - 1, len(rows)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &types.RpcContext{
				Context: t.Context(), Role: tc.role, ApiVersion: types.ApiVersion2,
				Services: newTestServicesAccountTx(mock),
			}
			params := map[string]any{"account": master.Address, "binary": tc.binary, "forward": true}
			if tc.limit != 0 {
				params["limit"] = tc.limit
			}
			marker := map[string]any{"ledger": float64(tc.pageSize + 1), "seq": float64(0)}
			if tc.delegated {
				params["delegate"] = map[string]string{"delegate_filter": "actor"}
				marker["delegate"] = true
				marker["ledger"] = float64(tc.pageSize)
			}
			page := func() map[string]any {
				t.Helper()
				out := resultToMapData(t, handleSuccess(t, &handlers.AccountTxMethod{}, ctx, params))
				require.EqualValues(t, tc.echo, out["limit"])
				return out
			}
			first := page()
			require.Len(t, first["transactions"], tc.pageSize)
			if tc.pageSize == len(rows) {
				require.NotContains(t, first, "marker")
				return
			}
			require.Equal(t, marker, first["marker"])
			params["marker"] = first["marker"]
			next := page()["transactions"].([]any)
			require.NotEmpty(t, next)
			require.EqualValues(t, tc.pageSize+1, next[0].(map[string]any)["ledger_index"])
		})
	}

	t.Run("filtered rows advance the scan", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context: t.Context(), Role: types.RoleGuest, ApiVersion: types.ApiVersion2,
			Services: newTestServicesAccountTx(mock),
		}
		params := map[string]any{
			"account": master.Address, "limit": 300,
			"delegate": map[string]string{"delegate_filter": "authorizer"},
		}
		for _, ledger := range []uint32{312, 112} {
			out := handleSuccess(t, &handlers.AccountTxMethod{}, ctx, params).(map[string]any)
			require.Equal(t, uint32(300), out["limit"])
			require.Empty(t, out["transactions"])
			require.Equal(t, map[string]any{"ledger": ledger, "seq": uint32(0), "delegate": true}, out["marker"])
			params["marker"] = out["marker"]
		}
	})
}

func TestAccountTxMarkerWithPendingRange(t *testing.T) {
	db, mock := newAccountTxHistory(t)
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

	t.Run("forward marker at last ledger", func(t *testing.T) {
		const last = uint32(math.MaxUint32)
		row := relationaldb.TransactionInfo{
			Hash: relationaldb.Hash{5}, LedgerSeq: relationaldb.LedgerIndex(last), Status: "V",
			RawTxn: []byte{1}, TxnMeta: []byte{1},
		}
		require.NoError(t, db.Transaction().SaveTransaction(t.Context(), row))
		require.NoError(t, db.AccountTransaction().SaveAccountTransaction(t.Context(), actor, row))
		mock.serverInfo.ValidatedRangeMin, mock.serverInfo.ValidatedRangeMax = 509, last
		marker := map[string]any{"ledger": last, "seq": uint32(0)}
		params := map[string]any{
			"account": master.Address, "binary": true, "forward": true, "marker": marker, "limit": 1,
		}
		page := func() map[string]any {
			t.Helper()
			return handleSuccess(t, &handlers.AccountTxMethod{}, ctx, params).(map[string]any)
		}
		// The wrapped range consumes four rows before the cursor is reached.
		out := page()
		require.Empty(t, out["transactions"])
		require.NotContains(t, out, "marker")
		params["limit"] = 4
		require.Len(t, page()["transactions"], 1)
		params["delegate"] = map[string]string{"delegate_filter": "actor"}
		marker["delegate"] = true
		out = page()
		require.Empty(t, out["transactions"])
		require.Equal(t, marker, out["marker"])
	})
}
