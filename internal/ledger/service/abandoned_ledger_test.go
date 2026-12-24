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
		held, err := svc.GetLedgerByHash(l.Hash())
		require.NoError(t, err)
		require.False(t, held.IsValidated())
	}

	storeLedgerForTest(t, svc, canonical)
	got, err := svc.GetLedgerBySequence(canonical.Sequence())
	require.NoError(t, err)
	require.Equal(t, canonical.Hash(), got.Hash())
	require.True(t, got.IsValidated())
	got, err = svc.GetLedgerBySequence(tip.Sequence())
	require.NoError(t, err)
	require.Equal(t, tip.Hash(), got.Hash())
}
