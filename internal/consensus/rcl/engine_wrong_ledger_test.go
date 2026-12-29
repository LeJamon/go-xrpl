package rcl

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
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
