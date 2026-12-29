package adaptor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

// failingLedgerIndex fails relational writes of selected ledgers; a negative
// count fails every attempt.
type failingLedgerIndex struct {
	relationaldb.RepositoryManager
	mu        sync.Mutex
	remaining map[uint32]int
	writes    map[uint32]int
}

func (r *failingLedgerIndex) fail(seq uint32, times int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.remaining == nil {
		r.remaining = make(map[uint32]int)
	}
	r.remaining[seq] = times
}

func (r *failingLedgerIndex) attempts(seq uint32) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writes[seq]
}

func (r *failingLedgerIndex) PersistValidatedLedger(ctx context.Context, validated relationaldb.ValidatedLedger) error {
	seq := uint32(validated.Ledger.Sequence)
	r.mu.Lock()
	if r.writes == nil {
		r.writes = make(map[uint32]int)
	}
	r.writes[seq]++
	remaining := r.remaining[seq]
	if remaining > 0 {
		r.remaining[seq]--
	}
	r.mu.Unlock()
	if remaining != 0 {
		return errors.New("injected relational failure")
	}
	return r.RepositoryManager.PersistValidatedLedger(ctx, validated)
}

type failingHeaderStore struct {
	nodestore.Database
	failSeq    atomic.Uint32
	failAlways atomic.Uint32
}

func (d *failingHeaderStore) Store(ctx context.Context, node *nodestore.Node) error {
	if node.Type == nodestore.NodeLedger && node.LedgerSeq != 0 {
		always := d.failAlways.Load() == node.LedgerSeq
		once := d.failSeq.CompareAndSwap(node.LedgerSeq, 0)
		if always || once {
			return errors.New("injected node-store failure")
		}
	}
	return d.Database.Store(ctx, node)
}

func newHistoryRepairStores(t *testing.T) (nodestore.Database, *sqlitedb.RepositoryManager) {
	t.Helper()
	db, err := nodestore.NewKVDatabase(memorydb.New(), nodestore.DatabaseConfig{
		PositiveCache: nodestore.CacheConfig{Enabled: true, MaxEntries: 10_000, TTL: time.Hour},
	})
	require.NoError(t, err)
	rm, err := sqlitedb.NewRepositoryManager(context.Background(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, rm.Close())
		require.NoError(t, db.Close())
	})
	return db, rm
}

func startHistoryRepairService(t *testing.T, cfg service.Config) *service.Service {
	t.Helper()
	cfg.GenesisConfig = genesis.DefaultConfig()
	if cfg.NodeStore != nil {
		cfg.SHAMapFamily = backend.New(cfg.NodeStore)
	}
	svc := newTestService(t, func(c *service.Config) { *c = cfg })
	t.Cleanup(svc.Stop)
	return svc
}

func acceptUntil(t *testing.T, svc *service.Service, seq uint32) {
	t.Helper()
	for svc.GetValidatedLedgerIndex() < seq {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
		svc.FlushPersists()
	}
}

func newHistoryRepairRouter(t *testing.T, svc *service.Service, depth uint32) (*Router, *fakeNetwork) {
	t.Helper()
	f := newRouterFixture(t, withService(svc), withReplaySupport(), withHistory(true, depth, false))
	trackCatchupPeer(f.router, 7, svc.GetValidatedLedgerIndex())
	return f.router, f.net
}

func newRouterWithHistoryGap(t *testing.T, opts ...fixtureOption) (*Router, *fakeNetwork, *service.Service, uint32, [32]byte) {
	t.Helper()
	const gap uint32 = 4
	db, rm := newHistoryRepairStores(t)
	repos := &failingLedgerIndex{RepositoryManager: rm}
	repos.fail(gap, -1)
	svc := startHistoryRepairService(t, service.Config{
		Standalone: true, LedgerCacheSize: 1, NodeStore: db, RelationalDB: repos,
	})
	acceptUntil(t, svc, gap+3)
	require.False(t, svc.HasCompleteLedger(gap))
	hash, ok, err := svc.CanonicalLedgerHash(t.Context(), gap)
	require.NoError(t, err)
	require.True(t, ok)
	opts = append(opts, withService(svc), withReplaySupport(), withInbox(make(chan *peermanagement.InboundMessage, 1)),
		withHistory(true, 6, false))
	f := newRouterFixture(t, opts...)
	return f.router, f.net, svc, gap, hash
}

func runHistoryBackfill(svc *service.Service, r *Router, done func() bool) {
	for range 32 {
		if done() {
			return
		}
		r.catchupReplay.armHistoryBackfill()
		svc.FlushPersists()
	}
}

func writeLedgerHistory(t *testing.T, db nodestore.Database, relational relationaldb.RepositoryManager, tip uint32) *service.Service {
	t.Helper()
	writer := newTestService(t, func(c *service.Config) {
		c.NodeStore = db
		c.SHAMapFamily = backend.New(db)
		c.RelationalDB = relational
	})
	acceptUntil(t, writer, tip)
	return writer
}

func restartFastLoad(t *testing.T, db nodestore.Database, relational relationaldb.RepositoryManager) *service.Service {
	t.Helper()
	svc := startHistoryRepairService(t, service.Config{
		NodeStore:    db,
		RelationalDB: relational,
		FastLoad:     true,
	})
	require.True(t, svc.IsFastLoadProvisional())
	return svc
}

func TestHistoryBackfillRetargetsResidentHoleLocally(t *testing.T) {
	for _, nodeStoreFailure := range []bool{false, true} {
		name := "relational"
		if nodeStoreFailure {
			name = "node store"
		}
		t.Run(name, func(t *testing.T) {
			db, rm := newHistoryRepairStores(t)
			writeLedgerHistory(t, db, rm, 10).Stop()

			const hole = 7
			relational := &failingLedgerIndex{RepositoryManager: rm}
			store := &failingHeaderStore{Database: db}
			if nodeStoreFailure {
				store.failSeq.Store(hole)
			} else {
				relational.fail(hole, 1)
			}
			svc := restartFastLoad(t, store, relational)
			tip := svc.GetValidatedLedgerIndex()
			r, sender := newHistoryRepairRouter(t, svc, tip-2)

			runHistoryBackfill(svc, r, func() bool {
				for seq := uint32(2); seq < tip; seq++ {
					if seq != hole && !svc.HasCompleteLedger(seq) {
						return false
					}
				}
				return true
			})
			for seq := uint32(2); seq < tip; seq++ {
				require.Equalf(t, seq != hole, svc.HasCompleteLedger(seq), "ledger %d", seq)
			}

			runHistoryBackfill(svc, r, func() bool { return svc.HasCompleteLedger(hole) })
			require.True(t, svc.HasCompleteLedger(hole))
			require.Empty(t, sender.calls("RequestLedgerBaseFromPeer"))
		})
	}
}

func acceptAmendmentVote(t *testing.T, svc *service.Service, gain bool) *ledger.Ledger {
	t.Helper()
	id := amendment.FeatureFixBatchV1_2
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
	closed := svc.GetClosedLedger()
	require.Equal(t, seq, closed.Sequence())
	return closed
}

func TestHistoryBackfillReachesOlderGapAfterLastMajorityLoss(t *testing.T) {
	all.RegisterAll()
	t.Run("resident", func(t *testing.T) { testBackfillAfterMajorityLoss(t, false) })
	t.Run("evicted after regain", func(t *testing.T) { testBackfillAfterMajorityLoss(t, true) })
}

func testBackfillAfterMajorityLoss(t *testing.T, evict bool) {
	db, rm := newHistoryRepairStores(t)
	writeLedgerHistory(t, db, rm, 4).Stop()
	relational := &failingLedgerIndex{RepositoryManager: rm}
	cfg := service.Config{
		Standalone: true, FastLoad: true, NodeStore: db, RelationalDB: relational,
	}
	if evict {
		cfg.LedgerCacheSize = 1
	}
	svc := startHistoryRepairService(t, cfg)
	require.EqualValues(t, 4, svc.GetValidatedLedgerIndex())
	require.False(t, svc.HasCompleteLedger(3))

	closeVote := func(gain bool) {
		t.Helper()
		closed := acceptAmendmentVote(t, svc, gain)
		svc.SetValidatedLedgerAt(closed.Sequence(), closed.Hash(), closed.CloseTime())
		svc.FlushPersists()
		require.Equal(t, closed.Sequence(), svc.GetValidatedLedgerIndex())
	}
	closeVote(true)
	const loss = 6
	relational.fail(loss, 1)
	closeVote(false)
	l := svc.GetValidatedLedger()
	require.True(t, l.HasResidentOnlyState())
	missing, ok := svc.NewestMissingLedger(loss + 1)
	require.True(t, ok)
	require.EqualValues(t, loss, missing)
	require.True(t, svc.RequeueResidentLedger(loss, l.Hash()))
	svc.FlushPersists()
	require.Equal(t, 2, relational.attempts(loss))

	acceptUntil(t, svc, loss+1)
	if evict {
		closeVote(true)
		require.False(t, svc.GetValidatedLedger().HasResidentOnlyState())
		_, held := svc.GetCachedLedgerByHash(svc.GetValidatedLedger().ParentHash())
		require.False(t, held)
	} else {
		acceptUntil(t, svc, loss+2)
	}
	r, sender := newHistoryRepairRouter(t, svc, 5)
	r.catchupReplay.historyBackfill.Start(loss+1, svc.GetValidatedLedger().ParentHash(), 7, loss-1)
	for range 3 {
		r.catchupReplay.armHistoryBackfill()
		svc.FlushPersists()
	}
	require.True(t, svc.HasCompleteLedger(3))
	require.False(t, svc.HasCompleteLedgerHash(loss, l.Hash()))
	require.False(t, svc.HasCompleteLedger(loss+1))
	require.Equal(t, 2, relational.attempts(loss))
	require.Equal(t, 1, relational.attempts(loss+1))
	require.Empty(t, sender.calls("RequestLedgerBaseFromPeer"))
}

func TestHistoryBackfillRefreshesSameSequenceHash(t *testing.T) {
	db, rm := newHistoryRepairStores(t)
	const hole = 7
	relational := &failingLedgerIndex{RepositoryManager: rm}
	relational.fail(hole, -1)
	svc := writeLedgerHistory(t, db, relational, 10)
	t.Cleanup(svc.Stop)
	acquired, err := svc.GetLedgerBySequence(hole)
	require.NoError(t, err)
	_, err = rm.Ledger().GetLedgerInfoBySeq(context.Background(), relationaldb.LedgerIndex(hole))
	require.ErrorIs(t, err, relationaldb.ErrLedgerNotFound)
	relational.fail(hole, 0)
	tip := svc.GetValidatedLedgerIndex()
	r, _ := newHistoryRepairRouter(t, svc, tip-2)
	r.catchupReplay.historyBackfill.Start(hole, [32]byte{0xFA}, 42, 0)

	r.catchupReplay.retargetHistoryGap(svc, tip)
	target := r.catchupReplay.historyBackfill.Next().target
	canonical, ok, err := svc.CanonicalLedgerHash(context.Background(), hole)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint32(hole), target.seq)
	require.Equal(t, canonical, target.hash)
	require.Equal(t, uint64(42), target.peerID)
	require.Equal(t, acquired.Hash(), canonical)

	r.catchupReplay.historyBackfill.Start(hole+1, [32]byte{0xFB}, 43, 0)
	r.catchupReplay.retargetHistoryGap(svc, tip)
	target = r.catchupReplay.historyBackfill.Next().target
	require.Equal(t, uint32(hole+1), target.seq)
	require.Equal(t, [32]byte{0xFB}, target.hash)
	require.Equal(t, uint64(43), target.peerID)
}

func TestHistoryBackfillRequestsAndRepairsMissingDeepAnchor(t *testing.T) {
	kv := memorydb.New()
	base, err := nodestore.NewKVDatabase(kv, nodestore.DatabaseConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	store := &failingHeaderStore{Database: base}
	store.failAlways.Store(100)
	svc := startHistoryRepairService(t, service.Config{
		Standalone:      true,
		LedgerCacheSize: 2,
		NodeStore:       store,
	})
	acceptUntil(t, svc, 100)
	hole := svc.GetValidatedLedger()
	require.NotNil(t, hole)
	holeHeader := hole.Header()
	holeState, err := hole.StateMapSnapshotContext(context.Background())
	require.NoError(t, err)
	holeTx, err := hole.TxMapSnapshotContext(context.Background())
	require.NoError(t, err)

	acceptUntil(t, svc, 256)
	anchor := svc.GetValidatedLedger()
	require.NotNil(t, anchor)
	anchorHeader := anchor.Header()
	anchorState, err := anchor.StateMapSnapshotContext(context.Background())
	require.NoError(t, err)
	anchorTx, err := anchor.TxMapSnapshotContext(context.Background())
	require.NoError(t, err)

	acceptUntil(t, svc, 600)
	require.False(t, svc.HasCompleteLedger(100))
	require.True(t, svc.HasCompleteLedger(256))
	anchorHash := anchor.Hash()
	batch, err := kv.NewBatch()
	require.NoError(t, err)
	require.NoError(t, batch.Delete(anchorHash[:]))
	require.NoError(t, batch.Write())
	storedAnchor, err := base.Fetch(t.Context(), nodestore.Hash256(anchorHash))
	require.NoError(t, err)
	require.Nil(t, storedAnchor)

	r, sender := newHistoryRepairRouter(t, svc, 600)
	r.catchupReplay.armHistoryBackfill()
	calls := sender.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 1)
	require.Equal(t, uint32(256), calls[0].seq)

	store.failAlways.Store(0)
	require.NoError(t, svc.IngestHistoricalLedgerWithState(context.Background(), &anchorHeader, anchorState, anchorTx))
	svc.FlushPersists()
	storedAnchor, err = base.Fetch(t.Context(), nodestore.Hash256(anchorHash))
	require.NoError(t, err)
	require.NotNil(t, storedAnchor)
	r.catchupReplay.historyBackfill.Complete(256, anchor.Hash(), anchor.ParentHash(), calls[0].peer)
	r.catchupReplay.armHistoryBackfill()
	calls = sender.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 2)
	require.Equal(t, uint32(100), calls[1].seq)
	require.NoError(t, svc.IngestHistoricalLedgerWithState(context.Background(), &holeHeader, holeState, holeTx))
	svc.FlushPersists()
	require.True(t, svc.HasCompleteLedger(100))
}

func TestHistoryBackfillAcquiresEvictedHole(t *testing.T) {
	db, rm := newHistoryRepairStores(t)
	relational := &failingLedgerIndex{RepositoryManager: rm}
	svc := startHistoryRepairService(t, service.Config{
		Standalone:      true,
		LedgerCacheSize: 3,
		NodeStore:       db,
		RelationalDB:    relational,
	})
	acceptUntil(t, svc, 8)
	r, sender := newHistoryRepairRouter(t, svc, 6)
	r.catchupReplay.armHistoryBackfill()
	require.Empty(t, sender.calls("RequestLedgerBaseFromPeer"))

	hole := svc.GetValidatedLedgerIndex() + 1
	relational.fail(hole, -1)
	relational.fail(hole+1, 1)
	acceptUntil(t, svc, hole+1)
	r.catchupReplay.armHistoryBackfill()
	svc.FlushPersists()
	require.Equal(t, 1, relational.attempts(hole), "no history work while validated persists fail")

	acceptUntil(t, svc, hole+3)
	relational.fail(hole, 0)
	acceptUntil(t, svc, hole+5)
	_, err := svc.AdoptedLedgerBySequence(hole)
	require.Error(t, err)
	require.False(t, svc.HasCompleteLedger(hole))

	trackCatchupPeer(r, 7, svc.GetValidatedLedgerIndex())
	r.catchupReplay.armHistoryBackfill()
	calls := sender.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 1)
	require.Equal(t, hole, calls[0].seq)
}

func TestHistoryBackfillRestoresClearedLedger(t *testing.T) {
	const cleared = 4
	kv := memorydb.New()
	db, err := nodestore.NewKVDatabase(kv, nodestore.DatabaseConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, rm := newHistoryRepairStores(t)
	svc := startHistoryRepairService(t, service.Config{
		Standalone: true, LedgerCacheSize: 2, NodeStore: db, RelationalDB: rm,
	})
	acceptUntil(t, svc, cleared)
	root := svc.GetValidatedLedger().Header().AccountHash
	acceptUntil(t, svc, 10)
	encodedRoot, err := kv.Get(root[:])
	require.NoError(t, err)
	batch, err := kv.NewBatch()
	require.NoError(t, err)
	require.NoError(t, batch.Delete(root[:]))
	require.NoError(t, batch.Write())
	require.NoError(t, batch.Close())

	svc.ClearCompleteLedger(cleared)
	r, _ := newHistoryRepairRouter(t, svc, 8)
	r.catchupReplay.armHistoryBackfill()
	svc.FlushPersists()
	require.Equal(t, "2-3,5-10", svc.GetServerInfo().CompleteLedgers)

	require.NoError(t, kv.Put(root[:], encodedRoot))
	runHistoryBackfill(svc, r, func() bool { return svc.HasCompleteLedger(cleared) })
	require.Equal(t, "2-10", svc.GetServerInfo().CompleteLedgers)
}

func TestHistoryBackfillReindexesHoleAfterRestart(t *testing.T) {
	ctx := context.Background()
	db, rm := newHistoryRepairStores(t)
	relational := &failingLedgerIndex{RepositoryManager: rm}
	const hole = 7
	relational.fail(hole, -1)
	writer := writeLedgerHistory(t, db, relational, 10)
	acquired, err := writer.GetLedgerBySequence(hole)
	require.NoError(t, err)
	writer.Stop()
	_, err = rm.Ledger().GetLedgerInfoBySeq(ctx, hole)
	require.ErrorIs(t, err, relationaldb.ErrLedgerNotFound)

	svc := restartFastLoad(t, db, rm)
	tip := svc.GetValidatedLedgerIndex()
	r, sender := newHistoryRepairRouter(t, svc, tip-2)
	runHistoryBackfill(svc, r, func() bool { return len(sender.calls("RequestLedgerBaseFromPeer")) != 0 })
	calls := sender.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 1)
	require.Equal(t, uint32(hole), calls[0].seq)
	require.Equal(t, acquired.Hash(), calls[0].hash)

	h := acquired.Header()
	stateMap, err := acquired.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := acquired.TxMapSnapshot()
	require.NoError(t, err)
	require.NoError(t, svc.IngestHistoricalLedgerWithState(ctx, &h, stateMap, txMap))
	svc.FlushPersists()
	require.True(t, svc.HasCompleteLedger(hole))
	info, err := rm.Ledger().GetLedgerInfoBySeq(ctx, hole)
	require.NoError(t, err)
	require.Equal(t, acquired.Hash(), [32]byte(info.Hash))
}
