package adaptor

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func latencyNetwork(latencies map[uint64]time.Duration) *fakeNetwork {
	return &fakeNetwork{peerLatency: func(peerID uint64) (time.Duration, bool) {
		latency, ok := latencies[peerID]
		return latency, ok
	}}
}

func TestReplayHeadTailRecoversFromSilentOrPartialPeer(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "silent"
		if partial {
			name = "partial"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRouterFixture(t, withReplaySupport())
				t.Cleanup(f.svc.Stop)
				ledger, replies := newLedgerNodeChargeAcquisition(t, f.router, true)
				net := latencyNetwork(map[uint64]time.Duration{
					7: time.Second, 8: 20 * time.Millisecond, 9: 100 * time.Millisecond,
				})
				c := f.router.catchupReplay
				c.acquisition = net
				ledger.AddPeer(8)
				ledger.AddPeer(9)
				c.standardReplay = standardReplayPipeline{
					phase: standardReplayPivotReady, anchorSeq: ledger.Seq() - 1,
					entries: map[uint32]*standardReplayEntry{
						ledger.Seq(): {seq: ledger.Seq(), hash: ledger.Hash(), acquisition: ledger, requestedAt: time.Now()},
					},
				}
				plan, err := ledger.PlanMissingReplyRequestsContext(t.Context(), []uint64{7})
				require.NoError(t, err)
				require.Len(t, plan.Requests, 1)
				require.False(t, c.sendMissingReplyRequest(ledger, plan.Requests[0]))
				if partial {
					_, err = ledger.ApplyMissingReplyContext(t.Context(), 7, true, replies[:1])
					require.NoError(t, err)
					plan, err = ledger.PlanMissingReplyRequestsContext(t.Context(), []uint64{7})
					require.NoError(t, err)
					require.Len(t, plan.Requests, 1)
					require.False(t, c.sendMissingReplyRequest(ledger, plan.Requests[0]))
					replies = replies[1:]
				}
				before := net.count("RequestTransactionNodes")
				c.retryReplayHeadTail(time.Now())
				require.Equal(t, before, net.count("RequestTransactionNodes"))
				time.Sleep(time.Second)
				c.retryInboundLedgerAcquisitions(time.Now())
				require.Equal(t, before, net.count("RequestTransactionNodes"), "the ordinary retry timer has not fired")
				c.standardReplay.phase = standardReplayAcquiringPivot
				c.retryReplayHeadTail(time.Now())
				require.Equal(t, before, net.count("RequestTransactionNodes"), "a missing parent must not enable head hedging")
				c.standardReplay.phase = standardReplayPivotReady
				c.standardReplay.anchorSeq--
				c.retryReplayHeadTail(time.Now())
				require.Equal(t, before, net.count("RequestTransactionNodes"), "future entries must not hedge")
				c.standardReplay.anchorSeq++
				c.retryReplayHeadTail(time.Now())
				require.Equal(t, before+1, net.count("RequestTransactionNodes"))
				require.Equal(t, uint64(8), c.replayHeadDiagnostics.lastPeer)
				for range 10 {
					c.retryReplayHeadTail(time.Now())
				}
				require.Equal(t, before+1, net.count("RequestTransactionNodes"), "ticks must not amplify the hedge")
				result, err := ledger.ApplyMissingReplyContext(t.Context(), 8, true, replies)
				require.NoError(t, err)
				require.True(t, result.Complete)
				require.True(t, ledger.Snapshot().HaveState)
				require.True(t, ledger.Snapshot().HaveTransactions)
				require.True(t, ledger.TransactionOnly())
				late, err := ledger.ApplyMissingReplyContext(t.Context(), 7, true, replies)
				require.NoError(t, err)
				require.Zero(t, late.Useful)
				c.retryReplayHeadTail(time.Now())
				require.Equal(t, before+1, net.count("RequestTransactionNodes"))
			})
		})
	}
}

func TestReplayTailCandidatesPreferAvailableLowLatencyPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	t.Cleanup(f.svc.Stop)
	ledger, _ := newLedgerNodeChargeAcquisition(t, f.router, true)
	for _, peerID := range []uint64{8, 9, 10} {
		ledger.AddPeer(peerID)
	}
	c := f.router.catchupReplay
	c.acquisition = latencyNetwork(map[uint64]time.Duration{
		7: time.Second, 8: 20 * time.Millisecond, 9: 100 * time.Millisecond,
	})
	require.Equal(t, []uint64{8, 9, 10, 7}, c.replayTailCandidates(ledger, time.Now()))
	c.recordPeerAvailabilityMiss(8, ledger.Seq(), ledger.Hash(), message.ReplyErrorNoLedger, time.Now())
	require.Equal(t, []uint64{9, 10, 7}, c.replayTailCandidates(ledger, time.Now()))
}
