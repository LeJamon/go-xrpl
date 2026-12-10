package adaptor

import (
	"log/slog"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func replayDispatchTestMessage() *peermanagement.InboundMessage {
	return &peermanagement.InboundMessage{
		PeerID:  7,
		Type:    message.TypeReplayDeltaResponse,
		Payload: []byte{0xff},
	}
}

func TestReplayResponseWorkerBackpressureAndShutdown(t *testing.T) {
	c := &catchupReplayCoordinator{replayer: inbound.NewReplayer(slog.Default(), inbound.SystemClock, 1)}
	worker := newReplayResponseWorker(t.Context(), c)
	t.Cleanup(worker.stop)

	first := replayResponseJob{msg: replayDispatchTestMessage()}
	require.True(t, worker.submit(first))
	select {
	case <-worker.capacityWake():
	case <-time.After(progressTimeout):
		t.Fatal("worker did not dequeue the first response")
	}
	second := replayResponseJob{msg: replayDispatchTestMessage()}
	require.True(t, worker.submit(second))
	require.False(t, worker.canAccept())
	third := replayResponseJob{msg: replayDispatchTestMessage()}
	require.False(t, worker.submit(third))

	worker.stop()
	require.False(t, worker.submit(third))
	require.NoError(t, third.msg.Close())
	_, ok := <-worker.resultsChannel()
	require.False(t, ok)
}

func TestReplayResponseWorkerClassifiesAfterMemoryRelease(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	c := f.router.catchupReplay
	const capacity = 1 << 20
	budget := shamap.NewAcquisitionBudget(capacity)
	require.NoError(t, c.setAcquisitionMemoryBudgetValue(budget))
	require.True(t, budget.TryReserveReplayProcessing(capacity))
	worker := newReplayResponseWorker(t.Context(), c)
	t.Cleanup(worker.stop)
	resp, _, _ := buildEmptyClosedSuccessorResponse(t, f.svc)
	// The leaf meets the 48-byte wire minimum but is not a transaction.
	resp.Transactions = [][]byte{make([]byte, 48)}
	job := replayResponseJob{msg: &peermanagement.InboundMessage{PeerID: 7, Type: message.TypeReplayDeltaResponse, Payload: encodePayload(t, resp)}}
	require.True(t, worker.submit(job))
	select {
	case <-worker.capacityWake():
	case <-time.After(progressTimeout):
		t.Fatal("worker did not take ownership")
	}
	select {
	case <-worker.resultsChannel():
		t.Fatal("response verified without processing admission")
	default:
	}
	budget.ReleaseReplayProcessing(capacity)
	select {
	case result := <-worker.resultsChannel():
		require.ErrorIs(t, result.verifyErr, inbound.ErrReplayMalformed)
		f.router.handleReplayResponseResult(result)
	case <-time.After(progressTimeout):
		t.Fatal("worker did not resume after processing memory became available")
	}
	require.Equal(t, []netCall{{method: "IncPeerBadData", peer: 7, reason: "replay-delta-malformed"}}, f.net.calls("IncPeerBadData"))
	require.Zero(t, budget.Snapshot().Used)
}
