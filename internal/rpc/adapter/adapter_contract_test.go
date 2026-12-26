package adapter

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestAdapterLedgerSelectionPropagatesStorageErrors(t *testing.T) {
	errStorage := errors.New("storage")
	adapter := NewLedgerServiceAdapter(&fakeBackend{err: errStorage})
	_, err := adapter.GetLedgerBySequence(999)
	require.ErrorIs(t, err, errStorage)
	_, err = adapter.GetLedgerByHash([32]byte{1})
	require.ErrorIs(t, err, errStorage)
	_, err = adapter.GetLedgerByHashContext(t.Context(), [32]byte{2})
	require.ErrorIs(t, err, errStorage)
}

func TestAdapterOpenLedgerViewReturnsSnapshot(t *testing.T) {
	view, reader, err := NewLedgerServiceAdapter(newStandaloneService(t)).GetOpenLedgerView()
	require.NoError(t, err)
	require.NotNil(t, view)
	require.NotNil(t, view.Rules())
	require.NotZero(t, view.LedgerSeq())
	require.Equal(t, view.LedgerSeq(), reader.Sequence())
	require.False(t, reader.IsClosed())
}

func TestAdapterPinnedLedgerViewSurvivesOpenLedgerAdvance(t *testing.T) {
	svc := newStandaloneService(t)
	adapter := NewLedgerServiceAdapter(svc)
	view, reader, err := adapter.GetOpenLedgerView()
	require.NoError(t, err)

	queryCtx := types.WithLedgerView(t.Context(), view, reader.IsValidated())
	_, err = svc.AcceptLedger(t.Context())
	require.NoError(t, err)

	result, err := adapter.GetLedgerData(queryCtx, "current", 1, "")
	require.NoError(t, err)
	require.Equal(t, reader.Sequence(), result.LedgerIndex)
}
