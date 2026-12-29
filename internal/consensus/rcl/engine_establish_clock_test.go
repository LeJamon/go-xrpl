package rcl

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func timedProposal(t *testing.T, e *Engine, peer byte, pos uint32, set consensus.TxSetID) {
	t.Helper()
	require.NoError(t, e.OnProposal(&consensus.Proposal{
		Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
		NodeID: consensus.NodeID{peer}, Position: pos, TxSet: set,
		CloseTime: e.state.OurPosition.CloseTime, Timestamp: e.adaptor.Now(),
	}, uint64(peer)))
}

// Accept a real prior round so its measured duration and peer count carry over.
func startTimedEstablish(t *testing.T, peers int, previous time.Duration, txs ...[]byte) (*Engine, *mockAdaptor) {
	t.Helper()
	a := newMockAdaptor()
	base := time.Unix(1_800_000_000, 0).UTC()
	a.now = base.Add(-10 * time.Second)
	parent := a.lastLCL.(*mockLedger)
	parent.seq, parent.closeTime = 99, a.now.Add(-10*time.Second)
	for i := 1; i <= peers+1; i++ {
		a.trusted[consensus.NodeID{byte(i)}] = true
	}
	a.quorum = peers + 1

	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: 100, ParentHash: parent.ID()}, true))
	e.mu.Lock()
	e.closeLedger()
	e.mu.Unlock()
	for i := range peers {
		timedProposal(t, e, byte(i+2), 0, e.ourTxSet.ID())
	}
	a.now = a.now.Add(previous)
	e.TimerEntry()
	require.Equal(t, uint32(100), a.lastLCL.Seq())
	require.Equal(t, peers, e.prevProposers)
	require.Len(t, a.validationsBroadcast, 1)

	a.now, a.pendingTxs = base, txs
	a.validatedLedgerHashOverride = a.lastLCL.ID()
	a.proposalsBroadcast, a.validationsBroadcast = nil, nil
	e.mu.Lock()
	e.closeLedger()
	e.mu.Unlock()
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Len(t, a.proposalsBroadcast, 1)
	return e, a
}

func checkEstablishDecision(t *testing.T, e *Engine, a *mockAdaptor, accept bool) {
	t.Helper()
	if accept {
		require.Equal(t, consensus.PhaseOpen, e.Phase())
		require.Equal(t, uint32(101), a.lastLCL.Seq())
		require.Len(t, a.validationsBroadcast, 1)
		require.True(t, a.validationsBroadcast[0].Full)
		require.Equal(t, uint32(101), a.validationsBroadcast[0].LedgerSeq)
	} else {
		require.Equal(t, consensus.PhaseEstablish, e.Phase())
		require.Equal(t, uint32(100), a.lastLCL.Seq())
		require.Empty(t, a.validationsBroadcast)
	}
}

func tickWithClockDelay(e *Engine, a *mockAdaptor, elapsedUS, delayUS int) {
	a.now = e.roundStartTime.Add(time.Duration(elapsedUS) * time.Microsecond)
	now := a.now
	e.now = func() time.Time {
		sample := now
		now = a.now.Add(time.Duration(delayUS) * time.Microsecond)
		return sample
	}
	e.TimerEntry()
}

func TestEstablishClockMinimum(t *testing.T) {
	for _, tc := range []struct {
		elapsedUS, delayUS int
		agree              int
		accept             bool
	}{
		{1_949_999, 0, 3, false},
		{1_950_000, 0, 3, false},
		{1_950_000, 1000, 3, false},
		{1_950_500, 0, 3, false},
		{1_950_999, 0, 3, false},
		{1_951_000, 0, 3, true},
		{1_951_000, 0, 2, false},
	} {
		t.Run(fmt.Sprintf("%dus/delay%d/agree%d", tc.elapsedUS, tc.delayUS, tc.agree), func(t *testing.T) {
			e, a := startTimedEstablish(t, 4, 5*time.Second)
			tx := consensus.TxID{1}
			other, err := a.BuildTxSet([][]byte{tx[:]})
			require.NoError(t, err)
			for i := range 4 {
				set := e.ourTxSet.ID()
				if i >= tc.agree {
					set = other.ID()
				}
				timedProposal(t, e, byte(i+2), 0, set)
			}
			tickWithClockDelay(e, a, tc.elapsedUS, tc.delayUS)
			checkEstablishDecision(t, e, a, tc.accept)
			require.Len(t, a.proposalsBroadcast, 1)
			require.Zero(t, a.proposalsBroadcast[0].Position)
			require.Equal(t, consensus.TxSetID{}, a.proposalsBroadcast[0].TxSet)
		})
	}
}

func TestEstablishClockCloseTimeThreshold(t *testing.T) {
	leading := time.Unix(1_800_000_120, 0).UTC()
	for _, tc := range []struct {
		elapsedUS int
		progress  int
		want      time.Time
	}{
		{2_999_900, 49, leading},
		{3_000_000, 50, time.Time{}},
	} {
		t.Run(fmt.Sprint(tc.elapsedUS), func(t *testing.T) {
			e, a := startTimedEstablish(t, 4, 6*time.Second)
			for i, offset := range []time.Duration{0, 0, 2 * time.Minute, 4 * time.Minute} {
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
					NodeID: consensus.NodeID{byte(i + 2)}, TxSet: e.ourTxSet.ID(),
					CloseTime: leading.Add(offset), Timestamp: a.now,
				}, uint64(i+1)))
			}
			tickWithClockDelay(e, a, tc.elapsedUS, 250)
			checkEstablishDecision(t, e, a, false)
			require.Equal(t, tc.progress, e.lastConvergePercent)
			require.False(t, e.closeTime.haveConsensus)
			require.Len(t, a.proposalsBroadcast, 2)
			require.Equal(t, uint32(1), a.proposalsBroadcast[1].Position)
			require.Equal(t, tc.want, a.proposalsBroadcast[1].CloseTime)
		})
	}
}

func TestEstablishClockParticipation(t *testing.T) {
	for _, prev := range []int{5_000_000, 5_000_900} {
		for _, elapsed := range []int{6_949_999, 6_950_300, 6_951_100} {
			for _, peers := range []int{2, 3} {
				t.Run(fmt.Sprintf("prev%d/now%d/peers%d", prev, elapsed, peers), func(t *testing.T) {
					e, a := startTimedEstablish(t, 4, time.Duration(prev)*time.Microsecond)
					for i := range peers {
						timedProposal(t, e, byte(i+2), 0, e.ourTxSet.ID())
					}
					a.now = a.now.Add(time.Duration(elapsed) * time.Microsecond)
					e.TimerEntry()
					checkEstablishDecision(t, e, a, peers == 3 || elapsed >= 6_950_000)
				})
			}
		}
	}
}

func TestEstablishClockPauseTimeout(t *testing.T) {
	e, a := startTimedEstablish(t, 2, 5*time.Second)
	a.validatedLedgerHashOverride = a.lastLCL.ParentID()
	timedProposal(t, e, 2, 0, e.ourTxSet.ID())
	for _, v := range []*consensus.Validation{
		{NodeID: consensus.NodeID{2}, LedgerID: a.lastLCL.ID(), LedgerSeq: 100, Full: true},
		{NodeID: consensus.NodeID{3}, LedgerID: a.lastLCL.ParentID(), LedgerSeq: 99},
	} {
		v.SeenTime, v.SignTime = a.now, a.now
		require.True(t, e.validationTracker.Add(v))
	}
	for _, us := range []int{2_100_000, 15_000_000, 15_000_500, 15_001_000} {
		a.now = e.roundStartTime.Add(time.Duration(us) * time.Microsecond)
		e.TimerEntry()
		checkEstablishDecision(t, e, a, us == 15_001_000)
	}
}

func TestEstablishClockDisputedVote(t *testing.T) {
	x, y := consensus.TxID{1}, consensus.TxID{2}
	type votes struct {
		peers, yes, priorTicks int
		initialYes             bool
	}
	mid := votes{4, 2, 2, false}
	late := votes{5, 3, 4, true}
	stuck := votes{3, 2, 10, true}
	for _, tc := range []struct {
		name string
		votes
		prevUS, elapsedUS, delayUS int
		progress                   int
		include, accept            bool
	}{
		{"mid previous fraction", mid, 6_000_900, 3_000_300, 0, 50, false, false},
		{"mid current fraction", mid, 6_001_000, 3_000_600, 0, 49, true, true},
		{"mid exact", mid, 6_000_000, 3_000_000, 0, 50, false, false},
		{"mid delayed read", mid, 6_000_000, 2_999_900, 250, 49, true, true},
		{"late previous fraction", late, 6_000_900, 5_100_200, 0, 85, false, false},
		{"late current fraction", late, 6_001_000, 5_100_850, 0, 84, true, false},
		{"late exact", late, 6_000_000, 5_100_000, 0, 85, false, false},
		{"stuck previous fraction", stuck, 5_500_900, 11_000_770, 0, 200, false, false},
		{"stuck before", stuck, 5_500_000, 10_999_999, 0, 199, true, false},
		{"stuck exact", stuck, 5_500_000, 11_000_000, 0, 200, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := [][]byte{x[:]}
			if tc.initialYes {
				initial = append(initial, y[:])
			}
			e, a := startTimedEstablish(t, tc.peers, time.Duration(tc.prevUS)*time.Microsecond, initial...)
			without, err := a.BuildTxSet([][]byte{x[:]})
			require.NoError(t, err)
			with, err := a.BuildTxSet([][]byte{x[:], y[:]})
			require.NoError(t, err)
			for i := range tc.peers {
				set := without
				if i < tc.yes {
					set = with
				}
				timedProposal(t, e, byte(i+2), 0, set.ID())
			}
			for i := 1; i <= tc.priorTicks; i++ {
				a.now = e.roundStartTime.Add(time.Duration(i) * 1_000_100 * time.Microsecond)
				e.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
			}
			if !tc.initialYes {
				a.now = e.roundStartTime.Add(2500 * time.Millisecond)
				timedProposal(t, e, 4, 1, with.ID())
			}
			dispute := e.disputeTracker.dispute(y)
			require.NotNil(t, dispute)
			progress := 0
			a.buildLedgerHook = func() { progress = e.lastConvergePercent }
			tickWithClockDelay(e, a, tc.elapsedUS, tc.delayUS)
			checkEstablishDecision(t, e, a, tc.accept)
			if !tc.accept {
				progress = e.lastConvergePercent
			}
			require.Equal(t, tc.progress, progress)
			require.Equal(t, tc.include, dispute.OurVote)
			var position uint32
			if tc.include != tc.initialYes {
				position++
			}
			require.Len(t, a.proposalsBroadcast, 1+int(position))
			proposal := a.proposalsBroadcast[position]
			require.Equal(t, position, proposal.Position)
			set, err := a.GetTxSet(proposal.TxSet)
			require.NoError(t, err)
			require.True(t, set.Contains(x))
			require.Equal(t, tc.include, set.Contains(y))
		})
	}
}
