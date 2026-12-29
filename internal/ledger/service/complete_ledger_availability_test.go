package service

import (
	"testing"

	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func (s *Service) completeLedgersString() string {
	live, _, _ := s.ledgerCoverage()
	return live.String()
}

func TestHasCompleteLedgerHashRequiresMatchingHashAndCompleteRange(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	hash := [32]byte{1}
	require.False(t, svc.HasCompleteLedgerHash(10, hash))
	svc.completeMu.Lock()
	svc.ensureCompleteLedgerStateLocked()
	svc.completeLedgerHashes[10] = hash
	svc.completeMu.Unlock()
	require.False(t, svc.HasCompleteLedgerHash(10, hash))
	seedCompleteLedgers(t, svc, 10, 11)
	require.True(t, svc.HasCompleteLedgerHash(10, hash))
	require.False(t, svc.HasCompleteLedgerHash(10, [32]byte{2}))
	require.False(t, svc.HasCompleteLedgerHash(11, hash))
	require.False(t, svc.HasCompleteLedgerHash(11, [32]byte{}))
}

func TestMemoryOnlyHistoryCoverageEndsOnInvalidationOrEviction(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LedgerCacheSize = 1
	svc, err := New(cfg)
	require.NoError(t, err)
	const seq = 513
	svc.havePublished = true
	svc.publishedLedgerSeq = seq
	seedCompleteLedgers(t, svc, seq-1, seq-1)
	state := shamap.New(shamap.TypeState)
	majority, empty := replayMajorityEntries(t)
	key := keylet.Amendments().Key
	require.NoError(t, state.Put(key, majority))
	require.NoError(t, state.Put(key, empty))
	hash := [32]byte{1}
	l := replayAdmissionLedger(t, seq, hash, [32]byte{}, state, shamap.New(shamap.TypeTransaction))
	require.NoError(t, l.SetValidated())
	svc.historyComponent.mu.Lock()
	svc.putHistoryLocked(l)
	svc.historyComponent.mu.Unlock()

	checkCoverage := func(gap, liveMax, indexedMax uint32) {
		t.Helper()
		missing, ok := svc.NewestMissingLedger(seq + 1)
		require.True(t, ok)
		require.Equal(t, gap, missing)
		require.False(t, svc.HasCompleteLedger(seq))
		require.False(t, svc.hasDurableCompleteLedger(l))
		first, last, ok := svc.AvailableLedgerRange()
		require.True(t, ok)
		require.EqualValues(t, seq-1, first)
		require.EqualValues(t, seq, last)
		info := svc.GetServerInfo()
		want := ledgerRange{start: seq - 1, end: liveMax}
		require.Equal(t, want.String(), info.CompleteLedgers)
		require.True(t, info.HaveValidatedRange)
		require.EqualValues(t, seq-1, info.ValidatedRangeMin)
		require.Equal(t, indexedMax, info.ValidatedRangeMax)
	}
	other := [32]byte{2}
	token := svc.trackValidatedPersistence(seq, other, false)
	svc.recordValidatedPersistence(seq, token, true)
	checkCoverage(seq, seq-1, seq)
	token = svc.trackValidatedPersistence(seq, hash, false)
	checkCoverage(seq-2, seq, seq-1)
	svc.recordValidatedPersistenceForLedger(seq, token, false, l)
	checkCoverage(seq, seq-1, seq)
	token = svc.trackValidatedPersistence(seq, hash, false)
	checkCoverage(seq-2, seq, seq-1)
	svc.recordValidatedPersistence(seq, token, true)
	svc.invalidateCompleteLedgerHash(seq, other)
	checkCoverage(seq-2, seq, seq)
	svc.invalidateCompleteLedgerHash(seq, hash)
	checkCoverage(seq, seq-1, seq)

	token = svc.trackValidatedPersistence(seq, hash, false)
	svc.recordValidatedPersistence(seq, token, true)
	checkCoverage(seq-2, seq, seq)
	svc.mu.Lock()
	svc.historyComponent.mu.Lock()
	svc.evictOldHistoryLocked(seq + 1)
	svc.historyComponent.mu.Unlock()
	svc.mu.Unlock()
	checkCoverage(seq, seq-1, seq)
}

func TestEvictionKeepsPendingIndexedHistory(t *testing.T) {
	const seq = 513
	cfg := DefaultConfig()
	cfg.LedgerCacheSize = 1
	cfg.RelationalDB = newTestRepositories(t, t.Context())
	svc, err := New(cfg)
	require.NoError(t, err)
	seedCompleteLedgers(t, svc, seq-2, seq+1)
	svc.havePublished = true
	svc.publishedLedgerSeq = seq + 1
	state := shamap.New(shamap.TypeState)
	majority, empty := replayMajorityEntries(t)
	key := keylet.Amendments().Key
	require.NoError(t, state.Put(key, majority))
	require.NoError(t, state.Put(key, empty))
	hash := [32]byte{1}
	l := replayAdmissionLedger(t, seq, hash, [32]byte{}, state, shamap.New(shamap.TypeTransaction))
	require.NoError(t, l.SetValidated())
	svc.putHistoryLocked(l)

	// Hold the FIFO until the successor is published and the tree evicted.
	svc.persistStarted = true
	svc.enqueueValidatedHistoryPersist(l)
	require.Len(t, svc.persistQueue, 1)
	job := svc.persistQueue[0]
	svc.persistQueue = nil
	svc.persistStarted = false
	svc.evictOldHistoryLocked(seq + 1)
	require.Nil(t, svc.historyComponent.ledgerBySequence(seq))
	require.False(t, job.canceled.Load())
	info := svc.GetServerInfo()
	require.Equal(t, "511-512,514", info.CompleteLedgers)
	require.EqualValues(t, 511, info.ValidatedRangeMin)
	require.EqualValues(t, 512, info.ValidatedRangeMax)
	svc.runPersistJob(job)
	info = svc.GetServerInfo()
	require.Equal(t, "511-512,514", info.CompleteLedgers)
	require.EqualValues(t, 511, info.ValidatedRangeMin)
	require.EqualValues(t, 514, info.ValidatedRangeMax)
	require.False(t, svc.HasCompleteLedgerHash(seq, hash))
	require.False(t, svc.hasDurableCompleteLedger(l))
	prev, ok := svc.CompleteLedgerBelow(seq + 1)
	require.True(t, ok)
	require.EqualValues(t, seq, prev)

	svc.invalidateCompleteLedgerHash(seq, [32]byte{2})
	require.Equal(t, "511-512,514", svc.completeLedgersString())
	require.EqualValues(t, 511, svc.GetServerInfo().ValidatedRangeMin)
	svc.invalidateCompleteLedgerHash(seq, hash)
	require.Equal(t, "511-512,514", svc.completeLedgersString())
	require.EqualValues(t, 514, svc.GetServerInfo().ValidatedRangeMin)
	token := svc.trackValidatedPersistence(seq, hash, false)
	svc.recordValidatedPersistence(seq, token, false)
	require.Equal(t, "511-512,514", svc.completeLedgersString())
	token = svc.trackValidatedPersistence(seq, hash, false)
	svc.clampCompleteLedgers(seq + 1)
	svc.recordValidatedPersistence(seq, token, true)
	require.Equal(t, "514", svc.completeLedgersString())
}
