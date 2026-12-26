package service

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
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
