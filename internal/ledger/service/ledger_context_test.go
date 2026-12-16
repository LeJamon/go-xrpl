package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

type blockingLedgerRepository struct {
	relationaldb.LedgerRepository
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func (r *blockingLedgerRepository) GetLedgerInfoBySeq(ctx context.Context, sequence relationaldb.LedgerIndex) (*relationaldb.LedgerInfo, error) {
	r.enteredOnce.Do(func() { close(r.entered) })
	select {
	case <-r.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return r.LedgerRepository.GetLedgerInfoBySeq(ctx, sequence)
}

func (r *blockingLedgerRepository) releaseGate() {
	r.releaseOnce.Do(func() { close(r.release) })
}

type blockingLedgerRepositoryManager struct {
	relationaldb.RepositoryManager
	ledger relationaldb.LedgerRepository
}

func (m *blockingLedgerRepositoryManager) Ledger() relationaldb.LedgerRepository {
	return m.ledger
}

func ledgerContextTestHeader(sequence uint32) header.LedgerHeader {
	h := header.LedgerHeader{
		LedgerIndex:         sequence,
		ParentCloseTime:     protocol.FromRippleTime(10_000 + sequence),
		CloseTime:           protocol.FromRippleTime(10_030 + sequence),
		CloseTimeResolution: 30,
		ParentHash:          [32]byte{0x11},
		TxHash:              [32]byte{0x22},
		AccountHash:         [32]byte{0x33},
		Drops:               99,
	}
	h.Hash = header.CalculateHash(h)
	return h
}

func TestServiceGetLedgerContextLoadsColdHeaderWithoutSHAMapRoots(t *testing.T) {
	db := newTestNodeStore(t, 0)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	const sequence uint32 = 77
	h := ledgerContextTestHeader(sequence)
	require.NoError(t, db.Store(t.Context(), &nodestore.Node{
		Type:      nodestore.NodeLedger,
		Hash:      nodestore.Hash256(h.Hash),
		Data:      header.AddRaw(h, true),
		LedgerSeq: sequence,
	}))

	svc, err := New(Config{NodeStore: db})
	require.NoError(t, err)
	svc.completeMu.Lock()
	svc.completedLedgers.add(sequence)
	svc.completeLedgerHashes[sequence] = h.Hash
	svc.completeMu.Unlock()

	got, err := svc.GetLedgerContext(t.Context(), sequence)
	require.NoError(t, err)
	require.Equal(t, h.Hash, got.Hash)
	require.Equal(t, protocol.RippleSeconds(h.CloseTime), got.CloseTime)
}

type ledgerHeaderReadHook struct {
	nodestore.Database
	afterRead func()
}

func (db ledgerHeaderReadHook) Fetch(ctx context.Context, hash nodestore.Hash256) (*nodestore.Node, error) {
	node, err := db.Database.Fetch(ctx, hash)
	db.afterRead()
	return node, err
}

func TestServiceGetLedgerContextRechecksAfterHeaderFetch(t *testing.T) {
	db := newTestNodeStore(t, 0)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const seq = 81
	h := ledgerContextTestHeader(seq)
	require.NoError(t, db.Store(t.Context(), &nodestore.Node{
		Type: nodestore.NodeLedger, Hash: nodestore.Hash256(h.Hash),
		Data: header.AddRaw(h, true), LedgerSeq: seq,
	}))

	for _, name := range []string{"cancel", "replace"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var svc *Service
			store := ledgerHeaderReadHook{Database: db, afterRead: func() {
				if name == "cancel" {
					cancel()
					return
				}
				svc.completeMu.Lock()
				svc.completeLedgerHashes[seq] = [32]byte{0xff}
				svc.completeMu.Unlock()
			}}
			var err error
			svc, err = New(Config{NodeStore: store})
			require.NoError(t, err)
			svc.completeMu.Lock()
			svc.completedLedgers.add(seq)
			svc.completeLedgerHashes[seq] = h.Hash
			svc.completeMu.Unlock()

			got, err := svc.GetLedgerContext(ctx, seq)
			require.Nil(t, got)
			if name == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
			}
		})
	}
}

func TestServiceGetLedgerContextRejectsStaleInMemoryHash(t *testing.T) {
	db := newTestNodeStore(t, 0)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	const sequence uint32 = 78
	h := ledgerContextTestHeader(sequence)
	require.NoError(t, db.Store(t.Context(), &nodestore.Node{
		Type:      nodestore.NodeLedger,
		Hash:      nodestore.Hash256(h.Hash),
		Data:      header.AddRaw(h, true),
		LedgerSeq: sequence,
	}))

	svc, err := New(Config{NodeStore: db})
	require.NoError(t, err)
	staleHash := h.Hash
	staleHash[0] ^= 0xff
	svc.historyComponent.mu.Lock()
	svc.ledgerHistory[sequence] = makeStubLedger(t, sequence, staleHash, [32]byte{})
	svc.historyComponent.mu.Unlock()
	svc.completeMu.Lock()
	svc.completedLedgers.add(sequence)
	svc.completeLedgerHashes[sequence] = h.Hash
	svc.completeMu.Unlock()

	got, err := svc.GetLedgerContext(t.Context(), sequence)
	require.NoError(t, err)
	require.Equal(t, h.Hash, got.Hash)
}

func TestServiceGetLedgerContextFallsBackToRelationalWhenHeaderMissing(t *testing.T) {
	ctx := t.Context()
	rm := newTestRepositories(t, ctx)
	const sequence uint32 = 79
	h := ledgerContextTestHeader(sequence)
	require.NoError(t, rm.Ledger().SaveValidatedLedger(ctx, relationalLedgerInfoFromContextHeader(h)))

	db := newTestNodeStore(t, 0)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc, err := New(Config{NodeStore: db, RelationalDB: rm})
	require.NoError(t, err)
	svc.completeMu.Lock()
	svc.completedLedgers.add(sequence)
	svc.completeLedgerHashes[sequence] = h.Hash
	svc.completeMu.Unlock()

	got, err := svc.GetLedgerContext(ctx, sequence)
	require.NoError(t, err)
	require.Equal(t, h.Hash, got.Hash)
	require.Equal(t, protocol.RippleSeconds(h.CloseTime), got.CloseTime)
}

func TestServiceGetLedgerContextRelationalOnly(t *testing.T) {
	ctx := t.Context()
	rm := newTestRepositories(t, ctx)
	const sequence uint32 = 80
	h := ledgerContextTestHeader(sequence)
	require.NoError(t, rm.Ledger().SaveValidatedLedger(ctx, relationalLedgerInfoFromContextHeader(h)))

	svc, err := New(Config{RelationalDB: rm})
	require.NoError(t, err)
	got, err := svc.GetLedgerContext(ctx, sequence)
	require.NoError(t, err)
	require.Equal(t, h.Hash, got.Hash)
	require.Equal(t, protocol.RippleSeconds(h.CloseTime), got.CloseTime)
}

func TestServiceGetLedgerContextHonorsCancellation(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = svc.GetLedgerContext(ctx, 81)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, errors.Is(err, svcerr.ErrLedgerNotFound))
}

func TestServiceGetLedgerContextRejectsCompletionTransitionDuringRelationalRead(t *testing.T) {
	t.Run("complete to incomplete", func(t *testing.T) {
		const sequence uint32 = 83
		testServiceGetLedgerContextCompletionTransition(t, sequence, true, func(svc *Service, _ header.LedgerHeader) {
			svc.completeMu.Lock()
			svc.completedLedgers.remove(sequence)
			svc.completeMu.Unlock()
		})
	})

	t.Run("incomplete to replacement", func(t *testing.T) {
		const sequence uint32 = 84
		testServiceGetLedgerContextCompletionTransition(t, sequence, false, func(svc *Service, replacement header.LedgerHeader) {
			svc.completeMu.Lock()
			svc.completedLedgers.add(sequence)
			svc.completeLedgerHashes[sequence] = replacement.Hash
			svc.completeMu.Unlock()
		})
	})
}

func testServiceGetLedgerContextCompletionTransition(t *testing.T, sequence uint32, initiallyComplete bool, transition func(*Service, header.LedgerHeader)) {
	t.Helper()
	ctx := t.Context()
	repositories := newTestRepositories(t, ctx)
	initial := ledgerContextTestHeader(sequence)
	require.NoError(t, repositories.Ledger().SaveValidatedLedger(ctx, relationalLedgerInfoFromContextHeader(initial)))

	ledgerRepository := &blockingLedgerRepository{
		LedgerRepository: repositories.Ledger(),
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
	}
	service, err := New(Config{RelationalDB: &blockingLedgerRepositoryManager{
		RepositoryManager: repositories,
		ledger:            ledgerRepository,
	}})
	require.NoError(t, err)
	if initiallyComplete {
		service.completeMu.Lock()
		service.completedLedgers.add(sequence)
		service.completeLedgerHashes[sequence] = initial.Hash
		service.completeMu.Unlock()
	}

	t.Cleanup(ledgerRepository.releaseGate)
	type result struct {
		context *query.LedgerContext
		err     error
	}
	resultCh := make(chan result, 1)
	go func() {
		got, callErr := service.GetLedgerContext(ctx, sequence)
		resultCh <- result{context: got, err: callErr}
	}()
	<-ledgerRepository.entered

	replacement := initial
	replacement.AccountHash[0] ^= 0xff
	replacement.Hash = header.CalculateHash(replacement)
	transition(service, replacement)
	ledgerRepository.releaseGate()

	got := <-resultCh
	require.Nil(t, got.context)
	require.ErrorIs(t, got.err, svcerr.ErrLedgerNotFound)
}

func BenchmarkServiceGetLedgerContextColdHeader(b *testing.B) {
	db := newTestNodeStore(b, 0)
	b.Cleanup(func() { require.NoError(b, db.Close()) })

	const sequence uint32 = 82
	h := ledgerContextTestHeader(sequence)
	if err := db.Store(context.Background(), &nodestore.Node{
		Type:      nodestore.NodeLedger,
		Hash:      nodestore.Hash256(h.Hash),
		Data:      header.AddRaw(h, true),
		LedgerSeq: sequence,
	}); err != nil {
		b.Fatal(err)
	}
	svc, err := New(Config{NodeStore: db})
	if err != nil {
		b.Fatal(err)
	}
	svc.completeMu.Lock()
	svc.completedLedgers.add(sequence)
	svc.completeLedgerHashes[sequence] = h.Hash
	svc.completeMu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := svc.GetLedgerContext(context.Background(), sequence); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkServiceGetLedgerContextHotHeader(b *testing.B) {
	const sequence uint32 = 83
	svc, err := New(DefaultConfig())
	if err != nil {
		b.Fatal(err)
	}
	svc.historyComponent.mu.Lock()
	svc.ledgerHistory[sequence] = makeStubLedger(b, sequence, [32]byte{0x42}, [32]byte{})
	svc.historyComponent.mu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := svc.GetLedgerContext(context.Background(), sequence); err != nil {
			b.Fatal(err)
		}
	}
}

func relationalLedgerInfoFromContextHeader(h header.LedgerHeader) relationaldb.LedgerInfo {
	return relationaldb.LedgerInfo{
		Hash:            relationaldb.Hash(h.Hash),
		Sequence:        relationaldb.LedgerIndex(h.LedgerIndex),
		ParentHash:      relationaldb.Hash(h.ParentHash),
		AccountHash:     relationaldb.Hash(h.AccountHash),
		TransactionHash: relationaldb.Hash(h.TxHash),
		TotalCoins:      relationaldb.Amount(h.Drops),
		CloseTime:       h.CloseTime,
		ParentCloseTime: h.ParentCloseTime,
		CloseTimeRes:    int32(h.CloseTimeResolution),
		CloseFlags:      uint32(h.CloseFlags),
	}
}
