package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/stretchr/testify/require"
)

func TestEngine_WrongLedgerFollowsWantedLedgerProposals(t *testing.T) {
	validator := consensus.NodeID{2}
	adaptor, engine := newManualEngine(t, validator)
	ours, wanted := adaptor.lastLCL.ID(), consensus.LedgerID{0xEE}
	require.NoError(t, engine.StartRound(consensus.RoundID{Seq: 101, ParentHash: ours}, true))
	require.NoError(t, engine.OnValidation(makeTrustedValidation(validator, wanted, 101, adaptor.Now()), 1))
	engine.TimerEntry()
	require.Equal(t, consensus.ModeWrongLedger, engine.Mode())

	propose := func(parent consensus.LedgerID, position uint32) *consensus.Proposal {
		proposal := &consensus.Proposal{
			NodeID: validator, PreviousLedger: parent, Position: position, CloseTime: adaptor.Now(), Timestamp: adaptor.Now(),
		}
		require.NoError(t, engine.OnProposal(proposal, 1))
		return proposal
	}

	propose(ours, 0)
	require.Empty(t, adaptor.proposalsRelayed)
	require.Empty(t, engine.proposalTracker.all())

	proposal := propose(wanted, 1)
	require.Equal(t, []*consensus.Proposal{proposal}, adaptor.proposalsRelayed)
	closed, validated := engine.closedProposerCounts()
	require.Equal(t, 1, closed)
	require.Equal(t, 1, validated)

	engine.OnLedgerAcquireFailed(wanted)
	propose(ours, 2)
	require.Len(t, adaptor.proposalsRelayed, 1)
}

type wrongLedgerRound struct {
	*Engine
	adaptor    *mockAdaptor
	clock      *fakeClock
	validators []consensus.NodeID
}

func newWrongLedgerRound(t *testing.T, lcl consensus.Ledger, ancestry LedgerAncestryProvider) *wrongLedgerRound {
	t.Helper()
	adaptor := newMockAdaptor()
	validators := []consensus.NodeID{{2}, {3}, {4}, {5}, {6}}
	adaptor.setTrusted(validators)
	adaptor.quorum = len(validators)
	if lcl != nil {
		require.NoError(t, adaptor.StoreLedger(lcl))
	}
	parent := adaptor.lastLCL
	parent.(*mockLedger).closeTime = adaptor.now.Add(-20 * time.Second)
	adaptor.validatedLedgerHashOverride = parent.ID()

	clock := &fakeClock{t: adaptor.now}
	config := DefaultConfig()
	config.ManualTick = true
	config.Clock = clock.now
	engine := NewEngine(adaptor, config)
	engine.SetLedgerAncestryProvider(ancestry)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	require.NoError(t, engine.StartRound(consensus.RoundID{Seq: parent.Seq() + 1, ParentHash: parent.ID()}, true))
	engine.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, engine.Phase())
	return &wrongLedgerRound{engine, adaptor, clock, validators}
}

func (r *wrongLedgerRound) tick(after time.Duration) {
	r.clock.advance(after)
	r.adaptor.mu.Lock()
	r.adaptor.now = r.adaptor.now.Add(after)
	r.adaptor.mu.Unlock()
	r.TimerEntry()
}

func (r *wrongLedgerRound) validate(t *testing.T, id consensus.LedgerID, seq uint32, validators ...consensus.NodeID) {
	t.Helper()
	for _, node := range validators {
		require.NoError(t, r.OnValidation(makeTrustedValidation(node, id, seq, r.adaptor.Now()), 1))
	}
}

func (r *wrongLedgerRound) propose(t *testing.T, txSet consensus.TxSetID, validators ...consensus.NodeID) {
	t.Helper()
	for _, node := range validators {
		require.NoError(t, r.OnProposal(&consensus.Proposal{
			NodeID: node, PreviousLedger: r.prevLedger.ID(), TxSet: txSet, CloseTime: r.adaptor.Now(), Timestamp: r.adaptor.Now(),
		}, 1))
	}
}

func TestEngine_AcceptedRoundLeavesWrongLedger(t *testing.T) {
	wanted := chainLedger(101, 0xEE, 0xED)
	start := func(t *testing.T) *wrongLedgerRound {
		round := newWrongLedgerRound(t, nil, nil)
		round.propose(t, round.ourTxSet.ID(), round.validators...)
		round.adaptor.buildLedgerHook = func() {
			round.validate(t, wanted.ID(), wanted.Seq(), round.validators[0])
		}
		round.tick(3 * time.Second)
		require.Equal(t, uint32(101), round.prevLedger.Seq())
		require.Equal(t, consensus.ModeWrongLedger, round.Mode())
		require.Len(t, round.adaptor.ledgersRequested, 1)

		round.tick(time.Second)
		require.Equal(t, consensus.ModeWrongLedger, round.Mode())
		require.Len(t, round.adaptor.ledgersRequested, 2)
		return round
	}

	t.Run("wanted ledger arrives", func(t *testing.T) {
		round := start(t)
		round.adaptor.ledgers[wanted.ID()] = wanted

		round.tick(time.Second)

		require.Equal(t, consensus.ModeSwitchedLedger, round.Mode())
		require.Equal(t, wanted.ID(), round.prevLedger.ID())
	})

	t.Run("preference returns", func(t *testing.T) {
		round := start(t)
		ours := round.prevLedger
		round.validate(t, ours.ID(), ours.Seq(), round.validators[1:]...)

		round.tick(time.Second)
		require.Equal(t, consensus.ModeObserving, round.Mode())

		round.tick(20 * time.Second)
		require.NotEqual(t, consensus.PhaseAccepted, round.Phase())
		require.Equal(t, ours.ID(), round.prevLedger.ID())
		require.Equal(t, uint32(102), round.state.Round.Seq)
	})
}

func TestEngine_RoundResumesWhenPreferenceReturns(t *testing.T) {
	round := newWrongLedgerRound(t, nil, nil)
	ours := round.prevLedger
	peerSet, err := round.adaptor.BuildTxSet([][]byte{{1, 2, 3}})
	require.NoError(t, err)
	require.NotEqual(t, round.ourTxSet.ID(), peerSet.ID())
	round.validate(t, consensus.LedgerID{0xEE}, 101, round.validators[0])
	round.tick(time.Second)
	require.Equal(t, consensus.ModeWrongLedger, round.Mode())
	round.propose(t, peerSet.ID(), round.validators[1:]...)
	round.propose(t, round.ourTxSet.ID(), round.validators[0])
	require.Empty(t, round.proposalTracker.all())

	round.validate(t, ours.ID(), ours.Seq(), round.validators[1:]...)
	round.tick(time.Second)
	require.Equal(t, consensus.ModeObserving, round.Mode())
	require.True(t, round.state.HaveCorrectLCL)
	require.Len(t, round.proposalTracker.all(), len(round.validators))
	require.Len(t, round.disputeTracker.dispute(peerSet.TxIDs()[0]).Votes, len(round.validators))

	for range 3 {
		round.tick(time.Second)
	}
	require.Equal(t, uint32(101), round.prevLedger.Seq())
	require.Equal(t, peerSet.ID(), round.prevLedger.TxSetID())
}

func TestEngine_ExpiredValidationsKeepWrongLedger(t *testing.T) {
	round := newWrongLedgerRound(t, nil, nil)
	wanted := consensus.LedgerID{0xEE}
	round.validate(t, wanted, 101, round.validators[0])
	round.tick(time.Second)
	require.Equal(t, consensus.ModeWrongLedger, round.Mode())

	round.tick(time.Hour)

	_, ok := round.validationPreferredLocked()
	require.False(t, ok)
	require.Equal(t, consensus.ModeWrongLedger, round.Mode())
	require.Equal(t, wanted, round.wrongLedgerID)
}

func TestEngine_RefusedBuildKeepsAskingForValidatedLedger(t *testing.T) {
	builder := ledgertrietest.NewTestLedgerBuilder()
	parent, validated := builder.Build("aaaa"), builder.Build("aaaab")
	ancestry := newMapAncestryProvider()
	ancestry.add(validated)
	round := newWrongLedgerRound(t, &mockLedger{id: parent.ID(), seq: parent.Seq()}, ancestry)
	round.propose(t, round.ourTxSet.ID(), round.validators...)
	round.adaptor.buildLedgerHook = func() {
		round.validate(t, validated.ID(), validated.Seq(), round.validators...)
	}

	round.tick(3 * time.Second)
	for requests := 1; requests <= 3; requests++ {
		require.Equal(t, consensus.ModeWrongLedger, round.Mode())
		require.Equal(t, parent.ID(), round.prevLedger.ID())
		require.Len(t, round.adaptor.ledgersRequested, requests)
		round.OnLedgerAcquireFailed(validated.ID())
		round.tick(time.Second)
	}

	round.adaptor.ledgers[validated.ID()] = &mockLedger{
		id: validated.ID(), seq: validated.Seq(), parentID: parent.ID(), closeTime: round.adaptor.Now(),
	}
	round.tick(time.Second)
	require.Equal(t, consensus.ModeSwitchedLedger, round.Mode())
	require.Equal(t, validated.ID(), round.prevLedger.ID())
}
