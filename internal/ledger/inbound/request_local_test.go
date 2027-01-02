package inbound

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/stretchr/testify/require"
)

func TestTrackerLocalProbeReservesHashUntilCanceled(t *testing.T) {
	tracker := NewTracker()
	hash := [32]byte{0x42}
	entered := make(chan *Ledger)
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _, err := tracker.RequestLocal(hash, 0, func() *Ledger {
			return NewGeneric(hash, 0, 0, nil)
		}, nil, func(l *Ledger) (*ledger.Ledger, error) {
			entered <- l
			<-ctx.Done()
			return nil, ctx.Err()
		})
		done <- err
	}()
	l := <-entered
	late := l.Now().Add(time.Hour)
	require.False(t, l.TimerDue(late))
	require.Equal(t, TimerNone, l.OnTimer(late))
	require.False(t, l.AddPeer(7))
	joined, ok := tracker.Request(hash, 2, nil, nil)
	require.True(t, ok)
	require.Equal(t, joined, tracker.RPCInfo()["2"])
	require.Same(t, l, tracker.Find(hash))
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Nil(t, tracker.Find(hash))
	require.Empty(t, tracker.RPCInfo())
}

func TestTrackerLocalProbeStoppedBeforePeerStart(t *testing.T) {
	tracker := NewTracker()
	hash := [32]byte{0x42}
	got, progress, err := tracker.RequestLocal(hash, 0, func() *Ledger {
		return NewGeneric(hash, 0, 0, nil)
	}, func(*Ledger) {
		t.Fatal("started peer fetch after shutdown")
	}, func(l *Ledger) (*ledger.Ledger, error) {
		require.Equal(t, []*Ledger{l}, tracker.Stop())
		return nil, nil
	})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Nil(t, progress)
	require.Empty(t, tracker.RPCInfo())
}
