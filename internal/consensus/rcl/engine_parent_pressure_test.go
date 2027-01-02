package rcl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/consensus"
)

func startParentRound(t *testing.T, mode consensus.Mode) (*Engine, *mockAdaptor, consensus.Ledger) {
	t.Helper()
	a := newMockAdaptor()
	a.validator = mode == consensus.ModeProposing
	a.quorum = 7
	for i := byte(2); i <= 9; i++ {
		a.trusted[consensus.NodeID{i}] = true
	}
	a.now = time.Unix(1_750_000_000, 0).UTC()
	held := a.lastLCL.(*mockLedger)
	held.closeTime = a.now.Add(-10 * time.Second)
	held.parentID = consensus.LedgerID{99}
	a.lastLCL = &resolutionLedger{mockLedger: held, resolution: 10 * time.Second, closeAgree: true}
	a.ledgers[held.ID()] = a.lastLCL
	sibling := &resolutionLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{2}, seq: held.Seq(), parentID: held.ParentID(), closeTime: held.CloseTime()},
		resolution: 10 * time.Second, closeAgree: true,
	}

	cfg := DefaultConfig()
	cfg.ManualTick = true
	cfg.Clock = a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: held.Seq() + 1, ParentHash: held.ID()}, a.validator))
	require.Equal(t, mode, e.Mode())
	return e, a, sibling
}

func validateParent(t *testing.T, e *Engine, parent consensus.Ledger, node byte) {
	t.Helper()
	now := e.adaptor.Now()
	result, err := e.ProcessVerifiedValidation(&consensus.Validation{
		LedgerID: parent.ID(), LedgerSeq: parent.Seq(), NodeID: consensus.NodeID{node},
		SignTime: now, SeenTime: now, Full: true,
	}, consensus.ValidationOrigin{PeerID: uint64(node)})
	require.NoError(t, err)
	require.Equal(t, consensus.ValidationCurrent, result.Status)
}

func proposeOnParent(t *testing.T, e *Engine, parent consensus.Ledger, node byte, position uint32) {
	t.Helper()
	require.NoError(t, e.OnProposal(&consensus.Proposal{
		Round:          consensus.RoundID{Seq: parent.Seq() + 1, ParentHash: parent.ID()},
		PreviousLedger: parent.ID(), NodeID: consensus.NodeID{node}, Position: position,
		CloseTime: parent.CloseTime().Add(10 * time.Second), Timestamp: e.adaptor.Now(),
	}, uint64(node)))
}

func TestEngine_ActiveParentValidationPressure(t *testing.T) {
	for _, mode := range []consensus.Mode{consensus.ModeProposing, consensus.ModeObserving} {
		for _, tc := range []struct {
			name      string
			validated int
			wantMode  consensus.Mode
			wantPhase consensus.Phase
		}{
			{"none", 0, mode, consensus.PhaseOpen},
			{"held", 1, mode, consensus.PhaseEstablish},
			{"missing", 1, consensus.ModeWrongLedger, consensus.PhaseEstablish},
			{"available", 1, consensus.ModeSwitchedLedger, consensus.PhaseEstablish},
		} {
			t.Run(mode.String()+"/"+tc.name, func(t *testing.T) {
				e, a, sibling := startParentRound(t, mode)
				held := a.lastLCL
				a.now = a.now.Add(time.Second)
				target := held
				if tc.wantMode == consensus.ModeSwitchedLedger {
					a.ledgers[sibling.ID()] = sibling
				}
				if tc.wantMode != mode {
					target = sibling
				}
				if tc.validated > 0 {
					validateParent(t, e, target, 6)
				}
				require.Equal(t, target.ID(), e.getNetworkLedger())
				e.TimerEntry()
				closed, validated := e.closedProposerCounts()
				require.Zero(t, closed)
				require.Equal(t, tc.validated, validated)
				require.Equal(t, tc.wantPhase, e.Phase())
				require.Equal(t, tc.wantMode, e.Mode())
				if tc.wantMode == consensus.ModeWrongLedger {
					require.Equal(t, held.ID(), e.prevLedger.ID())
					require.Equal(t, target.ID(), e.wrongLedgerID)
				} else {
					require.Equal(t, target.ID(), e.prevLedger.ID())
				}
			})
		}
	}
}

func TestEngine_ActiveParentProposalPressure(t *testing.T) {
	for _, mode := range []consensus.Mode{consensus.ModeProposing, consensus.ModeObserving} {
		for _, tc := range []struct {
			name                      string
			buffered, sibling, failed bool
		}{
			{name: "buffered held", buffered: true},
			{name: "buffered sibling", buffered: true, sibling: true},
			{name: "fresh held"},
			{name: "fresh sibling", sibling: true},
			{name: "fresh sibling after acquisition failure", sibling: true, failed: true},
		} {
			t.Run(mode.String()+"/"+tc.name, func(t *testing.T) {
				e, a, sibling := startParentRound(t, mode)
				parent := a.lastLCL
				if tc.sibling {
					parent = sibling
				}
				if tc.buffered {
					proposeOnParent(t, e, parent, 2, 0)
				}
				// Select the sibling without validation pressure.
				a.peerLCLs = []consensus.LedgerID{sibling.ID(), sibling.ID()}
				a.now = a.now.Add(time.Second)
				e.TimerEntry()
				require.Equal(t, consensus.ModeWrongLedger, e.Mode())
				require.Equal(t, sibling.ID(), e.wrongLedgerID)
				require.Equal(t, a.lastLCL.ID(), e.prevLedger.ID())
				if !tc.buffered {
					require.Equal(t, consensus.PhaseOpen, e.Phase())
					if tc.failed {
						e.OnLedgerAcquireFailed(sibling.ID())
					}
					a.now = a.now.Add(time.Second)
					proposeOnParent(t, e, parent, 2, 0)
					if tc.sibling {
						require.Len(t, a.proposalsRelayed, 1)
					}
					e.TimerEntry()
				}
				closed, validated := e.closedProposerCounts()
				require.Zero(t, validated)
				if tc.sibling {
					require.Equal(t, 1, closed)
					require.Equal(t, consensus.PhaseEstablish, e.Phase())
					require.Len(t, a.proposalsRelayed, 1)
					require.Equal(t, sibling.ID(), a.proposalsRelayed[0].PreviousLedger)
				} else {
					require.Zero(t, closed)
					require.Equal(t, consensus.PhaseOpen, e.Phase())
					if tc.buffered {
						require.Len(t, a.proposalsRelayed, 1)
					} else {
						require.Empty(t, a.proposalsRelayed)
					}
				}
			})
		}
	}
}

func TestEngine_ActiveParentReturnsToHeld(t *testing.T) {
	for _, mode := range []consensus.Mode{consensus.ModeProposing, consensus.ModeObserving} {
		t.Run(mode.String(), func(t *testing.T) {
			e, a, sibling := startParentRound(t, mode)
			held := a.lastLCL
			for i := byte(2); i <= 5; i++ {
				proposeOnParent(t, e, held, i, 0)
			}
			e.TimerEntry()
			require.Equal(t, consensus.PhaseEstablish, e.Phase())
			proposeOnParent(t, e, sibling, 2, 0)
			a.now = a.now.Add(time.Second)
			validateParent(t, e, sibling, 6)
			e.TimerEntry()
			require.Equal(t, sibling.ID(), e.wrongLedgerID)
			require.Equal(t, 1, e.proposalTracker.count())
			proposeOnParent(t, e, sibling, 2, ^uint32(0))
			require.Zero(t, e.proposalTracker.count())

			a.now = a.now.Add(500 * time.Millisecond)
			validateParent(t, e, held, 2)
			validateParent(t, e, held, 3)
			require.Equal(t, held.ID(), e.getNetworkLedger())
			before := len(a.proposalsRelayed)
			e.TimerEntry()
			require.Equal(t, held.ID(), e.wrongLedgerID)
			require.Equal(t, held.ID(), e.prevLedger.ID())
			require.Equal(t, consensus.ModeWrongLedger, e.Mode())
			require.Equal(t, consensus.PhaseEstablish, e.Phase())
			closed, validated := e.closedProposerCounts()
			require.Equal(t, 4, closed)
			require.Equal(t, 2, validated)
			require.Equal(t, 4, e.state.CloseTimes.Peers[held.CloseTime().Add(10*time.Second)])
			e.TimerEntry()
			require.Len(t, a.proposalsRelayed, before+4)
			for _, p := range a.proposalsRelayed[before:] {
				require.Equal(t, held.ID(), p.PreviousLedger)
			}
		})
	}
}
