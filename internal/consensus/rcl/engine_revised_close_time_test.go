package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRevisedProposalUsesSelectedCloseTime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		offset    time.Duration
		changeSet bool
	}{
		{"unrounded refresh", 2 * time.Second, false},
		{"unrounded set change and refresh", 2 * time.Second, true},
		{"aligned refresh", 0, false},
		{"aligned set change and refresh", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := protocol.FromRippleTime(853_315_200)
			start := selected.Add(tc.offset)
			a := newMockAdaptor()
			parent := &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: selected.Add(-30 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			require.NoError(t, a.StoreLedger(parent))
			a.setTrusted([]consensus.NodeID{{1}, {2}, {3}, {4}})
			a.quorum = 4
			a.validatedLedgerHashOverride = parent.ID()
			a.now = start.Add(-10 * time.Second)
			x, y := makeTxID('X'), makeTxID('Y')
			a.pendingTxs = [][]byte{x[:]}

			cfg := DefaultConfig()
			cfg.Clock = a.Now
			cfg.ManualTick = true
			e := NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
			require.NoError(t, e.StartRound(round, true))
			require.Equal(t, 10*time.Second, e.currentCloseTimeResolution())

			send := func(elapsed time.Duration, seq uint32, common ...consensus.TxID) {
				t.Helper()
				a.now = start.Add(elapsed)
				for peer := byte(2); peer <= 4; peer++ {
					// Each peer has a unique extra transaction to keep the round open.
					set := buildMockTxSet(consensus.TxSetID{byte(seq), peer}, append(common, makeTxID(peer))...)
					a.txSets[set.ID()] = set
					require.NoError(t, e.OnProposal(&consensus.Proposal{
						Round: round, PreviousLedger: parent.ID(), NodeID: consensus.NodeID{peer},
						Position: seq, TxSet: set.ID(), CloseTime: selected, Timestamp: a.now,
					}, uint64(peer)))
				}
			}
			tick := func(elapsed time.Duration, seq uint32, closeTime time.Time, txs ...consensus.TxID) {
				t.Helper()
				a.now = start.Add(elapsed)
				e.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Len(t, a.proposalsBroadcast, int(seq)+1)
				p := a.proposalsBroadcast[seq]
				require.Equal(t, seq, p.Position)
				require.Equal(t, e.ourTxSet.ID(), p.TxSet)
				require.ElementsMatch(t, txs, e.ourTxSet.TxIDs())
				assert.Equal(t, protocol.RippleSeconds(closeTime), protocol.RippleSeconds(p.CloseTime), "at %s", elapsed)
			}

			tick(0, 0, start, x)
			send(100*time.Millisecond, 0, x)
			tick(time.Second, 0, start, x)
			tick(2*time.Second, 0, start, x)
			if tc.changeSet {
				send(2300*time.Millisecond, 1, x, y)
				tick(3*time.Second, 1, selected, x, y)
				tick(14*time.Second, 1, selected, x, y)
				tick(15*time.Second, 2, selected, x, y)
			} else {
				tick(11*time.Second, 0, start, x)
				tick(11999*time.Millisecond, 0, start, x)
				tick(12*time.Second, 1, selected, x)
				tick(13*time.Second, 1, selected, x)
			}
		})
	}
}
