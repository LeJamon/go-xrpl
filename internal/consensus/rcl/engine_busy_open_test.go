package rcl

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestBusyLedgerOpenTime(t *testing.T) {
	const ms = time.Millisecond
	const us = time.Microsecond
	check := func(t *testing.T, previous, open time.Duration, peers int, pending, wantClose bool) {
		t.Helper()
		a := newMockAdaptor()
		a.now = protocol.FromRippleTime(800_000_031)
		parent := &resolutionLedger{
			mockLedger: &mockLedger{id: consensus.LedgerID{101}, seq: 101, closeTime: a.now.Add(-time.Second)},
			resolution: 10 * time.Second, closeAgree: true,
		}
		require.NoError(t, a.StoreLedger(parent))
		a.validatedLedgerHashOverride = parent.ID()
		a.setTrusted([]consensus.NodeID{{2}, {3}, {4}, {5}})
		if pending {
			a.pendingTxs = [][]byte{{1}}
		}
		cfg := DefaultConfig()
		cfg.ManualTick, cfg.Clock = true, a.Now
		e := NewEngine(a, cfg)
		require.NoError(t, e.Start(t.Context()))
		t.Cleanup(func() { require.NoError(t, e.Stop()) })
		round := consensus.RoundID{Seq: 102, ParentHash: parent.ID()}
		require.NoError(t, e.StartRound(round, true))
		e.prevRoundTime, e.prevProposers = previous, 4
		a.now = a.now.Add(open)
		for i := range peers {
			p := &consensus.Proposal{
				Round: round, PreviousLedger: parent.ID(), NodeID: consensus.NodeID{byte(i + 2)},
				CloseTime: a.now.Truncate(time.Second), Timestamp: a.now,
			}
			require.NoError(t, e.OnProposal(p, uint64(i+1)))
		}
		e.TimerEntry()
		if !wantClose {
			require.Equal(t, consensus.PhaseOpen, e.Phase())
			require.Empty(t, a.proposalsBroadcast)
			return
		}
		require.Equal(t, consensus.PhaseEstablish, e.Phase())
		require.Len(t, a.proposalsBroadcast, 1)
		p := a.proposalsBroadcast[0]
		require.Zero(t, p.Position)
		require.Equal(t, round, p.Round)
		require.Equal(t, a.now, p.CloseTime)
		require.Equal(t, e.ourTxSet.ID(), p.TxSet)
		require.Equal(t, 1, e.ourTxSet.Size())
	}

	for _, previous := range []time.Duration{6000 * ms, 6000*ms + 800*us, 6001 * ms} {
		for _, open := range []time.Duration{3*time.Second - us, 3 * time.Second, 3*time.Second + 499*us, 3*time.Second + 500*us} {
			t.Run(fmt.Sprintf("previous=%s/open=%s", previous, open), func(t *testing.T) {
				check(t, previous, open, 0, true, open >= 3*time.Second)
			})
		}
	}
	t.Run("minimum", func(t *testing.T) {
		check(t, 3999*ms, 2*time.Second-us, 0, true, false)
		check(t, 4001*ms, 2*time.Second, 0, true, true)
	})
	t.Run("peer pressure", func(t *testing.T) {
		check(t, 6001*ms, time.Second, 2, true, false)
		check(t, 6001*ms, time.Second, 3, true, true)
	})
	t.Run("idle", func(t *testing.T) {
		check(t, 6001*ms, 3*time.Second, 0, false, false)
	})
}
