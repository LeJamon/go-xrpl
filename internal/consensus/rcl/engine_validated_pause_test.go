package rcl

import (
	"errors"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

type pauseLedgerAdaptor struct {
	*mockAdaptor
	validated uint32
	pending   bool
}

func (a *pauseLedgerAdaptor) GetValidatedLedgerIndex() uint32 { return a.validated }

func (a *pauseLedgerAdaptor) GetTxSet(id consensus.TxSetID) (consensus.TxSet, error) {
	if a.pending && id == (consensus.TxSetID{1}) {
		return nil, errors.New("transaction set pending")
	}
	return a.mockAdaptor.GetTxSet(id)
}

func TestValidatedIndexWithoutCachedLedger(t *testing.T) {
	a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: 102}
	a.now = time.Unix(1_800_000_000, 0).UTC()
	a.validatedLedgerHashOverride = consensus.LedgerID{102}
	require.NotContains(t, a.ledgers, a.GetValidatedLedgerHash())
	e := NewEngine(a, DefaultConfig())
	current := a.lastLCL
	require.Equal(t, uint32(100), current.Seq())
	require.False(t, e.isCurrentPreferredLCLLocked(current))

	peer := consensus.NodeID{2}
	e.validationTracker = NewValidationTracker(1)
	e.validationTracker.SetNow(a.Now)
	e.validationTracker.setTrusted([]consensus.NodeID{peer})
	tip, chain := buildChain(100, 'b')
	e.validationTracker.setLedgerAncestryProvider(newTestProvider(chain))
	fork := consensus.LedgerID(tip.hash)
	require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, fork, 100, a.now)))
	for _, tc := range []struct {
		minSeq uint32
		want   consensus.LedgerID
	}{
		{101, current.ID()},
		{100, fork},
		{99, fork},
	} {
		a.validated = tc.minSeq
		a.validatedLedgerHashOverride = consensus.LedgerID{byte(tc.minSeq)}
		require.NotContains(t, a.ledgers, a.GetValidatedLedgerHash())
		preferred, ok := e.validationPreferredForLedgerLocked(current)
		require.True(t, ok)
		require.Equal(t, tc.want, preferred, "minimum sequence %d", tc.minSeq)
	}
}

func TestPauseWithValidatedLedger(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		movedOn, pending, cacheMiss bool
		validated                   uint32
	}{
		{"moved on", true, false, false, 99},
		{"moved on with acquisition pending", true, true, false, 99},
		{"moved on without cached history", true, false, true, 99},
		{"ordinary acceptance", false, false, false, 99},
		{"ordinary acceptance without a validated ledger", false, false, false, 0},
		{"moved on without a validated ledger", true, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: tc.validated, pending: tc.pending}
			a.now = time.Unix(1_800_000_000, 0).UTC()
			peer, laggard := consensus.NodeID{2}, consensus.NodeID{3}
			a.setTrusted([]consensus.NodeID{a.nodeID, peer, laggard})
			a.quorum, a.maxDisallowedSeq = 3, 99
			parent := &mockLedger{id: consensus.LedgerID{99}, seq: 99, closeTime: a.now.Add(-10 * time.Second)}
			a.lastLCL, a.ledgers[parent.ID()] = parent, parent
			if tc.validated != 0 {
				a.validatedLedgerHashOverride = parent.ID()
			}

			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			_, chain := buildChain(101, 0)
			e.SetLedgerAncestryProvider(newTestProvider(chain))
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			require.NoError(t, e.StartRound(consensus.RoundID{Seq: 100, ParentHash: parent.ID()}, true))

			closeWithPeer := func(node consensus.NodeID, set consensus.TxSetID) {
				t.Helper()
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.True(t, e.IsProposing())
				e.mu.Lock()
				e.closeLedger()
				e.mu.Unlock()
				require.Empty(t, e.ourTxSet.Txs())
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					NodeID: node, Round: e.state.Round, PreviousLedger: a.lastLCL.ID(),
					CloseTime: a.now, Timestamp: a.now, TxSet: set,
				}, uint64(node[0])))
			}

			require.True(t, e.validationTracker.Add(&consensus.Validation{
				NodeID: laggard, LedgerID: parent.ID(), LedgerSeq: 99, SignTime: a.now, SeenTime: a.now,
			}))
			if tc.movedOn {
				tx := consensus.TxID{1}
				other, err := a.BuildTxSet([][]byte{tx[:]})
				require.NoError(t, err)
				closeWithPeer(laggard, other.ID())
				if tc.pending {
					require.Contains(t, a.txSetsRequested, other.ID())
					require.Zero(t, e.disputeTracker.count())
				} else {
					require.Equal(t, 1, e.disputeTracker.count())
				}
			} else {
				closeWithPeer(peer, consensus.TxSetID{})
			}

			child := &mockLedger{id: consensus.LedgerID{100}, seq: 100, parentID: parent.ID(), closeTime: a.now}
			a.ledgers[child.ID()] = child
			a.now = a.now.Add(5 * time.Second)
			require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, child.ID(), 100, a.now)))
			require.Equal(t, 1, e.validationTracker.proposersFinished(parent))
			agree, disagree := e.countAgreement()
			want := consensusStateYes
			if tc.movedOn {
				want = consensusStateMovedOn
			}
			state, finished := e.checkConsensusState(5*time.Second, agree, agree+disagree)
			require.Equal(t, want, state)
			require.Equal(t, 1, finished)
			e.TimerEntry()
			require.Equal(t, child.ID(), a.lastLCL.ID())
			require.Equal(t, tc.validated, e.validatedSeqLocked())
			if tc.movedOn {
				require.Empty(t, a.validationsBroadcast)
				require.Zero(t, e.ourLastValidatedSeq)
			} else {
				require.Len(t, a.validationsBroadcast, 1)
				require.Equal(t, uint32(100), e.ourLastValidatedSeq)
			}
			if tc.cacheMiss {
				delete(a.ledgers, parent.ID())
			}

			before := len(a.validationsBroadcast)
			a.now = a.now.Add(5 * time.Second)
			closeWithPeer(peer, consensus.TxSetID{})
			a.now = a.now.Add(2100 * time.Millisecond)
			require.Equal(t, tc.validated, e.validatedSeqLocked())
			e.TimerEntry()
			require.Equal(t, uint32(99), a.GetMaxDisallowedLedgerSeq())
			if tc.validated != 0 {
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, child.ID(), a.lastLCL.ID())
				require.Len(t, a.validationsBroadcast, before)
			} else {
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.Equal(t, uint32(101), a.lastLCL.Seq())
				require.Len(t, a.validationsBroadcast, before+1)
				require.Equal(t, uint32(101), a.validationsBroadcast[before].LedgerSeq)
			}
		})
	}
}
