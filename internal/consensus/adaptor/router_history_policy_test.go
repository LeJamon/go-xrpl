package adaptor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
)

func TestHistoryBackfillDisabledDoesNotDisableConsensusAcquisition(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(false, 256, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	tip := svc.GetValidatedLedgerIndex()
	historyHash := [32]byte{0xC1}
	trackCatchupPeer(r, 7, tip+10)
	r.catchupReplay.historyBackfill.Start(tip-1, historyHash, 7, 0)
	r.catchupReplay.onLedgerSwitched(tip+10, [32]byte{0xC2}, historyHash, tip)
	r.catchupReplay.armHistoryBackfill()
	require.Zero(t, r.catchupReplay.historyBackfill.Next().target.seq)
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
	r.catchupReplay.historyBackfill.Start(old.Seq(), old.Hash(), 7, 0)
	r.catchupReplay.pruneHistoryBackfill(1000)
	require.Nil(t, r.catchupReplay.fetchTracker.Find(old.Hash()))
	require.Zero(t, r.catchupReplay.historyBackfill.Next().target.seq)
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

func TestHistoryBackfillDepthOneKeepsParentAndCancelsOlder(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withHistory(true, 1, false))
	r, svc := f.router, f.svc
	defer svc.Stop()
	parent := inbound.NewHistory([32]byte{0x11}, 999, 7, r.logger)
	older := inbound.NewHistory([32]byte{0x12}, 998, 7, r.logger)
	for _, il := range []*inbound.Ledger{parent, older} {
		r.catchupReplay.fetchTracker.Track(il)
	}
	r.catchupReplay.historyBackfill.Start(parent.Seq(), parent.Hash(), 7, 0)
	r.catchupReplay.pruneHistoryBackfill(1000)
	require.Same(t, parent, r.catchupReplay.fetchTracker.Find(parent.Hash()))
	require.Nil(t, r.catchupReplay.fetchTracker.Find(older.Hash()))
	require.EqualValues(t, parent.Seq(), r.catchupReplay.historyBackfill.Next().target.seq)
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
	r.catchupReplay.historyBackfill.Start(boundary.Seq(), boundary.Hash(), 7, 0)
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
	require.Zero(t, r.catchupReplay.historyBackfill.Next().target.seq, "all retained history is already complete")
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
	r.catchupReplay.historyBackfill.Start(5, newestHash, 7, 0)
	r.catchupReplay.armHistoryBackfill()
	require.Nil(t, r.catchupReplay.fetchTracker.Find(old.Hash()), "newer gap must not wait for an older walk")
	require.NotNil(t, r.catchupReplay.fetchTracker.Find(newestHash))
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
	require.EqualValues(t, 5, f.net.calls("RequestLedgerBaseFromPeer")[0].seq)

	// Completion advances backward, while a late completion for the replaced
	// acquisition cannot change the current cursor.
	r.catchupReplay.historyBackfill.Complete(4, old.Hash(), [32]byte{0xA3}, 7)
	require.EqualValues(t, 5, r.catchupReplay.historyBackfill.Next().target.seq)
	r.catchupReplay.historyBackfill.Complete(5, newestHash, old.Hash(), 7)
	require.EqualValues(t, 4, r.catchupReplay.historyBackfill.Next().target.seq)
	require.Equal(t, old.Hash(), r.catchupReplay.historyBackfill.Next().target.hash)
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
	r.catchupReplay.historyBackfill.Start(39, held.Hash(), 0, 0)
	r.catchupReplay.armHistoryBackfill()
	require.EqualValues(t, 39-historySkipBudget, r.catchupReplay.historyBackfill.Next().target.seq)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	r.catchupReplay.armHistoryBackfill()
	require.EqualValues(t, 39-2*historySkipBudget, r.catchupReplay.historyBackfill.Next().target.seq)
	r.catchupReplay.armHistoryBackfill()
	require.Zero(t, r.catchupReplay.historyBackfill.Next().target.seq)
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
	r := newRouterFixture(t, withService(svc), withReplaySupport(), withFloor(floor), withHistory(true, 3, true)).router
	for router, retained := range map[*Router]bool{r: true, window: false} {
		il := inbound.NewHistory([32]byte{0x31}, 5, 7, router.logger)
		router.catchupReplay.fetchTracker.Track(il)
		router.catchupReplay.pruneHistoryBackfill(tip)
		require.Equal(t, retained, router.catchupReplay.fetchTracker.Find(il.Hash()) == il)
	}
}

type settableFloor struct{ atomic.Uint32 }

func (f *settableFloor) MinimumOnline() uint32 { return f.Load() }
