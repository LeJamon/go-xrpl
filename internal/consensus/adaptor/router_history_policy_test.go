package adaptor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
)

func TestHistoryWindowMinimum(t *testing.T) {
	for _, tc := range []struct{ tip, depth, want uint32 }{
		{1000, 256, 744}, {1001, 256, 745}, {255, 256, 1}, {256, 256, 1},
		{1, 256, 1}, {0, 256, 1}, {1000, 0, 1}, {1000, 1, 999},
		{1000, ^uint32(0), 1}, {^uint32(0), 256, ^uint32(0) - 256},
		{^uint32(0), ^uint32(0), 1},
	} {
		require.Equal(t, tc.want, historyWindowMinimum(tc.tip, tc.depth))
	}
}

func TestHistoryBackfillDisabledDoesNotDisableConsensusAcquisition(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(false, 256, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	tip := svc.GetValidatedLedgerIndex()
	historyHash := [32]byte{0xC1}
	trackCatchupPeer(r, 7, tip+10)
	r.catchupReplay.startHistoryBackfill(tip-1, historyHash, 7, 0)
	r.catchupReplay.onLedgerSwitched(tip+10, [32]byte{0xC2}, historyHash, tip)
	r.catchupReplay.armHistoryBackfill()
	require.Zero(t, r.catchupReplay.history.seq)
	require.Nil(t, r.catchupReplay.prepareHistoryAcquisition(tip-1, historyHash, 7))
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	require.True(t, r.catchupReplay.startLedgerAcquisition(tip+1, [32]byte{0xC3}, 7))
	require.NotZero(t, len(f.net.calls("RequestReplayDelta"))+len(f.net.calls("RequestLedgerBaseFromPeer")))
}

func TestHistoryBackfillWindowCancelsOnlyExpiredHistory(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 256, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	old := inbound.NewHistory([32]byte{1}, 743, 7, r.logger)
	keep := inbound.NewHistory([32]byte{2}, 744, 7, r.logger)
	consensus := inbound.New([32]byte{3}, 700, 7, r.logger)
	generic := inbound.NewGeneric([32]byte{4}, 700, 7, r.logger)
	for _, il := range []*inbound.Ledger{old, keep, consensus, generic} {
		r.catchupReplay.fetchTracker.Track(il)
	}
	r.catchupReplay.startHistoryBackfill(old.Seq(), old.Hash(), 7, 0)
	r.catchupReplay.pruneHistoryBackfill(1000)
	require.Nil(t, r.catchupReplay.fetchTracker.Find(old.Hash()))
	require.Zero(t, r.catchupReplay.history.seq)
	for _, il := range []*inbound.Ledger{keep, consensus, generic} {
		require.Same(t, il, r.catchupReplay.fetchTracker.Find(il.Hash()))
	}
	r.catchupReplay.pruneHistoryBackfill(1001)
	require.Nil(t, r.catchupReplay.fetchTracker.Find(keep.Hash()))
	require.Same(t, consensus, r.catchupReplay.fetchTracker.Find(consensus.Hash()))
	require.Same(t, generic, r.catchupReplay.fetchTracker.Find(generic.Hash()))
	// Local cancellation is not a peer failure / retry-suppression tombstone.
	require.NotContains(t, r.FetchInfo(), "743")
}

func TestHistoryBackfillWindowCancelsWorkerIO(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	defer svc.Stop()
	lane := newAcquisitionWorkLane(1)
	entered := make(chan struct{})
	lane.process = func(ctx context.Context, il *inbound.Ledger, _ []acquisitionWorkEvent) acquisitionWorkResult {
		close(entered)
		<-ctx.Done()
		return acquisitionWorkResult{ledger: il, err: ctx.Err()}
	}
	lane.start(t.Context())
	defer lane.stop()
	r.catchupReplay.acquisitionWork.Store(lane)
	il := inbound.NewHistory([32]byte{5}, 743, 7, r.logger)
	r.catchupReplay.fetchTracker.Track(il)
	require.True(t, lane.submit(il, acquisitionWorkEvent{kind: acquisitionWorkLocal}))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("history worker did not start")
	}
	r.catchupReplay.pruneHistoryBackfill(1000)
	select {
	case result := <-lane.results():
		require.ErrorIs(t, result.err, context.Canceled)
		close(result.ack)
	case <-time.After(time.Second):
		t.Fatal("expired history kept its disk traversal alive")
	}
	require.Nil(t, r.catchupReplay.fetchTracker.Find(il.Hash()))
}

func TestHistoryBackfillRespectsWindowAndOnlineFloor(t *testing.T) {
	svc := newTestService(t)
	defer svc.Stop()
	for svc.GetValidatedLedgerIndex() < 6 {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
	}
	floor := &settableFloor{}
	r := newRouterFixture(t, withService(svc), withReplaySupport(), withFloor(floor), withHistory(true, 3, false)).router // [3,6], history [3,5]
	require.False(t, r.catchupReplay.historySequenceAllowed(2))
	require.True(t, r.catchupReplay.historySequenceAllowed(3))
	require.True(t, r.catchupReplay.historySequenceAllowed(5))
	require.False(t, r.catchupReplay.historySequenceAllowed(6))
	floor.Store(5)
	require.False(t, r.catchupReplay.historySequenceAllowed(3))
	require.True(t, r.catchupReplay.historySequenceAllowed(5))
	for depth, allowed := range map[uint32]bool{0: false, 1: true} {
		r := newRouterFixture(t, withService(svc), withReplaySupport(), withFloor(floor), withHistory(true, depth, false)).router
		require.Equal(t, allowed, r.catchupReplay.historySequenceAllowed(5), "depth %d", depth)
	}
}

func TestHistoryBackfillLowTipAllowsEveryPriorLedger(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 256, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	for svc.GetValidatedLedgerIndex() < 3 {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
	}
	require.True(t, r.catchupReplay.historySequenceAllowed(1))
	require.True(t, r.catchupReplay.historySequenceAllowed(2))
	require.False(t, r.catchupReplay.historySequenceAllowed(3))
}

func TestHistoryBackfillDepthOneKeepsParentAndCancelsOlder(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 1, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	parent := inbound.NewHistory([32]byte{0x11}, 999, 7, r.logger)
	older := inbound.NewHistory([32]byte{0x12}, 998, 7, r.logger)
	for _, il := range []*inbound.Ledger{parent, older} {
		r.catchupReplay.fetchTracker.Track(il)
	}
	r.catchupReplay.startHistoryBackfill(parent.Seq(), parent.Hash(), 7, 0)
	r.catchupReplay.pruneHistoryBackfill(1000)
	require.Same(t, parent, r.catchupReplay.fetchTracker.Find(parent.Hash()))
	require.Nil(t, r.catchupReplay.fetchTracker.Find(older.Hash()))
	r.catchupReplay.historyMu.Lock()
	require.EqualValues(t, parent.Seq(), r.catchupReplay.history.seq)
	r.catchupReplay.historyMu.Unlock()
}

func TestHistoryBackfillMaxTipKeepsInclusiveBoundary(t *testing.T) {
	const depth = uint32(256)
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, depth, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	tip := ^uint32(0)
	minimum := tip - depth
	boundary := inbound.NewHistory([32]byte{0x21}, minimum, 7, r.logger)
	older := inbound.NewHistory([32]byte{0x22}, minimum-1, 7, r.logger)
	for _, il := range []*inbound.Ledger{boundary, older} {
		r.catchupReplay.fetchTracker.Track(il)
	}
	r.catchupReplay.startHistoryBackfill(boundary.Seq(), boundary.Hash(), 7, 0)
	r.catchupReplay.pruneHistoryBackfill(tip)
	require.Same(t, boundary, r.catchupReplay.fetchTracker.Find(boundary.Hash()))
	require.Nil(t, r.catchupReplay.fetchTracker.Find(older.Hash()))
}

func TestHistoryBackfillRestartSkipsCompleteLedgers(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 3, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	for svc.GetValidatedLedgerIndex() < 8 {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
	}
	trackCatchupPeer(r, 7, 8)
	r.catchupReplay.armHistoryBackfill()
	require.Zero(t, r.catchupReplay.history.seq, "all retained history is already complete")
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestHistoryBackfillLateResultCannotReviveDisabledWork(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(false, 256, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	il := inbound.NewHistory([32]byte{9}, 1, 7, r.logger)
	r.catchupReplay.fetchTracker.Track(il)
	r.catchupReplay.handleAcquisitionWorkResult(acquisitionWorkResult{ledger: il, yielded: true})
	require.Nil(t, r.catchupReplay.fetchTracker.Find(il.Hash()))
	r.catchupReplay.completeInboundLedgerReady(il) // stale completion must not reach Result/ingest
	require.Nil(t, r.catchupReplay.fetchTracker.Find(il.Hash()))
}

func TestHistoryBackfillNewestMissingFirst(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 3, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	for svc.GetValidatedLedgerIndex() < 6 {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
	}
	trackCatchupPeer(r, 7, 6)
	old := inbound.NewHistory([32]byte{0xA1}, 4, 7, r.logger)
	r.catchupReplay.fetchTracker.Track(old)
	newestHash := [32]byte{0xA2}
	r.catchupReplay.startHistoryBackfill(5, newestHash, 7, 0)
	r.catchupReplay.armHistoryBackfill()
	require.Nil(t, r.catchupReplay.fetchTracker.Find(old.Hash()), "newer gap must not wait for an older walk")
	require.NotNil(t, r.catchupReplay.fetchTracker.Find(newestHash))
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
	require.EqualValues(t, 5, f.net.calls("RequestLedgerBaseFromPeer")[0].seq)

	// Completion advances backward, while a late completion for the replaced
	// acquisition cannot change the current cursor.
	r.catchupReplay.completeHistoryBackfill(4, old.Hash(), [32]byte{0xA3}, 7)
	require.EqualValues(t, 5, r.catchupReplay.history.seq)
	r.catchupReplay.completeHistoryBackfill(5, newestHash, old.Hash(), 7)
	require.EqualValues(t, 4, r.catchupReplay.history.seq)
	require.Equal(t, old.Hash(), r.catchupReplay.history.hash)
}

func TestHistoryBackfillLocalSkipWorkIsBounded(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 256, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	for svc.GetValidatedLedgerIndex() < 40 {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
	}
	trackCatchupPeer(r, 7, 40)
	held, err := svc.GetLedgerBySequence(39)
	require.NoError(t, err)
	r.catchupReplay.startHistoryBackfill(39, held.Hash(), 0, 0)
	r.catchupReplay.armHistoryBackfill()
	require.EqualValues(t, 39-historySkipBudget, r.catchupReplay.history.seq)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	r.catchupReplay.armHistoryBackfill()
	require.EqualValues(t, 39-2*historySkipBudget, r.catchupReplay.history.seq)
	r.catchupReplay.armHistoryBackfill()
	require.Zero(t, r.catchupReplay.history.seq)
}

func TestHistoryBackfillOnlineDeleteRetainsGapsAboveCompleteLedgers(t *testing.T) {
	svc := newTestService(t)
	defer svc.Stop()
	for svc.GetValidatedLedgerIndex() < 10 {
		_, err := svc.AcceptLedger(context.Background())
		require.NoError(t, err)
	}
	tip := svc.GetValidatedLedgerIndex()
	floor := &settableFloor{}
	floor.Store(4)
	window := newRouterFixture(t, withService(svc), withReplaySupport(), withFloor(floor), withHistory(true, 3, false)).router // window [7,10)
	require.False(t, window.catchupReplay.historySequenceAllowed(5))
	r := newRouterFixture(t, withService(svc), withReplaySupport(), withFloor(floor), withHistory(true, 3, true)).router
	require.True(t, r.catchupReplay.historySequenceAllowed(5), "above minimumOnline and a completed ledger")
	require.False(t, r.catchupReplay.historySequenceAllowed(3), "below minimumOnline")
	floor.Store(1)
	require.True(t, r.catchupReplay.historySequenceAllowed(3))
	require.False(t, r.catchupReplay.historySequenceAllowed(1), "no completed ledger beneath")
	floor.Store(0)
	require.False(t, r.catchupReplay.historySequenceAllowed(3), "unknown minimumOnline")

	floor.Store(4)
	for router, retained := range map[*Router]bool{r: true, window: false} {
		il := inbound.NewHistory([32]byte{0x31}, 5, 7, router.logger)
		router.catchupReplay.fetchTracker.Track(il)
		router.catchupReplay.pruneHistoryBackfill(tip)
		require.Equal(t, retained, router.catchupReplay.fetchTracker.Find(il.Hash()) == il)
	}
}

type settableFloor struct{ atomic.Uint32 }

func (f *settableFloor) MinimumOnline() uint32 { return f.Load() }
