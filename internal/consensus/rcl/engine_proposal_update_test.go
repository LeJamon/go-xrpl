package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type proposalRecordingAdaptor struct {
	*mockAdaptor
	signed []*consensus.Proposal
}

func (a *proposalRecordingAdaptor) SignProposal(p *consensus.Proposal) error {
	if err := a.mockAdaptor.SignProposal(p); err != nil {
		return err
	}
	a.signed = append(a.signed, cloneProposal(p))
	return nil
}

func (a *proposalRecordingAdaptor) BroadcastProposal(p *consensus.Proposal) error {
	return a.mockAdaptor.BroadcastProposal(cloneProposal(p))
}

func TestRenewalPreservesSignedParent(t *testing.T) {
	a := &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()}
	a.now = protocol.FromRippleTime(803_315_200)
	parent := a.lastLCL.(*mockLedger)
	parent.closeTime = a.now.Add(-20 * time.Second)
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })

	round := consensus.RoundID{Seq: parent.Seq() + 1, ParentHash: consensus.LedgerID{2}}
	require.NotEqual(t, parent.ID(), round.ParentHash)
	require.NoError(t, e.StartRound(round, true))
	e.TimerEntry()
	require.Len(t, a.signed, 1)
	require.Equal(t, parent.ID(), a.signed[0].PreviousLedger)

	a.now = a.now.Add(e.timing.ProposeInterval)
	e.TimerEntry()
	require.Len(t, a.signed, 2)
	require.Equal(t, uint32(1), a.signed[1].Position)
	require.Equal(t, parent.ID(), a.signed[1].PreviousLedger)
	require.Equal(t, a.signed, a.proposalsBroadcast)
}

func TestEstablishPublishesOneProposal(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		changeSet, changeTime, refresh bool
	}{
		{"unchanged", false, false, false},
		{"set", true, false, false},
		{"time", false, true, false},
		{"set and time", true, true, false},
		{"refresh", false, false, true},
		{"refresh and set", true, false, true},
		{"refresh and time", false, true, true},
		{"refresh, set and time", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			early := protocol.FromRippleTime(803_315_200)
			self := early
			if tc.changeTime {
				self = early.Add(20 * time.Second)
			}
			a := &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()}
			parent := &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			require.NoError(t, a.StoreLedger(parent))
			a.setTrusted([]consensus.NodeID{{2}, {3}, {4}})
			a.quorum = 3
			a.now = self.Add(-3 * time.Second)
			x, y := makeTxID('X'), makeTxID('Y')
			a.pendingTxs = [][]byte{x[:]}
			xy, err := a.BuildTxSet([][]byte{x[:], y[:]})
			require.NoError(t, err)
			cfg := DefaultConfig()
			cfg.ManualTick = true
			cfg.Clock = a.Now
			e := NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
			require.NoError(t, e.StartRound(round, true))
			e.prevProposers = 3
			e.prevRoundTime = 5 * time.Second
			a.now = self
			e.TimerEntry()
			require.Equal(t, consensus.PhaseEstablish, e.Phase())
			require.Len(t, a.proposalsBroadcast, 1)
			initial := e.state.OurPosition
			require.Equal(t, self, initial.CloseTime)
			require.Zero(t, initial.Position)

			wantSet := initial.TxSet
			if tc.changeSet {
				wantSet = xy.ID()
			}
			for peer := byte(2); peer <= 4; peer++ {
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					NodeID: consensus.NodeID{peer}, Round: round, PreviousLedger: parent.ID(),
					CloseTime: early, Timestamp: self, TxSet: wantSet,
				}, uint64(peer)))
			}
			a.now = self.Add(2 * time.Second)
			if tc.refresh {
				a.now = self.Add(12 * time.Second)
			}
			e.TimerEntry()
			sequences := make([]uint32, 0, len(a.proposalsBroadcast))
			for _, p := range a.proposalsBroadcast {
				sequences = append(sequences, p.Position)
			}
			want := []uint32{0}
			if tc.changeSet || tc.changeTime || tc.refresh {
				want = append(want, 1)
			}
			require.Equal(t, want, sequences)
			require.Equal(t, a.signed, a.proposalsBroadcast)
			require.Equal(t, a.proposalsBroadcast[0], initial)
			last := a.proposalsBroadcast[len(sequences)-1]
			require.Equal(t, wantSet, last.TxSet)
			require.Equal(t, early, last.CloseTime)
			require.Equal(t, round.Seq, a.lastLCL.Seq())
			require.Equal(t, wantSet, a.lastLCL.TxSetID())
			require.Equal(t, early, a.lastLCL.CloseTime())
		})
	}
}
