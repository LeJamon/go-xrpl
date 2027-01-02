package node

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ledgercleaner "github.com/LeJamon/go-xrpl/internal/ledger/cleaner"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	ledgerservice "github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
)

func TestLedgerCleanerProductionBoundaryRepairsDurableTransactionRoot(t *testing.T) {
	ctx := t.Context()
	store := memorydb.New()
	db, err := nodestore.NewKVDatabase(store, nodestore.DatabaseConfig{
		PositiveCache: nodestore.CacheConfig{
			Enabled:    true,
			MaxEntries: 2000,
			TTL:        time.Hour,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	family := backend.New(db)
	repositories, err := sqlitedb.NewRepositoryManager(ctx, t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repositories.Close()) })

	svc, err := ledgerservice.New(ledgerservice.Config{
		Standalone:   true,
		NodeStore:    db,
		SHAMapFamily: family,
		RelationalDB: repositories,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	env := jtx.NewTestEnv(t)
	for env.LedgerSeq() <= svc.GetValidatedLedger().Sequence() {
		env.Close()
	}
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	env.Fund(alice, bob)
	env.Close()
	closed := env.LastClosedLedger()
	require.NotNil(t, closed)
	hdr := closed.Header()
	require.NotZero(t, hdr.AccountHash)
	require.NotZero(t, hdr.TxHash)
	var transactionHash [32]byte
	require.NoError(t, closed.ForEachTransaction(func(hash [32]byte, _ []byte) bool {
		transactionHash = hash
		return false
	}))
	require.NotZero(t, transactionHash)

	require.NoError(t, svc.SwitchToPreferredLedger(closed))
	svc.SetValidatedLedger(hdr.LedgerIndex, hdr.Hash)
	require.Equal(t, hdr.Hash, svc.GetValidatedLedger().Hash())
	svc.FlushPersists()
	transaction, _, err := repositories.Transaction().GetTransaction(
		ctx, relationaldb.Hash(transactionHash), nil,
	)
	require.NoError(t, err)
	require.NotNil(t, transaction)
	accountOptions := relationaldb.AccountTxPageOptions{
		Account:   relationaldb.AccountID(alice.ID),
		MinLedger: relationaldb.LedgerIndex(hdr.LedgerIndex),
		MaxLedger: relationaldb.LedgerIndex(hdr.LedgerIndex),
		Limit:     20,
	}
	accountTransactions, err := repositories.AccountTransaction().GetNewestAccountTxsPage(ctx, accountOptions)
	require.NoError(t, err)
	require.NotEmpty(t, accountTransactions.Transactions)
	require.NoError(t, repositories.Transaction().DeleteTransactionsByLedgerSeq(
		ctx, relationaldb.LedgerIndex(hdr.LedgerIndex),
	))
	transaction, _, err = repositories.Transaction().GetTransaction(
		ctx, relationaldb.Hash(transactionHash), nil,
	)
	require.NoError(t, err)
	require.Nil(t, transaction)
	accountTransactions, err = repositories.AccountTransaction().GetNewestAccountTxsPage(ctx, accountOptions)
	require.NoError(t, err)
	require.Empty(t, accountTransactions.Transactions)

	stateData, err := family.FetchDurable(ctx, hdr.AccountHash)
	require.NoError(t, err)
	require.NotEmpty(t, stateData)
	txData, err := family.FetchDurable(ctx, hdr.TxHash)
	require.NoError(t, err)
	require.NotEmpty(t, txData)
	cachedTxData, err := family.Fetch(ctx, hdr.TxHash)
	require.NoError(t, err)
	require.Equal(t, txData, cachedTxData)

	source := &ledgerCleanerSource{svc: svc, family: family}
	stored, ok, err := source.Ledger(ctx, hdr.LedgerIndex)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, hdr.AccountHash, stored.StateRoot)
	require.Equal(t, hdr.TxHash, stored.TxRoot)
	require.Same(t, family, source.Family())

	encodedTxRoot, err := store.Get(hdr.TxHash[:])
	require.NoError(t, err)
	batch, err := store.NewBatch()
	require.NoError(t, err)
	require.NoError(t, batch.Delete(hdr.TxHash[:]))
	require.NoError(t, batch.Write())
	require.NoError(t, batch.Close())
	cachedTxData, err = family.Fetch(ctx, hdr.TxHash)
	require.NoError(t, err)
	require.Equal(t, txData, cachedTxData)
	durableTxData, err := family.FetchDurable(ctx, hdr.TxHash)
	require.NoError(t, err)
	require.Empty(t, durableTxData)

	reacquired := make(chan uint32, 1)
	var restoreOnce sync.Once
	source.SetReacquire(func(ctx context.Context, hash [32]byte, seq uint32) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		require.Equal(t, hdr.Hash, hash)
		var restoreErr error
		restoreOnce.Do(func() {
			restoreErr = store.Put(hdr.TxHash[:], encodedTxRoot)
			if restoreErr == nil {
				reacquired <- seq
			}
		})
		return restoreErr
	})

	cleaner := ledgercleaner.New(source, nil)
	cleaner.Start()
	t.Cleanup(cleaner.Stop)
	var configurations atomic.Int32
	services := types.NewTestServiceGraph(&types.ServiceContainer{
		LedgerCleanerConfigure: func(p types.LedgerCleanerParams) types.LedgerCleanerStatus {
			configurations.Add(1)
			return toCleanerStatus(cleaner.Clean(ledgercleaner.Params{
				Ledger:     p.Ledger,
				MinLedger:  p.MinLedger,
				MaxLedger:  p.MaxLedger,
				Full:       p.Full,
				CheckNodes: p.CheckNodes,
				FixTxns:    p.FixTxns,
				Stop:       p.Stop,
			}))
		},
	})
	rpcCtx := &types.RpcContext{
		Context:    ctx,
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}
	method := &handlers.LedgerCleanerMethod{}
	params, err := json.Marshal(map[string]any{"ledger": hdr.LedgerIndex, "full": true})
	require.NoError(t, err)
	result, rpcErr := method.Handle(rpcCtx, params)
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{"message": "Cleaner configured"}, result)

	select {
	case seq := <-reacquired:
		require.Equal(t, hdr.LedgerIndex, seq)
	case <-time.After(progressTimeout):
		t.Fatal("cleaner did not request transaction-tree reacquisition")
	}

	deadline := time.Now().Add(progressTimeout)
	for time.Now().Before(deadline) {
		status := cleaner.Status()
		if status.State == "idle" && status.LedgersChecked == 1 {
			require.Zero(t, status.MinLedger)
			require.Zero(t, status.MaxLedger)
			require.Zero(t, status.Failures)
			require.Positive(t, status.MissingNodes)
			require.Greater(t, status.NodesChecked, uint64(2))
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, "idle", cleaner.Status().State, "status=%+v", cleaner.Status())

	require.Equal(t, int32(1), configurations.Load())
	root, err := family.FetchDurable(ctx, hdr.TxHash)
	require.NoError(t, err)
	require.NotEmpty(t, root)
	transaction, _, err = repositories.Transaction().GetTransaction(
		ctx, relationaldb.Hash(transactionHash), nil,
	)
	require.NoError(t, err)
	require.NotNil(t, transaction)
	accountTransactions, err = repositories.AccountTransaction().GetNewestAccountTxsPage(ctx, accountOptions)
	require.NoError(t, err)
	require.NotEmpty(t, accountTransactions.Transactions)
}

func TestLedgerCleanerRemovesDamagedLedgerFromCompleteLedgers(t *testing.T) {
	ctx := t.Context()
	store := memorydb.New()
	db, err := nodestore.NewKVDatabase(store, nodestore.DatabaseConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	family := backend.New(db)
	svc, err := ledgerservice.New(ledgerservice.Config{
		Standalone:      true,
		GenesisConfig:   genesis.DefaultConfig(),
		NodeStore:       db,
		SHAMapFamily:    family,
		LedgerCacheSize: 2,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	const damaged = 5
	var root [32]byte
	for svc.GetValidatedLedgerIndex() < 8 {
		_, err := svc.AcceptLedger(ctx)
		require.NoError(t, err)
		svc.FlushPersists()
		if tip := svc.GetValidatedLedger(); tip.Sequence() == damaged {
			root = tip.Header().AccountHash
		}
	}
	require.Equal(t, "2-8", svc.GetServerInfo().CompleteLedgers)
	encodedRoot, err := store.Get(root[:])
	require.NoError(t, err)
	batch, err := store.NewBatch()
	require.NoError(t, err)
	require.NoError(t, batch.Delete(root[:]))
	require.NoError(t, batch.Write())
	require.NoError(t, batch.Close())

	completeAtRequest := make(chan string, 1)
	source := &ledgerCleanerSource{svc: svc, family: family}
	source.SetReacquire(func(_ context.Context, _ [32]byte, seq uint32) error {
		if seq != damaged {
			return errors.New("unexpected ledger requested")
		}
		completeAtRequest <- svc.GetServerInfo().CompleteLedgers
		return store.Put(root[:], encodedRoot)
	})
	cleaner := ledgercleaner.New(source, nil)
	cleaner.Start()
	t.Cleanup(cleaner.Stop)
	full, first, last := true, uint32(2), uint32(8)
	cleaner.Clean(ledgercleaner.Params{MinLedger: &first, MaxLedger: &last, Full: &full})

	select {
	case complete := <-completeAtRequest:
		require.Equal(t, "2-4,6-8", complete)
	case <-time.After(progressTimeout):
		t.Fatal("cleaner did not request the damaged ledger")
	}
	require.Eventually(t, func() bool { return cleaner.Status().State == "idle" }, progressTimeout, 5*time.Millisecond)
	require.Equal(t, uint64(7), cleaner.Status().LedgersChecked)
	missing, ok := svc.NewestMissingLedger(svc.GetValidatedLedgerIndex())
	require.True(t, ok)
	require.Equal(t, uint32(damaged), missing)
}
