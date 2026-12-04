package inbound

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound/inboundtest"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func TestReplayerPrepareReplayResponseClassifiesCheapMalformedBeforePressure(t *testing.T) {
	budget := shamap.NewAcquisitionBudget(1)
	replayer := NewReplayer(nil, nil, 1)
	replayer.SetMemoryBudget(budget)

	prepared, err := replayer.PrepareReplayResponse(t.Context(), &message.ReplayDeltaResponse{
		LedgerHash: []byte{1},
	})
	require.Nil(t, prepared)
	require.ErrorIs(t, err, ErrReplayMalformed)
	require.Zero(t, budget.Snapshot().Used)
}

func TestReplayerPrepareReplayResponsePressureIsRetryable(t *testing.T) {
	parent := makeGenesisLedger(t)
	blob, txID := makeTxWithMetaBlob(t, inboundtest.AccountSetBytes(t, 1), 0)
	resp, _ := buildDeltaResponse(t, parent, [][]byte{blob}, [][32]byte{txID})

	budget := shamap.NewAcquisitionBudget(replayDeltaResponseBytes(resp) - 1)
	replayer := NewReplayer(nil, nil, 1)
	replayer.SetMemoryBudget(budget)
	prepared, err := replayer.PrepareReplayResponse(t.Context(), resp)
	require.Nil(t, prepared)
	var pressure *ReplayMemoryError
	require.ErrorAs(t, err, &pressure)
	require.ErrorIs(t, err, ErrReplayMemory)
	require.Zero(t, budget.Snapshot().Used)
}

func TestReplayerApplyReplayResponseTransfersReservationOnce(t *testing.T) {
	parent := makeGenesisLedger(t)
	blob, txID := makeTxWithMetaBlob(t, inboundtest.AccountSetBytes(t, 1), 0)
	resp, hash := buildDeltaResponse(t, parent, [][]byte{blob}, [][32]byte{txID})
	extra := replayDeltaResponseBytes(resp)
	budget := shamap.NewAcquisitionBudget(replayDeltaAdmissionBytes + extra)
	replayer := NewReplayer(nil, nil, 1)
	replayer.SetMemoryBudget(budget)
	replay, err := replayer.Acquire(hash, 7, parent)
	require.NoError(t, err)

	prepared, err := replayer.PrepareReplayResponse(t.Context(), resp)
	require.NoError(t, err)
	_, err = replayer.ApplyReplayResponse(7, replay, resp, prepared, nil)
	require.NoError(t, err)
	require.Equal(t, StateReplayReady, replay.State())
	require.Equal(t, replayDeltaAdmissionBytes+extra, budget.Snapshot().Used)
	prepared.Release()
	require.Equal(t, replayDeltaAdmissionBytes+extra, budget.Snapshot().Used)

	replayer.Complete(replay.Hash())
	require.Zero(t, budget.Snapshot().Used)
}

func TestReplayerApplyReplayResponseRejectsReplacedOwner(t *testing.T) {
	parent := makeGenesisLedger(t)
	blob, txID := makeTxWithMetaBlob(t, inboundtest.AccountSetBytes(t, 1), 0)
	resp, hash := buildDeltaResponse(t, parent, [][]byte{blob}, [][32]byte{txID})
	replayer := NewReplayer(nil, nil, 2)
	old, err := replayer.Acquire(hash, 7, parent)
	require.NoError(t, err)
	prepared, err := replayer.PrepareReplayResponse(t.Context(), resp)
	require.NoError(t, err)

	generation := replayer.Generation()
	require.Same(t, old, replayer.FindAt(hash, generation))
	replayer.Abandon(hash)
	current, err := replayer.Acquire(hash, 7, parent)
	require.NoError(t, err)
	require.Nil(t, replayer.FindAt(hash, generation))
	got, err := replayer.ApplyReplayResponse(7, old, resp, prepared, nil)
	require.Nil(t, got)
	require.ErrorIs(t, err, ErrNoMatchingAcquisition)
	require.Equal(t, StateWantBase, current.State())
	replayer.Complete(current.Hash())
}

func TestReplayerApplyReplayResponseDoesNotConsumePreparedTwice(t *testing.T) {
	parent := makeGenesisLedger(t)
	blob, txID := makeTxWithMetaBlob(t, inboundtest.AccountSetBytes(t, 1), 0)
	resp, hash := buildDeltaResponse(t, parent, [][]byte{blob}, [][32]byte{txID})
	replayer := NewReplayer(nil, nil, 1)
	replay, err := replayer.Acquire(hash, 7, parent)
	require.NoError(t, err)
	prepared, err := replayer.PrepareReplayResponse(t.Context(), resp)
	require.NoError(t, err)

	_, err = replayer.ApplyReplayResponse(7, replay, resp, prepared, nil)
	require.NoError(t, err)
	_, err = replayer.ApplyReplayResponse(7, replay, resp, prepared, nil)
	require.ErrorIs(t, err, ErrReplayResponseConsumed)
	require.False(t, errors.Is(replay.Err(), ErrReplayResponseConsumed))
	replayer.Complete(hash)
}
