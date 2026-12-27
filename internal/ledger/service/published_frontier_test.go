package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/shamap"
	shamapbackend "github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func awaitPublishedLedger(t *testing.T, published <-chan uint32) uint32 {
	t.Helper()
	select {
	case seq := <-published:
		return seq
	case <-time.After(progressTimeout):
		t.Fatal("timed out waiting for published ledger")
		return 0
	}
}

func publishSequence(event *LedgerAcceptedEvent) uint32 {
	if event == nil || event.Ledger == nil {
		return 0
	}
	return event.Ledger.Sequence()
}

func TestPublishedFrontier_AdvancesBeforeCallback(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)

	validated := makeStubLedger(t, 10, [32]byte{0x10}, [32]byte{0x09})
	var observed query.ServerInfo
	setEventSinkFunc(svc, func(*LedgerAcceptedEvent) {
		observed = svc.GetServerInfo()
	})

	svc.deliverLedgerEvent(&LedgerAcceptedEvent{Ledger: validated})

	assert.True(t, observed.HavePublished)
	assert.Equal(t, uint32(10), observed.PublishedLedgerSeq)
}

func TestPublishedFrontier_RollsBackOnSinkError(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)

	sinkErr := errors.New("corrupt accepted transaction")
	svc.SetEventSink(EventSinkFunc(func(*LedgerAcceptedEvent) error {
		return sinkErr
	}))
	validated := makeStubLedger(t, 10, [32]byte{0x10}, [32]byte{0x09})
	err = svc.deliverLedgerEvent(&LedgerAcceptedEvent{Ledger: validated})
	require.ErrorIs(t, err, sinkErr)

	info := svc.GetServerInfo()
	assert.False(t, info.HavePublished)
	assert.Zero(t, info.PublishedLedgerSeq)
}

func TestPublishedFrontier_IgnoresUnvalidatedAndNeverRegresses(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)

	unvalidated := mustNewOpenWithHeader(
		t,
		header.LedgerHeader{LedgerIndex: 12, Hash: [32]byte{0x12}},
		shamap.New(shamap.TypeState),
		shamap.New(shamap.TypeTransaction),
	)
	svc.deliverLedgerEvent(&LedgerAcceptedEvent{Ledger: unvalidated})
	assert.False(t, svc.GetServerInfo().HavePublished)

	newer := makeStubLedger(t, 15, [32]byte{0x15}, [32]byte{0x14})
	older := makeStubLedger(t, 14, [32]byte{0x14}, [32]byte{0x13})
	svc.deliverLedgerEvent(&LedgerAcceptedEvent{Ledger: newer})
	svc.deliverLedgerEvent(&LedgerAcceptedEvent{Ledger: older})

	info := svc.GetServerInfo()
	assert.True(t, info.HavePublished)
	assert.Equal(t, uint32(15), info.PublishedLedgerSeq)
}

func TestPublishedFrontier_LagsValidatedQueueUntilOrderedDelivery(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDelivered := make(chan struct{})
	var calls atomic.Uint32
	setEventSinkFunc(svc, func(*LedgerAcceptedEvent) {
		switch calls.Add(1) {
		case 1:
			close(firstStarted)
			<-releaseFirst
		case 2:
			close(secondDelivered)
		}
	})

	first := makeStubLedger(t, 20, [32]byte{0x20}, [32]byte{0x19})
	second := makeStubLedger(t, 21, [32]byte{0x21}, [32]byte{0x20})
	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: first})

	select {
	case <-firstStarted:
	case <-time.After(progressTimeout):
		t.Fatal("first publication was not delivered")
	}
	assert.Equal(t, uint32(20), svc.GetServerInfo().PublishedLedgerSeq)

	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: second})
	assert.Equal(t, uint32(20), svc.GetServerInfo().PublishedLedgerSeq,
		"queued publication must not advance the frontier before ordered delivery")

	close(releaseFirst)
	select {
	case <-secondDelivered:
	case <-time.After(progressTimeout):
		t.Fatal("second publication was not delivered")
	}
	assert.Equal(t, uint32(21), svc.GetServerInfo().PublishedLedgerSeq)

	svc.Stop()
}

func TestPublishedFrontier_LosslessBeyondFormerQueueCapacity(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	const eventCount = 300
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	allDelivered := make(chan struct{})
	var calls atomic.Uint32
	setEventSinkFunc(svc, func(*LedgerAcceptedEvent) {
		switch calls.Add(1) {
		case 1:
			close(firstStarted)
			<-releaseFirst
		case eventCount:
			close(allDelivered)
		}
	})

	first := makeStubLedger(t, 100, [32]byte{0x00, 0x64}, [32]byte{})
	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: first})
	select {
	case <-firstStarted:
	case <-time.After(progressTimeout):
		t.Fatal("first publication was not delivered")
	}

	for i := uint32(1); i < eventCount; i++ {
		seq := 100 + i
		hash := [32]byte{byte(seq >> 8), byte(seq)}
		parentHash := [32]byte{byte((seq - 1) >> 8), byte(seq - 1)}
		svc.dispatchLedgerEvent(&LedgerAcceptedEvent{
			Ledger: makeStubLedger(t, seq, hash, parentHash),
		})
	}
	close(releaseFirst)

	select {
	case <-allDelivered:
	case <-time.After(progressTimeout):
		t.Fatal("publication queue did not deliver every event")
	}
	assert.Equal(t, uint32(eventCount), calls.Load())
	assert.Equal(t, uint32(100+eventCount-1), svc.GetServerInfo().PublishedLedgerSeq)
}

func TestPublishedFrontier_HoldsGapUntilBelowTipLedgerArrives(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	const frontier = uint32(50)
	first := makeStubLedger(t, frontier, [32]byte{0x50}, [32]byte{0x49})
	missing := makeStubLedger(t, frontier+1, [32]byte{0x51}, first.Hash())
	tip := makeStubLedger(t, frontier+2, [32]byte{0x52}, missing.Hash())

	published := make(chan uint32, 3)
	setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
		published <- publishSequence(event)
	})
	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: first})
	require.Equal(t, frontier, awaitPublishedLedger(t, published))

	svc.mu.Lock()
	svc.putHistoryLocked(first)
	svc.putHistoryLocked(tip)
	svc.validatedLedger = first
	svc.localTxs = nil
	svc.mu.Unlock()

	svc.SetValidatedLedger(tip.Sequence(), tip.Hash())
	select {
	case seq := <-published:
		t.Fatalf("published ledger %d across a missing sequence", seq)
	case <-time.After(25 * time.Millisecond):
	}
	assert.Equal(t, frontier, svc.GetServerInfo().PublishedLedgerSeq)

	svc.mu.Lock()
	svc.putHistoryLocked(missing)
	svc.mu.Unlock()
	svc.SetValidatedLedger(missing.Sequence(), missing.Hash())
	assert.Equal(t, frontier+1, awaitPublishedLedger(t, published))
	assert.Equal(t, frontier+2, awaitPublishedLedger(t, published))
	assert.Equal(t, frontier+2, svc.GetServerInfo().PublishedLedgerSeq)
}

func TestPublishedFrontier_JumpsWhenGapExceedsLimit(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	published := make(chan uint32, 3)
	setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
		published <- publishSequence(event)
	})

	first := makeStubLedger(t, 10, [32]byte{0x10}, [32]byte{0x09})
	held := makeStubLedger(t, 12, [32]byte{0x12}, [32]byte{0x11})
	tip := makeStubLedger(t, 111, [32]byte{0x6f}, [32]byte{0x6e})
	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: first})
	require.Equal(t, uint32(10), awaitPublishedLedger(t, published))

	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: held})
	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: tip})
	assert.Equal(t, uint32(111), awaitPublishedLedger(t, published))
	assert.Equal(t, uint32(111), svc.GetServerInfo().PublishedLedgerSeq)

	svc.ledgerEventMu.Lock()
	assert.Empty(t, svc.ledgerEventCandidates)
	svc.ledgerEventMu.Unlock()
}

func TestPublishedFrontier_FirstPublicationStartsAtValidatedTip(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	published := make(chan uint32, 1)
	setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
		published <- publishSequence(event)
	})

	tip := makeStubLedger(t, 75, [32]byte{0x75}, [32]byte{0x74})
	svc.dispatchLedgerEvent(&LedgerAcceptedEvent{Ledger: tip})
	assert.Equal(t, tip.Sequence(), awaitPublishedLedger(t, published))
	assert.Equal(t, tip.Sequence(), svc.GetServerInfo().PublishedLedgerSeq)
}

func TestPublishedFrontier_PublishesHeldLedgersBelowValidatedTip(t *testing.T) {
	for _, test := range []struct {
		name       string
		cacheSize  uint32
		lateQuorum bool
	}{
		{name: "never reaches quorum"},
		{name: "reaches quorum after its successors", lateQuorum: true},
		{name: "evicted from history", cacheSize: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Standalone = false
			cfg.LedgerCacheSize = test.cacheSize
			svc, err := New(cfg)
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			var events []*LedgerAcceptedEvent
			setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
				events = append(events, event)
			})

			blob, txHash := startupPaymentBlob(t, "held-below-validated-tip", 1)
			closed := []*ledger.Ledger{
				closeConsensusLedger(t, svc),
				closeConsensusLedger(t, svc, blob),
				closeConsensusLedger(t, svc),
				closeConsensusLedger(t, svc),
			}
			first, held, tip := closed[0], closed[1], closed[3]
			svc.SetValidatedLedger(first.Sequence(), first.Hash())
			svc.SetValidatedLedger(tip.Sequence(), tip.Hash())
			if test.lateQuorum {
				svc.SetValidatedLedger(held.Sequence(), held.Hash())
			}
			require.True(t, held.IsValidated())
			svc.Stop()

			require.Len(t, events, len(closed))
			for i, event := range events {
				require.Equal(t, closed[i].Hash(), event.Ledger.Hash())
				require.Equal(t, closed[i].Sequence(), event.LedgerInfo.Sequence)
				require.True(t, event.LedgerInfo.Validated)
			}
			require.Len(t, events[1].TransactionResults, 1)
			result := events[1].TransactionResults[0]
			require.Equal(t, txHash, result.TxHash)
			require.Equal(t, held.Hash(), result.LedgerHash)
			require.True(t, result.Validated)
			require.Equal(t, tip.Sequence(), svc.GetServerInfo().PublishedLedgerSeq)
			if test.cacheSize == 0 {
				require.Equal(t, formatRange(first.Sequence(), tip.Sequence()), svc.GetServerInfo().CompleteLedgers)
			}
		})
	}
}

func TestPublishedFrontier_RetryAfterHistoryCommit(t *testing.T) {
	network := newConsensusParentGuardService(t)
	svc := newConsensusParentGuardService(t)
	published := make(chan uint32, 3)
	setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
		published <- event.Ledger.Sequence()
	})
	first := closeConsensusLedger(t, network)
	require.Equal(t, first.Hash(), closeConsensusLedger(t, svc).Hash())
	svc.SetValidatedLedger(first.Sequence(), first.Hash())
	require.Equal(t, first.Sequence(), awaitPublishedLedger(t, published))
	held := closeConsensusLedger(t, network)
	tip := closeConsensusLedger(t, network)
	require.NoError(t, svc.SwitchToPreferredLedger(tip))
	svc.SetValidatedLedger(tip.Sequence(), tip.Hash())

	h := held.Header()
	state, err := held.StateMapSnapshot()
	require.NoError(t, err)
	txs, err := held.TxMapSnapshot()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proof := svc.skipListProvesHistory(ctx, &h)
	svc.mu.Lock()
	svc.historyComponent.mu.Lock()
	err = svc.ingestHistoricalLedgerWithStateLocked(ctx, &h, state, txs, proof)
	svc.historyComponent.mu.Unlock()
	svc.mu.Unlock()
	require.NoError(t, err)
	cancel()
	svc.publishHeldLedgers(ctx)
	require.True(t, svc.HasLedgerPublicationGap())
	svc.RetryLedgerPublication(t.Context())
	require.False(t, svc.HasLedgerPublicationGap())
	require.Equal(t, held.Sequence(), awaitPublishedLedger(t, published))
	require.Equal(t, tip.Sequence(), awaitPublishedLedger(t, published))
}

func TestPublishedFrontier_StoredByHash(t *testing.T) {
	for _, source := range []string{"cache", "node store"} {
		t.Run(source, func(t *testing.T) {
			network := newConsensusParentGuardService(t)
			cfg := DefaultConfig()
			cfg.Standalone = false
			if source == "node store" {
				db := newTestNodeStore(t, 10_000)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				cfg.NodeStore = db
				cfg.SHAMapFamily = shamapbackend.New(db)
				cfg.LedgerCacheSize = 1
			}
			svc, err := New(cfg)
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			var events []*LedgerAcceptedEvent
			setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
				events = append(events, event)
			})

			first := closeConsensusLedger(t, network)
			require.Equal(t, first.Hash(), closeConsensusLedger(t, svc).Hash())
			svc.SetValidatedLedger(first.Sequence(), first.Hash())
			fork := closeConsensusLedger(t, svc)
			blob, txHash := startupPaymentBlob(t, "stored-by-hash", 1)
			held := closeConsensusLedger(t, network, blob)
			require.NotEqual(t, fork.Hash(), held.Hash())
			tip := closeConsensusLedger(t, network)
			for _, l := range []*ledger.Ledger{held, tip} {
				h := l.Header()
				state, err := l.StateMapSnapshot()
				require.NoError(t, err)
				txs, err := l.TxMapSnapshot()
				require.NoError(t, err)
				require.NoError(t, svc.StoreLedgerWithState(t.Context(), &h, state, txs))
			}
			svc.FlushPersists()
			require.NoError(t, svc.SwitchToPreferredLedger(tip))
			_, cached := svc.GetCachedLedgerByHash(held.Hash())
			require.Equal(t, source == "cache", cached)
			svc.SetValidatedLedger(tip.Sequence(), tip.Hash())
			canonical, err := svc.GetLedgerBySequence(held.Sequence())
			require.NoError(t, err)
			require.Equal(t, held.Hash(), canonical.Hash())
			require.True(t, canonical.IsValidated())
			_, err = svc.GetTransaction(txHash)
			require.NoError(t, err)
			svc.Stop()
			require.Len(t, events, 3)
			require.Equal(t, held.Hash(), events[1].Ledger.Hash())
			require.Len(t, events[1].TransactionResults, 1)
			require.Equal(t, txHash, events[1].TransactionResults[0].TxHash)
			require.True(t, events[1].TransactionResults[0].Validated)
			require.Equal(t, tip.Hash(), events[2].Ledger.Hash())
		})
	}
}

func TestPublishedFrontier_PublishesBackfilledLedgersInOrder(t *testing.T) {
	for _, test := range []struct {
		name     string
		prepared bool
	}{
		{name: "direct"},
		{name: "prepared", prepared: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			network := newConsensusParentGuardService(t)
			svc := newConsensusParentGuardService(t)
			var published [][32]byte
			var results []TransactionResultEvent
			setEventSinkFunc(svc, func(event *LedgerAcceptedEvent) {
				published = append(published, event.Ledger.Hash())
				results = append(results, event.TransactionResults...)
			})

			first := closeConsensusLedger(t, network)
			require.Equal(t, first.Hash(), closeConsensusLedger(t, svc).Hash())
			svc.SetValidatedLedger(first.Sequence(), first.Hash())
			forkSeq, err := svc.AcceptConsensusResult(t.Context(), svc.GetClosedLedger(), nil, nil, first.CloseTime().Add(time.Minute), true)
			require.NoError(t, err)
			require.Equal(t, first.Sequence()+1, forkSeq)
			fork := svc.GetClosedLedger()

			blob, txHash := startupPaymentBlob(t, "backfilled-below-validated-tip", 1)
			chain := make([]*ledger.Ledger, 0, 6)
			chain = append(chain, first, closeConsensusLedger(t, network, blob))
			for range 4 {
				chain = append(chain, closeConsensusLedger(t, network))
			}
			tip := chain[len(chain)-1]
			h := tip.Header()
			stateMap, err := tip.StateMapSnapshot()
			require.NoError(t, err)
			txMap, err := tip.TxMapSnapshot()
			require.NoError(t, err)
			require.NoError(t, svc.StoreLedgerWithState(t.Context(), &h, stateMap, txMap))
			require.NoError(t, svc.SwitchToPreferredLedger(tip))
			svc.SetValidatedLedger(tip.Sequence(), tip.Hash())

			require.NotEqual(t, chain[1].Hash(), fork.Hash())
			for i := len(chain) - 2; i > 0; i-- {
				require.NoError(t, ingestHistoricalLedgerCopy(t.Context(), svc, chain[i], test.prepared))
			}
			svc.Stop()

			require.Len(t, published, len(chain))
			for i, hash := range published {
				require.Equal(t, chain[i].Hash(), hash)
			}
			require.Len(t, results, 1)
			require.Equal(t, txHash, results[0].TxHash)
			require.True(t, results[0].Validated)
		})
	}
}

func closeConsensusLedger(t *testing.T, svc *Service, blobs ...[]byte) *ledger.Ledger {
	t.Helper()
	parent := svc.GetClosedLedger()
	_, err := svc.AcceptConsensusResult(t.Context(), parent, blobs, nil, parent.CloseTime().Add(10*time.Second), true)
	require.NoError(t, err)
	return svc.GetClosedLedger()
}
