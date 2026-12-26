package service

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/stretchr/testify/require"
)

func closeLedgersForTest(t *testing.T, svc *Service, interval time.Duration, txBlobs ...[][]byte) []*ledger.Ledger {
	t.Helper()
	closed := make([]*ledger.Ledger, 0, len(txBlobs))
	for _, blobs := range txBlobs {
		parent := svc.GetClosedLedger()
		_, err := svc.AcceptConsensusResult(t.Context(), parent, blobs, nil, parent.CloseTime().Add(interval), true)
		require.NoError(t, err)
		closed = append(closed, svc.GetClosedLedger())
	}
	return closed
}

func storeLedgerForTest(t *testing.T, svc *Service, l *ledger.Ledger) {
	t.Helper()
	stateMap, err := l.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := l.TxMapSnapshot()
	require.NoError(t, err)
	h := l.Header()
	require.NoError(t, svc.StoreLedgerWithState(t.Context(), &h, stateMap, txMap))
}

func TestGetLedgerBySequenceFollowsValidatedChain(t *testing.T) {
	svc := newConsensusParentGuardService(t)
	network := newConsensusParentGuardService(t)
	fork := closeLedgersForTest(t, svc, 10*time.Second, nil)[0]
	chain := closeLedgersForTest(t, network, 20*time.Second, nil, nil, nil, nil)
	canonical, tip := chain[0], chain[3]
	require.Equal(t, canonical.Sequence(), fork.Sequence())
	require.NotEqual(t, canonical.Hash(), fork.Hash())

	storeLedgerForTest(t, svc, tip)
	svc.PromoteStoredValidatedLedgerAt(tip.Sequence(), tip.Hash(), time.Time{})
	require.Equal(t, tip.Hash(), svc.GetValidatedLedger().Hash())
	abandoned := append([]*ledger.Ledger{fork}, closeLedgersForTest(t, svc, 10*time.Second, nil, nil)...)
	for _, l := range abandoned {
		_, err := svc.GetLedgerBySequence(l.Sequence())
		require.ErrorIs(t, err, svcerr.ErrLedgerNotFound, "sequence %d", l.Sequence())
		_, err = svc.GetLedgerContext(t.Context(), l.Sequence())
		require.ErrorIs(t, err, svcerr.ErrLedgerNotFound, "sequence %d", l.Sequence())
		held, err := svc.GetLedgerByHash(l.Hash())
		require.NoError(t, err)
		require.False(t, held.IsValidated())
	}

	storeLedgerForTest(t, svc, canonical)
	got, err := svc.GetLedgerBySequence(canonical.Sequence())
	require.NoError(t, err)
	require.Equal(t, canonical.Hash(), got.Hash())
	require.True(t, got.IsValidated())
	info, err := svc.GetLedgerContext(t.Context(), canonical.Sequence())
	require.NoError(t, err)
	require.Equal(t, canonical.Hash(), info.Hash)
	got, err = svc.GetLedgerBySequence(tip.Sequence())
	require.NoError(t, err)
	require.Equal(t, tip.Hash(), got.Hash())
}

func promoteStoredForTest(t *testing.T, svc *Service, tip *ledger.Ledger) {
	t.Helper()
	storeLedgerForTest(t, svc, tip)
	svc.PromoteStoredValidatedLedgerAt(tip.Sequence(), tip.Hash(), time.Time{})
	require.Equal(t, tip.Hash(), svc.GetValidatedLedger().Hash())
}

func switchToPreferredForTest(t *testing.T, svc *Service, tip *ledger.Ledger) {
	t.Helper()
	require.NoError(t, svc.SwitchToPreferredLedger(tip))
	require.Equal(t, tip.Hash(), svc.GetClosedLedger().Hash())
}

var preferredTipInstalls = map[string]func(*testing.T, *Service, *ledger.Ledger){
	"switch":    switchToPreferredForTest,
	"promotion": promoteStoredForTest,
}

func TestPreferredTipInvalidatesAbandonedChain(t *testing.T) {
	blob, txHash := startupPaymentBlob(t, "abandoned-chain", 1)
	for name, installTip := range preferredTipInstalls {
		for tipName, length := range map[string]int{"adjacent": 4, "ahead": 7} {
			t.Run(name+"/"+tipName, func(t *testing.T) {
				svc := newConsensusParentGuardService(t)
				network := newConsensusParentGuardService(t)
				ancestor := svc.GetClosedLedger()
				abandoned := closeLedgersForTest(t, svc, 10*time.Second, [][]byte{blob}, nil, nil)
				result, err := svc.GetTransaction(txHash)
				require.NoError(t, err)
				require.Equal(t, abandoned[0].Sequence(), result.LedgerIndex)
				chain := closeLedgersForTest(t, network, 20*time.Second, make([][][]byte, length)...)

				installTip(t, svc, chain[length-1])

				for _, l := range abandoned {
					_, err := svc.AdoptedLedgerBySequence(l.Sequence())
					require.ErrorIs(t, err, svcerr.ErrLedgerNotFound, "sequence %d", l.Sequence())
					held, ok := svc.GetCachedLedgerByHash(l.Hash())
					require.True(t, ok)
					require.Equal(t, l.Hash(), held.Hash())
				}
				_, err = svc.GetTransaction(txHash)
				require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
				kept, err := svc.AdoptedLedgerBySequence(ancestor.Sequence())
				require.NoError(t, err)
				require.Equal(t, ancestor.Hash(), kept.Hash())
			})
		}
	}
}

func TestPreferredTipInvalidatesLedgersClosedAfterPromotion(t *testing.T) {
	blob, txHash := startupPaymentBlob(t, "abandoned-chain", 1)
	for name, installTip := range preferredTipInstalls {
		t.Run(name, func(t *testing.T) {
			svc := newConsensusParentGuardService(t)
			network := newConsensusParentGuardService(t)
			closeLedgersForTest(t, svc, 10*time.Second, nil)
			chain := closeLedgersForTest(t, network, 20*time.Second, make([][][]byte, 8)...)
			promoted, tip := chain[4], chain[7]
			promoteStoredForTest(t, svc, promoted)
			abandoned := closeLedgersForTest(t, svc, 10*time.Second, [][]byte{blob}, nil)
			_, err := svc.GetTransaction(txHash)
			require.ErrorIs(t, err, svcerr.ErrTxnNotFound)

			installTip(t, svc, tip)

			for _, l := range abandoned {
				_, err := svc.AdoptedLedgerBySequence(l.Sequence())
				require.ErrorIs(t, err, svcerr.ErrLedgerNotFound, "sequence %d", l.Sequence())
			}
			_, err = svc.GetTransaction(txHash)
			require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
			kept, err := svc.AdoptedLedgerBySequence(promoted.Sequence())
			require.NoError(t, err)
			require.Equal(t, promoted.Hash(), kept.Hash())
			require.True(t, svc.HasCompleteLedgerHash(promoted.Sequence(), promoted.Hash()))
		})
	}
}

func TestSwitchToPreferredLedgerInvalidatesDeepValidatedFork(t *testing.T) {
	svc := newConsensusParentGuardService(t)
	network := newConsensusParentGuardService(t)
	abandoned := closeLedgersForTest(t, svc, 10*time.Second, nil, nil)
	for _, l := range abandoned {
		svc.SetValidatedLedger(l.Sequence(), l.Hash())
		require.True(t, svc.HasCompleteLedgerHash(l.Sequence(), l.Hash()))
	}
	validated := svc.GetValidatedLedger()
	require.Equal(t, abandoned[1].Hash(), validated.Hash())
	svc.historyComponent.mu.Lock()
	svc.deleteHistoryLocked(abandoned[0].Sequence())
	svc.historyComponent.mu.Unlock()
	tip := closeLedgersForTest(t, network, 20*time.Second, nil, nil, nil, nil, nil)[4]

	require.NoError(t, svc.SwitchToPreferredLedger(tip))

	for _, l := range abandoned {
		require.False(t, svc.HasCompleteLedger(l.Sequence()), "sequence %d", l.Sequence())
	}
	require.Same(t, validated, svc.GetValidatedLedger())
}
