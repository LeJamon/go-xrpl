package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type pendingSetAdaptor struct {
	*deferredAcceptAdaptor
}

func (a *pendingSetAdaptor) GetTxSet(id consensus.TxSetID) (consensus.TxSet, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.txSets[id], nil
}

func TestEngineSupersededTxSet(t *testing.T) {
	for _, tc := range []struct {
		name       string
		delivery   time.Duration
		wantAccept bool
	}{
		{"before replacement", 900 * time.Millisecond, false},
		{"after replacement", 1200 * time.Millisecond, true},
		{"after acceptance", 12130 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := protocol.FromRippleTime(800_000_000)
			x, y := makeTxID('X'), makeTxID('Y')
			xy := buildMockTxSet(makeTxSetID(2), x, y)
			base := newMockAdaptor()
			base.now = start
			base.quorum = 5
			base.setTrusted([]consensus.NodeID{{1}, {2}, {3}, {4}, {5}, {6}})
			base.proposableOverride = [][]byte{x[:]}
			a := &pendingSetAdaptor{&deferredAcceptAdaptor{mockAdaptor: base}}
			e := startClosedRound(t, a, base, a.Now)
			e.prevProposers = 5
			e.prevRoundTime = 4500 * time.Millisecond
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
			deliver := func() {
				t.Helper()
				a.now = start.Add(tc.delivery)
				require.NoError(t, e.OnTxSet(xy.ID(), xy.Txs()))
			}

			propose(2, xy.ID(), 0, 100*time.Millisecond)
			require.Contains(t, a.txSetsRequested, xy.ID())
			require.NotContains(t, e.acquiredTxSets, xy.ID())
			for i := byte(0); i < 5; i++ {
				id := makeTxSetID('A' + i)
				a.txSets[id] = buildMockTxSet(id, x, makeTxID('A'+i))
				if i != 0 {
					propose(i+2, id, 0, (time.Duration(i)+1)*100*time.Millisecond)
				}
			}
			if tc.delivery < time.Second {
				deliver()
				d := e.disputeTracker.dispute(y)
				require.NotNil(t, d)
				require.Equal(t, 1, d.Yays)
				require.Equal(t, 4, d.Nays)
			}
			a.now = start.Add(1010 * time.Millisecond)
			e.TimerEntry()
			propose(2, makeTxSetID('A'), 1, 1100*time.Millisecond)
			if tc.delivery == 1200*time.Millisecond {
				deliver()
				require.Contains(t, e.acquiredTxSets, xy.ID())
			}
			for i := 2; i <= 12; i++ {
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				a.now = start.Add(time.Duration(i) * 1010 * time.Millisecond)
				e.TimerEntry()
			}
			require.True(t, e.closeTime.haveConsensus)
			for tx := byte('A'); tx <= 'E'; tx++ {
				d := e.disputeTracker.dispute(makeTxID(tx))
				require.NotNil(t, d)
				require.False(t, d.OurVote)
				require.Equal(t, 1, d.Yays)
				require.Equal(t, 4, d.Nays)
				require.Equal(t, consensus.AvalancheStuck, d.AvalancheState)
				require.Equal(t, 2, d.AvalancheCounter)
				require.True(t, disputeStalled(d, e.parms, true, e.peerUnchangedCounter))
			}
			require.Len(t, a.proposalsBroadcast, 2)
			for i, proposal := range a.proposalsBroadcast {
				require.Equal(t, uint32(i), proposal.Position)
				require.Equal(t, own, proposal.TxSet)
				require.Equal(t, start, proposal.CloseTime)
			}
			if !tc.wantAccept {
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, 6, e.disputeTracker.count())
				d := e.disputeTracker.dispute(y)
				require.NotNil(t, d)
				require.Zero(t, d.Yays)
				require.Equal(t, 5, d.Nays)
				require.Equal(t, consensus.AvalancheInit, d.AvalancheState)
				require.Zero(t, a.deferCalls())
				return
			}
			require.Equal(t, consensus.PhaseAccepted, e.Phase())
			require.NotContains(t, e.comparesTxSets, xy.ID())
			if tc.delivery > 12*time.Second {
				deliver()
				require.NotContains(t, e.acquiredTxSets, xy.ID())
			}
			require.Nil(t, e.disputeTracker.dispute(y))
			require.Equal(t, 5, e.disputeTracker.count())
			a.completion(t)()
			require.Equal(t, round.Seq, a.lastLCL.Seq())
			require.Equal(t, own, a.lastLCL.TxSetID())
		})
	}
}
