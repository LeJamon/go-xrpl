package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/stretchr/testify/require"
)

func TestCanonicalResidentAncestorReadsValidatedWithoutMutatingCandidate(t *testing.T) {
	blob, txHash := startupPaymentBlob(t, "validated-resident-ancestor", 1)
	svc := newConsensusParentGuardService(t)
	network := newConsensusParentGuardService(t)
	chain := closeLedgersForTest(t, network, 20*time.Second, [][]byte{blob}, nil, nil, nil)
	predecessor := chain[0]
	tip := chain[len(chain)-1]

	svc.historyComponent.mu.Lock()
	svc.putHistoryLocked(predecessor)
	svc.indexTxLocked(txHash, predecessor.Sequence())
	svc.historyComponent.mu.Unlock()
	require.False(t, predecessor.IsValidated())
	promoteStoredForTest(t, svc, tip)

	bySequence, err := svc.GetLedgerBySequence(predecessor.Sequence())
	require.NoError(t, err)
	require.True(t, bySequence.IsValidated())
	require.NotSame(t, predecessor, bySequence)
	require.False(t, predecessor.IsValidated())

	byHash, err := svc.GetLedgerByHash(predecessor.Hash())
	require.NoError(t, err)
	require.True(t, byHash.IsValidated())
	require.NotSame(t, predecessor, byHash)
	require.False(t, predecessor.IsValidated())

	txResult, err := svc.GetTransaction(txHash)
	require.NoError(t, err)
	require.True(t, txResult.Validated)
	require.Equal(t, predecessor.Sequence(), txResult.LedgerIndex)
	require.False(t, predecessor.IsValidated())
}

func TestHistoricalSkipListProvesResidentAncestorForReads(t *testing.T) {
	svc := newDeepHistoryService(t)
	network := newConsensusParentGuardService(t)
	chain := closeLedgersForTest(t, network, 20*time.Second, make([][][]byte, 520)...)
	var predecessor *ledger.Ledger
	for _, candidate := range chain {
		if candidate.Sequence() == 256 {
			predecessor = candidate
			break
		}
	}
	require.NotNil(t, predecessor)
	tip := chain[len(chain)-1]

	svc.historyComponent.mu.Lock()
	svc.putHistoryLocked(predecessor)
	svc.historyComponent.mu.Unlock()
	require.False(t, predecessor.IsValidated())
	promoteStoredForTest(t, svc, tip)

	got, err := svc.GetLedgerBySequence(predecessor.Sequence())
	require.NoError(t, err)
	require.Equal(t, predecessor.Hash(), got.Hash())
	require.True(t, got.IsValidated())
	require.False(t, predecessor.IsValidated())
}

func TestLedgerIndexAboveValidatedServesOnlyClosedAndOpen(t *testing.T) {
	for _, tc := range []struct {
		name      string
		validated bool
	}{
		{name: "validated tip", validated: true},
		{name: "no validated ledger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newConsensusParentGuardService(t)
			first := closeConsensusLedger(t, svc)
			if tc.validated {
				svc.SetValidatedLedger(first.Sequence(), first.Hash())
			}
			between := closeConsensusLedger(t, svc)
			closed := closeConsensusLedger(t, svc)

			_, err := svc.GetLedgerBySequence(between.Sequence())
			require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
			byHash, err := svc.GetLedgerByHash(between.Hash())
			require.NoError(t, err)
			require.Same(t, between, byHash)

			got, err := svc.GetLedgerBySequence(closed.Sequence())
			require.NoError(t, err)
			require.Same(t, closed, got)
			got, err = svc.GetLedgerBySequence(closed.Sequence() + 1)
			require.NoError(t, err)
			require.True(t, got.IsOpen())

			svc.SetValidatedLedger(closed.Sequence(), closed.Hash())
			got, err = svc.GetLedgerBySequence(between.Sequence())
			require.NoError(t, err)
			require.Equal(t, between.Hash(), got.Hash())
			require.True(t, got.IsValidated())
		})
	}
}

type failingReadFamily struct {
	*backend.NodeStore
	failure error
	armed   atomic.Bool
}

func (f *failingReadFamily) FetchWithPolicy(ctx context.Context, hash [32]byte, policy shamap.ReadPolicy) ([]byte, error) {
	if f.armed.Load() {
		return nil, f.failure
	}
	return f.NodeStore.FetchWithPolicy(ctx, hash, policy)
}

func TestLedgerIndexSurvivesUnreadableSkipList(t *testing.T) {
	db := newTestNodeStore(t, 10_000)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	family := &failingReadFamily{
		NodeStore: backend.New(db, backend.NodeStoreOptions{CleanCacheBytes: 1}),
		failure:   errors.New("injected read failure"),
	}
	cfg := DefaultConfig()
	cfg.NodeStore = db
	cfg.SHAMapFamily = family
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	for range 4 {
		_, err := svc.AcceptLedger(t.Context())
		require.NoError(t, err)
	}
	svc.FlushPersists()
	tip := svc.GetValidatedLedger()
	family.armed.Store(true)
	_, _, err = tip.HashOfSeqContext(t.Context(), tip.Sequence()-2)
	require.ErrorIs(t, err, family.failure)

	got, err := svc.GetLedgerBySequence(tip.Sequence() - 2)
	require.NoError(t, err)
	require.Equal(t, tip.Sequence()-2, got.Sequence())
	require.True(t, got.IsValidated())

	svc.historyComponent.mu.Lock()
	svc.deleteHistoryLocked(tip.Sequence() - 2)
	svc.historyComponent.mu.Unlock()
	svc.invalidateCompleteLedgerHash(got.Sequence(), got.Hash())
	_, err = svc.GetLedgerBySequence(tip.Sequence() - 2)
	require.ErrorIs(t, err, family.failure)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = svc.GetLedgerBySequenceContext(ctx, tip.Sequence()-2)
	require.ErrorIs(t, err, context.Canceled)
}
