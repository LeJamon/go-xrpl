package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

type parentChangeAdaptor struct {
	*mockAdaptor
	busy bool
}

func (a *parentChangeAdaptor) GetPendingTxs() [][]byte {
	// Trigger the first close, then propose the empty set in both roles.
	if a.busy {
		a.busy = false
		return [][]byte{{1}}
	}
	return nil
}

func (*parentChangeAdaptor) CloseTimeResolution() time.Duration     { return 10 * time.Second }
func (*parentChangeAdaptor) PrevCloseTimeResolution() time.Duration { return 10 * time.Second }

func TestEngine_EstablishOnPreferredParentChange(t *testing.T) {
	const second = time.Second
	for _, role := range []consensus.Mode{consensus.ModeProposing, consensus.ModeObserving} {
		for _, tc := range []struct {
			name        string
			buffered    int
			availableAt time.Duration
			splitClose  bool
			wantAt      time.Duration
		}{
			{name: "four positions", buffered: 4, wantAt: 2 * second},
			{name: "one position", buffered: 1, wantAt: 2 * second},
			{name: "no positions", wantAt: 15*second + time.Millisecond},
			{name: "available immediately", buffered: 4, availableAt: second, wantAt: 3 * second},
			{name: "available on next tick", buffered: 4, availableAt: 2 * second, wantAt: 4 * second},
			{name: "no close time agreement", buffered: 4, splitClose: true},
		} {
			t.Run(role.String()+"/"+tc.name, func(t *testing.T) {
				closeTime := time.Unix(1_750_000_000, 0).UTC()
				a := &parentChangeAdaptor{mockAdaptor: newMockAdaptor(), busy: true}
				a.validator = role == consensus.ModeProposing
				a.quorum = 7
				for i := byte(2); i <= 9; i++ {
					a.trusted[consensus.NodeID{i}] = true
				}
				if a.validator {
					a.trusted[a.nodeID] = true
				}
				held := a.lastLCL.(*mockLedger)
				held.closeTime = closeTime.Add(-10 * second)
				held.parentID = consensus.LedgerID{99}
				preferred := &mockLedger{id: consensus.LedgerID{2}, seq: held.seq, parentID: held.parentID, closeTime: held.closeTime}
				a.now = held.closeTime
				cfg := DefaultConfig()
				cfg.ManualTick = true
				cfg.Clock = a.Now
				e := NewEngine(a, cfg)
				require.NoError(t, e.Start(t.Context()))
				t.Cleanup(func() { require.NoError(t, e.Stop()) })
				round := consensus.RoundID{Seq: held.Seq() + 1, ParentHash: held.ID()}
				require.NoError(t, e.StartRound(round, a.validator))
				a.now = closeTime
				e.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, role, e.Mode())
				require.Empty(t, e.ourTxSet.Txs())

				a.now = closeTime.Add(500 * time.Millisecond)
				for i := 0; i < 4+tc.buffered; i++ {
					vote := closeTime
					if i >= 4 {
						round.ParentHash = preferred.ID()
						if tc.splitClose && i >= 6 {
							vote = vote.Add(10 * second)
						}
					}
					require.NoError(t, e.OnProposal(&consensus.Proposal{
						Round: round, PreviousLedger: round.ParentHash, NodeID: consensus.NodeID{byte(i + 2)},
						CloseTime: vote, Timestamp: a.Now(),
					}, uint64(i+2)))
				}
				a.now = closeTime.Add(second)
				result, err := e.ProcessVerifiedValidation(&consensus.Validation{
					LedgerID: preferred.ID(), LedgerSeq: preferred.Seq(), NodeID: consensus.NodeID{6},
					SignTime: a.Now(), SeenTime: a.Now(), Full: true,
				}, consensus.ValidationOrigin{PeerID: 6})
				require.NoError(t, err)
				require.Equal(t, consensus.ValidationCurrent, result.Status)
				require.Equal(t, preferred.ID(), e.getNetworkLedger())

				wantParent := held.ID()
				for _, elapsed := range []time.Duration{second, 2 * second, 3 * second, 4 * second, 15 * second, 15*second + time.Millisecond} {
					a.now = closeTime.Add(elapsed)
					if elapsed == tc.availableAt {
						a.ledgers[preferred.ID()] = preferred
						wantParent = preferred.ID()
					}
					e.TimerEntry()
					if elapsed == second {
						require.Equal(t, tc.buffered, e.proposalTracker.count())
						if tc.availableAt != second {
							require.Equal(t, consensus.ModeWrongLedger, e.Mode())
							require.Equal(t, preferred.ID(), e.wrongLedgerID)
							require.Equal(t, held.ID(), e.prevLedger.ID())
						}
					}
					if elapsed == tc.wantAt {
						require.Equal(t, round.Seq, a.lastLCL.Seq())
						require.Equal(t, wantParent, a.lastLCL.ParentID())
						require.Equal(t, closeTime, a.lastLCL.CloseTime())
						break
					}
					require.Same(t, held, a.lastLCL, elapsed.String())
				}
				if a.validator {
					require.Len(t, a.bowOuts(), 1)
					require.Equal(t, held.ID(), a.bowOuts()[0].PreviousLedger)
				} else {
					require.Empty(t, a.bowOuts())
				}
			})
		}
	}
}
