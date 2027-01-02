package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestPeerProposalCutoff(t *testing.T) {
	received := protocol.FromRippleTime(1)
	for _, tc := range []struct {
		now       time.Time
		freshness time.Duration
		stale     bool
	}{
		{protocol.FromRippleTime(19), 20 * time.Second, true},
		{protocol.FromRippleTime(20), 20 * time.Second, false},
		{protocol.FromRippleTime(21), 20 * time.Second, true},
		{received.Add(99 * time.Millisecond), 100 * time.Millisecond, false},
		{received.Add(100 * time.Millisecond), 100 * time.Millisecond, true},
	} {
		pt := newProposalTracker()
		p := &consensus.Proposal{NodeID: consensus.NodeID{1}, Timestamp: received}
		pt.store(p)
		pt.bufferRecent(p)
		fresh := pt.latestFresh(alwaysTrusted, tc.now, tc.freshness)
		require.Equal(t, !tc.stale, fresh[p.NodeID] != nil)
		removed := pt.pruneStale(tc.now, tc.freshness)
		require.Equal(t, tc.stale, len(removed) == 1)
	}
}

func TestEnginePeerProposalFreshness(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		receipt, poll, delay time.Duration
		stale                bool
	}{
		{"19 seconds", time.Second, 20 * time.Second, 0, false},
		{"delayed heartbeat", 800 * time.Millisecond, 19999 * time.Millisecond, 2 * time.Millisecond, false},
		{"20 seconds", 0, 20 * time.Second, 0, true},
		{"21 seconds", 0, 21 * time.Second, 0, true},
		{"same network second", 800 * time.Millisecond, 20200 * time.Millisecond, 0, true},
		{"just past cutoff", 0, 20001 * time.Millisecond, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := protocol.FromRippleTime(800_000_000)
			x, y := consensus.TxID{10}, consensus.TxID{11}
			a := &delayedHeartbeatAdaptor{
				proposalRecordingAdaptor: &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()},
			}
			a.now = start
			a.setTrusted([]consensus.NodeID{{1}, {2}, {3}, {4}})
			a.proposableOverride = [][]byte{x[:]}
			xy, err := a.BuildTxSet([][]byte{x[:], y[:]})
			require.NoError(t, err)
			e := startClosedRound(t, a, a.mockAdaptor, a.Now)
			e.prevProposers = 3
			e.prevRoundTime = 30100 * time.Millisecond
			round := e.state.Round
			own := e.ourTxSet.ID()
			propose := func(node byte, set consensus.TxSetID, seq uint32, at time.Duration) {
				t.Helper()
				a.now = start.Add(at)
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					NodeID: consensus.NodeID{node}, Round: round, PreviousLedger: round.ParentHash,
					Position: seq, TxSet: set, Timestamp: a.now, CloseTime: start,
				}, uint64(node)))
			}
			propose(2, own, 0, tc.receipt)
			propose(3, xy.ID(), 0, time.Second)
			propose(4, xy.ID(), 0, time.Second)
			d := e.disputeTracker.dispute(y)
			require.NotNil(t, d)

			tick := time.Second
			if tc.receipt == 800*time.Millisecond {
				tick = 1010 * time.Millisecond
			}
			for i := 1; i < 20; i++ {
				if i == 13 {
					propose(3, xy.ID(), 1, 13*time.Second)
					propose(4, xy.ID(), 1, 13*time.Second)
				}
				a.now = start.Add(time.Duration(i) * tick)
				e.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, 3, e.proposalTracker.count())
				require.Equal(t, 1, d.Nays)
				require.False(t, d.OurVote)
				require.Len(t, a.proposalsBroadcast, 1+i/12)
			}
			require.Equal(t, uint32(1), a.proposalsBroadcast[1].Position)
			require.Equal(t, own, a.proposalsBroadcast[1].TxSet)

			a.now = start.Add(tc.poll)
			live, _ := e.GetLastCloseInfo()
			if tc.stale {
				require.Equal(t, 2, live)
			} else {
				require.Equal(t, 3, live)
			}
			accepted, elapsed := e.LastAcceptedClose()
			require.Zero(t, accepted)
			require.Zero(t, elapsed)
			a.delay = tc.delay
			e.TimerEntry()
			require.Equal(t, start.Add(tc.poll+tc.delay), a.now)
			require.Equal(t, 2, d.Yays)
			require.Equal(t, tc.stale, d.OurVote)
			if tc.stale {
				require.Zero(t, d.Nays)
				require.NotContains(t, d.Votes, consensus.NodeID{2})
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.Equal(t, 2, e.prevProposers)
				reported, _ := e.GetLastCloseInfo()
				require.Equal(t, 3, reported)
				accepted, elapsed = e.LastAcceptedClose()
				require.Equal(t, reported, accepted)
				require.Equal(t, tc.poll, elapsed)
				require.Equal(t, round.Seq, e.prevLedger.Seq())
				require.Equal(t, xy.ID(), e.prevLedger.TxSetID())
				require.Equal(t, [][]byte{x[:], y[:]}, e.prevLedger.(*mockLedger).txs)
				require.Len(t, a.proposalsBroadcast, 3)
				require.Equal(t, uint32(2), a.proposalsBroadcast[2].Position)
				require.Equal(t, xy.ID(), a.proposalsBroadcast[2].TxSet)
			} else {
				require.Equal(t, 1, d.Nays)
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, 3, e.proposalTracker.count())
				require.True(t, e.ourTxSet.Contains(x))
				require.False(t, e.ourTxSet.Contains(y))
				require.Len(t, a.proposalsBroadcast, 2)
			}
		})
	}
}
