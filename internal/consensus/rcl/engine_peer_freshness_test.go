package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestEnginePeerProposalFreshness(t *testing.T) {
	for _, tc := range []struct {
		name          string
		receipt, poll time.Duration
		stale         bool
	}{
		{"19 seconds", time.Second, 20 * time.Second, false},
		{"20 seconds", 0, 20 * time.Second, true},
		{"21 seconds", 0, 21 * time.Second, true},
		{"same network second", 800 * time.Millisecond, 20200 * time.Millisecond, true},
		{"just past cutoff", 0, 20001 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := protocol.FromRippleTime(800_000_000)
			x, y := consensus.TxID{10}, consensus.TxID{11}
			a := newMockAdaptor()
			a.now = start
			a.setTrusted([]consensus.NodeID{{1}, {2}, {3}, {4}})
			a.proposableOverride = [][]byte{x[:]}
			xy, err := a.BuildTxSet([][]byte{x[:], y[:]})
			require.NoError(t, err)
			e := startClosedRound(t, a, a, a.Now)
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
			e.TimerEntry()
			require.Equal(t, 2, d.Yays)
			require.Equal(t, tc.stale, d.OurVote)
			if tc.stale {
				require.Zero(t, d.Nays)
				require.NotContains(t, d.Votes, consensus.NodeID{2})
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.Equal(t, 2, e.prevProposers)
				reported, _ := e.GetLastCloseInfo()
				require.Equal(t, 3, reported)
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
