package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type delayedHeartbeatAdaptor struct {
	*proposalRecordingAdaptor
	delay time.Duration
}

func (a *delayedHeartbeatAdaptor) GetOperatingMode() consensus.OperatingMode {
	if a.delay != 0 {
		a.mu.Lock()
		a.now = a.now.Add(a.delay)
		a.mu.Unlock()
		a.delay = 0
	}
	return a.mockAdaptor.GetOperatingMode()
}

func TestRefreshUsesHeartbeatTime(t *testing.T) {
	a := &delayedHeartbeatAdaptor{
		proposalRecordingAdaptor: &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()},
	}
	base := protocol.FromRippleTime(853_315_200)
	a.now = base.Add(900 * time.Millisecond)
	e := startClosedRound(t, a, a.mockAdaptor, a.Now)
	e.prevProposers = 4
	e.prevRoundTime = 30 * time.Second

	a.now = base.Add(11999 * time.Millisecond)
	a.delay = 2 * time.Millisecond
	e.TimerEntry()
	require.Len(t, a.signed, 1)
	require.Equal(t, 11101*time.Millisecond, e.currentRoundTime)

	at := base.Add(12025 * time.Millisecond)
	a.now, a.delay = at, time.Second
	e.TimerEntry()
	require.Len(t, a.signed, 2)
	require.Equal(t, at, a.signed[1].Timestamp)

	a.now = base.Add(23999 * time.Millisecond)
	e.TimerEntry()
	require.Len(t, a.signed, 2)
	a.now = base.Add(24 * time.Second)
	e.TimerEntry()
	require.Len(t, a.signed, 3)
	require.Equal(t, a.signed, a.proposalsBroadcast)
}

func TestProposalRefreshInterval(t *testing.T) {
	a := newMockAdaptor()
	e := NewEngine(a, DefaultConfig())
	e.mu.Lock()
	defer e.mu.Unlock()
	e.mode = consensus.ModeProposing
	pos := &consensus.Proposal{Timestamp: protocol.FromRippleTime(1)}
	e.state = &roundState{OurPosition: pos}
	require.True(t, e.needsProposalLocked(protocol.FromRippleTime(5)), "network cutoff wraps below zero")
	require.False(t, e.needsProposalLocked(protocol.FromRippleTime(12)))
	require.True(t, e.needsProposalLocked(protocol.FromRippleTime(13)))

	e.timing.ProposeInterval = 50 * time.Millisecond
	require.False(t, e.needsProposalLocked(pos.Timestamp.Add(e.timing.ProposeInterval - time.Nanosecond)))
	require.True(t, e.needsProposalLocked(pos.Timestamp.Add(e.timing.ProposeInterval)))
}

func TestLocalProposalRefresh(t *testing.T) {
	type tick struct {
		elapsedMS int
		sequence  uint32
	}
	afterChange := []tick{{2000, 0}, {2700, 1}, {13999, 1}, {14000, 2}, {14699, 2}, {14700, 2}}
	for _, tc := range []struct {
		name                  string
		startMS               int
		changeSet, changeTime bool
		ticks                 []tick
	}{
		{"aligned", 0, false, false, []tick{{11999, 0}, {12000, 1}, {13000, 1}}},
		{"jitter", 310, false, false, []tick{{11000, 0}, {11990, 1}, {12990, 1}}},
		{"fraction", 900, false, false, []tick{{11099, 0}, {11100, 1}, {11999, 1}, {12000, 1}}},
		{"after set change", 0, true, false, afterChange},
		{"after close time change", 0, false, true, afterChange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Unix(1_800_000_000, 0).UTC()
			start := base.Add(time.Duration(tc.startMS) * time.Millisecond)
			a := &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()}
			parent := &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: base.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			require.NoError(t, a.StoreLedger(parent))
			for i := byte(2); i <= 9; i++ {
				a.trusted[consensus.NodeID{i}] = true
			}
			a.quorum = 7
			x, y := makeTxID('X'), makeTxID('Y')
			a.pendingTxs = [][]byte{x[:]}
			a.now = start.Add(-10 * time.Second)
			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
			require.NoError(t, e.StartRound(round, true))
			// Reduced participation keeps this round in Establish through the refresh.
			e.prevProposers = 8
			a.now = start
			e.TimerEntry()
			require.Equal(t, consensus.PhaseEstablish, e.Phase())
			require.Len(t, a.proposalsBroadcast, 1)
			require.Zero(t, a.proposalsBroadcast[0].Position)
			wantSet, wantTime := e.ourTxSet.ID(), base
			propose := func(seq uint32) {
				t.Helper()
				for peer := byte(2); peer <= 4; peer++ {
					require.NoError(t, e.OnProposal(&consensus.Proposal{
						Round: round, NodeID: consensus.NodeID{peer}, PreviousLedger: parent.ID(),
						Position: seq, Timestamp: a.now, TxSet: wantSet, CloseTime: wantTime,
					}, uint64(peer)))
				}
			}
			propose(0)
			for _, step := range tc.ticks {
				if step.elapsedMS == 2700 {
					a.now = start.Add(2500 * time.Millisecond)
					if tc.changeSet {
						set, err := a.BuildTxSet([][]byte{x[:], y[:]})
						require.NoError(t, err)
						wantSet = set.ID()
					}
					if tc.changeTime {
						wantTime = base.Add(10 * time.Second)
					}
					propose(1)
					require.Len(t, a.proposalsBroadcast, 1)
				}
				elapsed := time.Duration(step.elapsedMS) * time.Millisecond
				a.now = start.Add(elapsed)
				e.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, elapsed, e.currentRoundTime)
				require.Len(t, a.proposalsBroadcast, int(step.sequence)+1, "elapsed %s", elapsed)
				require.Equal(t, a.signed, a.proposalsBroadcast)
				last := a.proposalsBroadcast[step.sequence]
				require.Equal(t, step.sequence, last.Position)
				require.Equal(t, wantSet, last.TxSet)
				require.Equal(t, wantTime.Unix(), last.CloseTime.Unix())
			}
		})
	}
}
