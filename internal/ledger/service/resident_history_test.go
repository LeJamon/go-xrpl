package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

func evictedMajorityLoss(t *testing.T, sql relationaldb.RepositoryManager) (*Service, *ledger.Ledger) {
	t.Helper()
	all.RegisterAll()
	db := newTestNodeStore(t, 10_000)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc := newFastLoadCheckpointService(t, db, sql, true)
	svc.config.LedgerCacheSize = 1
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	svc.StopStateBaseRecertification()
	closeAmendmentVote(t, svc, 1, false)
	loss := closeAmendmentVote(t, svc, 0, true)
	closeAmendmentVote(t, svc, 0, false)
	require.True(t, loss.HasResidentOnlyState())
	require.Nil(t, svc.historyComponent.ledgerBySequence(loss.Sequence()))
	require.False(t, svc.HasCompleteLedgerHash(loss.Sequence(), loss.Hash()))
	return svc, loss
}

func TestNodeStoreOnlyResidentHistory(t *testing.T) {
	svc, loss := evictedMajorityLoss(t, nil)
	hash, seq := loss.Hash(), loss.Sequence()
	want, err := loss.Read(keylet.Amendments())
	require.NoError(t, err)
	for _, lookup := range []func() (*ledger.Ledger, error){
		func() (*ledger.Ledger, error) { return svc.GetLedgerByHash(hash) },
		func() (*ledger.Ledger, error) { return svc.GetLedgerBySequence(seq) },
	} {
		discardPersistedLedgerCache(t, svc, hash)
		got, err := lookup()
		require.NoError(t, err)
		require.NotSame(t, loss, got)
		require.Equal(t, hash, got.Hash())
		require.True(t, got.IsValidated())
		data, err := got.Read(keylet.Amendments())
		require.NoError(t, err)
		require.Equal(t, want, data)
		require.False(t, svc.HasCompleteLedgerHash(seq, hash))
	}
	_, err = svc.loadStoredLedgerByHash(t.Context(), hash)
	require.ErrorIs(t, err, shamap.ErrInvalidNodeData)

	discardPersistedLedgerCache(t, svc, hash)
	tip := svc.GetValidatedLedger()
	tip.SetStateMapFamily(nil)
	require.True(t, tip.HasResidentOnlyState())
	_, err = svc.GetLedgerByHash(hash)
	require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
	tip.SetStateMapFamily(svc.shamapFamily)
	require.NotNil(t, tip.ResidentStateRoot(svc.shamapFamily))
	token := svc.trackValidatedPersistence(seq, hash, false)
	_, err = svc.GetLedgerByHash(hash)
	require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
	svc.recordValidatedPersistence(seq, token, false)
	_, err = svc.GetLedgerBySequence(seq)
	require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
}

func TestEvictedHistoryMissRechecksSavedSequence(t *testing.T) {
	const seq = 513
	hash := [32]byte{1}
	db := newTestNodeStore(t, 0)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repos := newTestRepositories(t, t.Context())
	require.NoError(t, repos.Ledger().SaveValidatedLedger(t.Context(), relationaldb.LedgerInfo{
		Sequence: seq, Hash: hash, CloseTimeRes: 10,
		CloseTime: protocol.FromRippleTime(20), ParentCloseTime: protocol.FromRippleTime(10),
	}))
	for _, name := range []string{"cancel", "transient", "pending", "replacement", "repaired"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantErr := svcerr.ErrLedgerNotFound
			store := &fetchErrorDatabase{Database: db}
			if name == "transient" {
				wantErr = errors.New("temporary read failure")
				store.err = wantErr
			}
			var svc *Service
			var token uint64
			wantHash := hash
			read := false
			hook := &ledgerHeaderReadHook{Database: store, afterRead: func() {
				read = true
				switch name {
				case "cancel":
					cancel()
					wantErr = context.Canceled
				case "pending":
					token = svc.trackValidatedPersistence(seq, hash, false)
				case "repaired":
					svc.recordValidatedPersistence(seq, svc.trackValidatedPersistence(seq, hash, false), true)
				case "replacement":
					wantHash = [32]byte{2}
					svc.recordValidatedPersistence(seq, svc.trackValidatedPersistence(seq, wantHash, false), true)
				}
			}}
			var err error
			svc, err = New(Config{NodeStore: hook, SHAMapFamily: backend.New(hook), RelationalDB: repos})
			require.NoError(t, err)
			svc.validatedLedger = makeStubLedger(t, seq+257, [32]byte{3}, [32]byte{4})
			svc.recordValidatedPersistence(seq, svc.trackValidatedPersistence(seq, hash, false), true)
			_, err = svc.GetLedgerBySequenceContext(ctx, seq)
			require.True(t, read, "ledger header lookup did not reach NodeStore: %v", err)
			require.ErrorIs(t, err, wantErr)
			if name == "pending" {
				require.Equal(t, token, svc.completeLedgerTokens[seq])
				svc.recordValidatedPersistence(seq, token, true)
			}
			require.Empty(t, svc.historyLookups)
			require.Equal(t, wantHash, svc.completeLedgerHashes[seq])
			require.True(t, svc.historyOnlyLedgers.contains(seq))
		})
	}
}

func TestEvictedAccountTxDuringStatePersistence(t *testing.T) {
	svc, loss := evictedMajorityLoss(t, newTestRepositories(t, t.Context()))
	parent := svc.GetValidatedLedger()
	at := parent.CloseTime().Add(10 * time.Second)
	child, err := ledger.NewOpen(parent, at)
	require.NoError(t, err)
	require.NoError(t, child.Close(at, 0))
	// Keep the dirty successor as the only source of the live leaf.
	svc.mu.Lock()
	svc.historyComponent.mu.Lock()
	svc.closedLedger = child
	svc.putHistoryLocked(child)
	svc.evictOldHistoryLocked(child.Sequence())
	svc.historyComponent.mu.Unlock()
	svc.mu.Unlock()
	discardPersistedLedgerCache(t, svc, parent.Hash())
	discardPersistedLedgerCache(t, svc, loss.Hash())

	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	persisted := make(chan error, 1)
	go func() {
		persisted <- child.StoreStateDirty(func(entries []shamap.FlushEntry) error {
			close(entered)
			<-release
			return svc.shamapFamily.StoreBatch(t.Context(), entries)
		})
	}()
	select {
	case <-entered:
	case err := <-persisted:
		t.Fatalf("state write finished before entering storage: %v", err)
	case <-time.After(progressTimeout):
		t.Fatal("state write did not reach storage")
	}

	ctx := &types.RpcContext{
		Context: t.Context(), ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(types.NewServiceContainer(rpcadapter.NewLedgerServiceAdapter(svc))),
	}
	params, err := json.Marshal(map[string]string{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "ledger_hash": protocol.Hash256Hex(loss.Hash()),
	})
	require.NoError(t, err)
	result := make(chan *rpcerrors.RpcError, 1)
	go func() {
		_, rpcErr := (&handlers.AccountTxMethod{}).Handle(ctx, params)
		result <- rpcErr
	}()
	select {
	case rpcErr := <-result:
		require.Nil(t, rpcErr)
	case <-time.After(progressTimeout):
		t.Fatal("evicted account_tx waited for a live ledger write")
	}
	svc.historyComponent.mu.RLock()
	reloaded := svc.persistedLedgers[loss.Hash()]
	svc.historyComponent.mu.RUnlock()
	require.NotNil(t, reloaded)

	validated := make(chan struct{})
	go func() {
		svc.SetValidatedLedgerAt(child.Sequence(), child.Hash(), at)
		close(validated)
	}()
	select {
	case <-validated:
		require.Same(t, child, svc.GetValidatedLedger())
	case <-time.After(progressTimeout):
		t.Fatal("validation waited for the live ledger write")
	}
	unblock()
	require.NoError(t, <-persisted)
	svc.FlushPersists()
}
