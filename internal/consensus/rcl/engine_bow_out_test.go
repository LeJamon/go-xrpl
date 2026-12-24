package rcl

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

const bowOutPosition = 0xFFFFFFFF

func startClosedRound(t *testing.T, adaptor consensus.Adaptor, base *mockAdaptor, clock func() time.Time) *Engine {
	t.Helper()
	base.lastLCL.(*mockLedger).closeTime = base.now.Add(-20 * time.Second)
	config := DefaultConfig()
	config.ManualTick = true
	config.Clock = clock
	engine := NewEngine(adaptor, config)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	parent := base.lastLCL
	require.NoError(t, engine.StartRound(consensus.RoundID{Seq: parent.Seq() + 1, ParentHash: parent.ID()}, true))
	engine.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, engine.Phase())
	return engine
}

type detachedSwitchAdaptor struct {
	*preferredRecoveryTestAdaptor
	engine         *Engine
	sentUnderMutex atomic.Bool
}

func (a *detachedSwitchAdaptor) BroadcastProposal(proposal *consensus.Proposal) error {
	if a.engine != nil {
		if a.engine.mu.TryLock() {
			a.engine.mu.Unlock()
		} else {
			a.sentUnderMutex.Store(true)
		}
	}
	return a.mockAdaptor.BroadcastProposal(proposal)
}

func (a *mockAdaptor) bowOuts() []*consensus.Proposal {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var bowOuts []*consensus.Proposal
	for _, proposal := range a.proposalsBroadcast {
		if proposal.Position == bowOutPosition {
			bowOuts = append(bowOuts, proposal)
		}
	}
	return bowOuts
}

func TestEngine_ProposerBowsOutWhenItSwitchesLedger(t *testing.T) {
	tick := func(_ *testing.T, e *Engine, _ consensus.LedgerID) { e.TimerEntry() }
	handoff := func(t *testing.T, e *Engine, id consensus.LedgerID) {
		t.Helper()
		_, err := e.TrySwitchToLedger(id)
		require.NoError(t, err)
	}
	for _, tt := range []struct {
		name     string
		held     bool
		detached bool
		move     func(*testing.T, *Engine, consensus.LedgerID)
		want     consensus.Mode
	}{
		{"missing ledger", false, false, tick, consensus.ModeWrongLedger},
		{"held ledger", true, false, tick, consensus.ModeSwitchedLedger},
		{"held ledger prepared off the lock", true, true, tick, consensus.ModeSwitchedLedger},
		{"acquired ledger", true, false, handoff, consensus.ModeSwitchedLedger},
		{"acquired ledger prepared off the lock", true, true, handoff, consensus.ModeSwitchedLedger},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := newMockAdaptor()
			nodes := []consensus.NodeID{{2}, {3}, {4}}
			base.setTrusted(nodes)
			base.quorum = 4
			parent := base.lastLCL
			target := chainLedger(105, 105, 104)
			if tt.held {
				base.ledgers[target.ID()] = target
			}
			ready := make(chan struct{})
			close(ready)
			detached := &detachedSwitchAdaptor{preferredRecoveryTestAdaptor: &preferredRecoveryTestAdaptor{
				mockAdaptor:    base,
				prepareStarted: make(chan struct{}),
				prepareRelease: ready,
			}}
			var adaptor consensus.Adaptor = base
			if tt.detached {
				adaptor = detached
			}
			engine := startClosedRound(t, adaptor, base, nil)
			detached.engine = engine
			for _, node := range nodes {
				require.NoError(t, engine.OnValidation(makeTrustedValidation(node, target.ID(), target.Seq(), base.now), 1))
			}

			tt.move(t, engine, target.ID())

			require.Eventually(t, func() bool { return engine.Mode() == tt.want }, progressTimeout, time.Millisecond)
			require.Eventually(t, func() bool { return len(base.bowOuts()) == 1 }, progressTimeout, time.Millisecond)
			require.Equal(t, parent.ID(), base.bowOuts()[0].PreviousLedger)
			require.Equal(t, parent.Seq()+1, base.bowOuts()[0].Round.Seq)
			require.False(t, detached.sentUnderMutex.Load())
		})
	}
}

func TestEngine_AcceptedRoundIsNotWithdrawn(t *testing.T) {
	adaptor := newMockAdaptor()
	clock := &fakeClock{t: adaptor.now}
	engine := startClosedRound(t, adaptor, adaptor, clock.now)

	clock.advance(engine.timing.LedgerMaxConsensus + time.Second)
	engine.TimerEntry()
	require.Equal(t, consensus.PhaseAccepted, engine.Phase())
	require.Equal(t, consensus.OpModeConnected, adaptor.GetOperatingMode())

	engine.TimerEntry()
	require.Equal(t, consensus.ModeObserving, engine.Mode())
	require.Empty(t, adaptor.bowOuts())
}
