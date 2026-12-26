package service

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/stretchr/testify/require"
)

func TestDeepAbandonedHistoryDoesNotServeBySequenceOrTransaction(t *testing.T) {
	blob, txHash := startupPaymentBlob(t, "deep-abandoned-history", 1)
	svc := newDeepHistoryService(t)
	network := newConsensusParentGuardService(t)
	abandoned := closeLedgersForTest(t, svc, 10*time.Second, [][]byte{blob}, nil)
	canonical := closeLedgersForTest(t, network, 20*time.Second, make([][][]byte, 300)...)
	tip := canonical[len(canonical)-1]

	promoteStoredForTest(t, svc, tip)

	_, err := svc.GetLedgerBySequence(abandoned[0].Sequence())
	require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
	held, err := svc.GetLedgerByHash(abandoned[0].Hash())
	require.NoError(t, err)
	require.False(t, held.IsValidated())
	_, err = svc.GetTransaction(txHash)
	require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
}

func newDeepHistoryService(t *testing.T) *Service {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Standalone = false
	cfg.LedgerCacheSize = 512
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	return svc
}
