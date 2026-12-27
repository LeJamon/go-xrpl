package service

import (
	"testing"
	"time"

	appconfig "github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/stretchr/testify/require"
)

func TestDeepAbandonedHistoryDoesNotServeBySequenceOrTransaction(t *testing.T) {
	blob, txHash := startupPaymentBlob(t, "deep-abandoned-history", 1)
	network := newConsensusParentGuardService(t)
	canonical := closeLedgersForTest(t, network, 20*time.Second, make([][][]byte, 300)...)
	tip := canonical[len(canonical)-1]

	for name, installTip := range preferredTipInstalls {
		t.Run(name, func(t *testing.T) {
			svc := newDeepHistoryService(t)
			abandoned := closeLedgersForTest(t, svc, 10*time.Second, [][]byte{blob}, nil)
			installTip(t, svc, tip)
			seq := abandoned[0].Sequence()
			_, err := svc.AdoptedLedgerBySequence(seq)
			require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
			_, err = svc.GetLedgerBySequence(seq)
			require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
			held, err := svc.GetLedgerByHash(abandoned[0].Hash())
			require.NoError(t, err)
			require.False(t, held.IsValidated())
			_, err = svc.GetTransaction(txHash)
			require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
		})
	}

	t.Run("validated history rechecked after anchor arrives", func(t *testing.T) {
		svc := newDeepHistoryService(t)
		previous := closeLedgersForTest(t, svc, 10*time.Second, [][]byte{blob})[0]
		seq := previous.Sequence()
		svc.SetValidatedLedger(seq, previous.Hash())
		svc.FlushPersists()
		require.True(t, svc.HasCompleteLedgerHash(seq, previous.Hash()))
		promoteStoredForTest(t, svc, tip)

		held, err := svc.GetLedgerBySequence(seq)
		require.NoError(t, err)
		require.Equal(t, previous.Hash(), held.Hash())

		anchor := canonical[256-canonical[0].Sequence()]
		require.Equal(t, uint32(256), anchor.Sequence())
		storeLedgerForTest(t, svc, anchor)
		_, err = svc.GetLedgerBySequence(seq)
		require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
		_, err = svc.GetLedgerContext(t.Context(), seq)
		require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
		_, err = svc.GetTransaction(txHash)
		require.ErrorIs(t, err, svcerr.ErrTxnNotFound)

		storeLedgerForTest(t, svc, canonical[0])
		info, err := svc.GetLedgerContext(t.Context(), seq)
		require.NoError(t, err)
		require.Equal(t, canonical[0].Hash(), info.Hash)
	})
}

func newDeepHistoryService(t *testing.T) *Service {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Standalone = false
	cfg.LedgerCacheSize = appconfig.MaxLedgerCacheSize
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	return svc
}
