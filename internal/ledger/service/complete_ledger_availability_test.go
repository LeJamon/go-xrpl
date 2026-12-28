package service

import (
	"testing"

	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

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

func TestResidentHistoryCoverageEndsOnInvalidationOrEviction(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LedgerCacheSize = 1
	svc, err := New(cfg)
	require.NoError(t, err)
	const seq = 513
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

	checkGap := func(want uint32) {
		t.Helper()
		missing, ok := svc.NewestMissingLedger(seq + 1)
		require.True(t, ok)
		require.Equal(t, want, missing)
		require.False(t, svc.HasCompleteLedger(seq))
	}
	other := [32]byte{2}
	token := svc.trackValidatedPersistence(seq, other, false)
	svc.recordValidatedPersistence(seq, token, true)
	checkGap(seq)
	token = svc.trackValidatedPersistence(seq, hash, false)
	checkGap(seq - 2)
	svc.recordValidatedPersistence(seq, token, true)
	svc.invalidateCompleteLedgerHash(seq, other)
	checkGap(seq - 2)
	svc.invalidateCompleteLedgerHash(seq, hash)
	checkGap(seq)

	token = svc.trackValidatedPersistence(seq, hash, false)
	svc.recordValidatedPersistence(seq, token, true)
	checkGap(seq - 2)
	svc.mu.Lock()
	svc.historyComponent.mu.Lock()
	svc.evictOldHistoryLocked(seq + 1)
	svc.historyComponent.mu.Unlock()
	svc.mu.Unlock()
	checkGap(seq)
}
