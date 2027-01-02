package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func startCloseTimeRound(t *testing.T, adaptor consensus.Adaptor, a *mockAdaptor, self time.Time, peers []time.Time, proposing bool) *Engine {
	t.Helper()
	parent := a.lastLCL
	a.ledgers[parent.ID()], a.validatedLedgerHashOverride = parent, parent.ID()
	a.now = self.Add(-3 * time.Second)
	a.pendingTxs = [][]byte{{1}}
	for i := range peers {
		a.trusted[consensus.NodeID{byte(i + 2)}] = true
	}
	a.quorum = len(peers)
	config := DefaultConfig()
	config.ManualTick, config.Clock = true, a.Now
	eng := NewEngine(adaptor, config)
	require.NoError(t, eng.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, eng.Stop()) })
	round := consensus.RoundID{Seq: parent.Seq() + 1, ParentHash: parent.ID()}
	require.NoError(t, eng.StartRound(round, proposing))
	eng.prevRoundTime, eng.prevProposers = 5*time.Second, len(peers)
	a.now = self
	eng.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, eng.Phase())
	if proposing {
		require.Len(t, a.proposalsBroadcast, 1)
		require.Zero(t, a.proposalsBroadcast[0].Position)
		require.Equal(t, self, a.proposalsBroadcast[0].CloseTime)
	}
	for i, ct := range peers {
		proposal := &consensus.Proposal{
			Round: round, NodeID: consensus.NodeID{byte(i + 2)}, PreviousLedger: parent.ID(),
			CloseTime: ct, Timestamp: a.now, TxSet: eng.ourTxSet.ID(),
		}
		require.NoError(t, eng.OnProposal(proposal, uint64(i+1)))
	}
	return eng
}

func TestCloseTimeTally(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	mid, late := early.Add(10*time.Second), early.Add(20*time.Second)
	for _, tc := range []struct {
		name        string
		self        time.Time
		peers       []time.Time
		observer    bool
		changePeer  bool
		acceptFirst bool
		acceptNext  bool
	}{
		{"revised vote counts next tick", late, []time.Time{early, early, mid}, false, false, false, true},
		{"peer moves away", late, []time.Time{early, early, mid}, false, true, false, false},
		{"initial quorum", late, []time.Time{early, early, early}, false, false, true, true},
		{"unchanged without quorum", early, []time.Time{early, mid, late}, false, false, false, false},
		{"observer excludes self", late, []time.Time{early, early, mid}, true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			builds := 0
			a.buildLedgerHook = func() { builds++ }
			eng := startCloseTimeRound(t, a, a, tc.self, tc.peers, !tc.observer)
			a.now = a.now.Add(2 * time.Second)
			eng.TimerEntry()
			if tc.observer {
				require.Empty(t, a.proposalsBroadcast)
			} else if tc.self == late {
				require.Len(t, a.proposalsBroadcast, 2)
				require.Equal(t, uint32(1), a.proposalsBroadcast[1].Position)
				require.Equal(t, early, a.proposalsBroadcast[1].CloseTime)
			} else {
				require.Len(t, a.proposalsBroadcast, 1)
			}
			check := func(accepted bool) {
				t.Helper()
				if !accepted {
					require.Zero(t, builds)
					require.Empty(t, a.validationsBroadcast)
					require.Equal(t, consensus.PhaseEstablish, eng.Phase())
					return
				}
				require.Equal(t, 1, builds)
				require.Len(t, a.validationsBroadcast, 1)
				require.Equal(t, !tc.observer, a.validationsBroadcast[0].Full)
				require.Equal(t, early, a.lastLCL.CloseTime())
			}
			check(tc.acceptFirst)
			if tc.acceptFirst {
				return
			}
			a.now = a.now.Add(100 * time.Millisecond)
			if tc.changePeer {
				proposal := &consensus.Proposal{
					Round: eng.state.Round, NodeID: consensus.NodeID{2}, PreviousLedger: a.lastLCL.ID(),
					Position: 1, CloseTime: late, Timestamp: a.now, TxSet: eng.ourTxSet.ID(),
				}
				require.NoError(t, eng.OnProposal(proposal, 1))
			}
			eng.TimerEntry()
			check(tc.acceptNext)
		})
	}
}

func TestCloseTimeTallyWithoutTxAgreement(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		state   consensusState
	}{
		{"peers moved on", 2 * time.Second, consensusStateMovedOn},
		{"expired proposer bows out", 121 * time.Second, consensusStateExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			builds := 0
			a.buildLedgerHook = func() { builds++ }
			peers := []time.Time{early, early, early.Add(10 * time.Second)}
			eng := startCloseTimeRound(t, a, a, early.Add(20*time.Second), peers, true)
			eng.mu.Lock()
			defer eng.mu.Unlock()
			eng.roundStartTime = a.now.Add(-tc.elapsed)
			eng.prevRoundTime = 5 * time.Minute
			eng.establishCounter = eng.parms.AvalancheCutoffCount() * eng.parms.MinRounds
			eng.validationTracker = NewValidationTracker(len(peers))
			eng.validationTracker.SetNow(a.Now)
			for id, p := range eng.proposalTracker.proposals {
				p.TxSet[0] ^= 1
				if tc.state == consensusStateMovedOn {
					eng.validationTracker.trusted[id] = true
					eng.validationTracker.byNode[id] = &consensus.Validation{
						NodeID: id, LedgerSeq: eng.prevLedger.Seq() + 1, Full: true,
						SignTime: a.now, SeenTime: a.now,
					}
				}
			}
			agree, disagree := eng.countAgreement()
			state, _ := eng.checkConsensusState(tc.elapsed, agree, agree+disagree)
			require.Equal(t, tc.state, state)
			eng.phaseEstablish(eng.adaptor.Now(), nil)
			require.Equal(t, early, eng.state.OurPosition.CloseTime)
			require.Equal(t, tc.state == consensusStateExpired, eng.mode == consensus.ModeObserving)
			require.False(t, eng.closeTime.haveConsensus)
			require.Equal(t, consensus.PhaseEstablish, eng.phase)
			require.Zero(t, builds)
			require.Empty(t, a.validationsBroadcast)
		})
	}
}
