package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type idleLedger struct{ *reporterLedger }

func (*idleLedger) CloseTimeResolution() time.Duration { return 10 * time.Second }

func TestIdleLedgerCloseAge(t *testing.T) {
	const ms = time.Millisecond
	base := protocol.FromRippleTime(800_000_000)
	observed := base.Add(1900 * ms)
	for _, tc := range []struct {
		name           string
		stored         time.Duration
		agree, propose bool
		closeAt        time.Duration
	}{
		{"parent plus one", time.Second, true, true, 21 * time.Second},
		{"no agreement", 10 * time.Second, false, true, 21 * time.Second},
		{"observer", 10 * time.Second, false, false, 21 * time.Second},
		{"stored close", 10 * time.Second, true, true, 30 * time.Second},
	} {
		for _, sample := range []time.Duration{0, 20999 * ms, 21000 * ms, 21100 * ms, 21900 * ms, 29999 * ms, 30000 * ms} {
			t.Run(tc.name+"/"+sample.String(), func(t *testing.T) {
				a := newMockAdaptor()
				a.now = observed.Add(6 * time.Second)
				parent := &idleLedger{&reporterLedger{
					mockLedger: &mockLedger{id: consensus.LedgerID{101}, seq: 101, closeTime: base.Add(tc.stored)},
					closeAgree: tc.agree, parentCloseTime: base,
				}}
				require.NoError(t, a.StoreLedger(parent))
				a.validatedLedgerHashOverride = parent.ID()
				clock := &fakeClock{t: a.now}
				cfg := DefaultConfig()
				cfg.ManualTick, cfg.Clock = true, clock.now
				e := NewEngine(a, cfg)
				require.NoError(t, e.Start(t.Context()))
				t.Cleanup(func() { require.NoError(t, e.Stop()) })
				round := consensus.RoundID{Seq: 102, ParentHash: parent.ID()}
				require.NoError(t, e.StartRound(round, tc.propose))
				e.prevCloseTime, e.prevRoundTime, e.prevProposers = observed, 6*time.Second, 4

				a.now = base.Add(sample)
				clock.advance(max(time.Millisecond, a.now.Sub(clock.now())))
				e.TimerEntry()
				if sample < tc.closeAt {
					require.Equal(t, consensus.PhaseOpen, e.Phase())
					require.Empty(t, a.proposalsBroadcast)
					return
				}
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Zero(t, e.ourTxSet.Size())
				if !tc.propose {
					require.Equal(t, consensus.ModeObserving, e.Mode())
					require.Empty(t, a.proposalsBroadcast)
					return
				}
				require.Len(t, a.proposalsBroadcast, 1)
				p := a.proposalsBroadcast[0]
				require.Zero(t, p.Position)
				require.Equal(t, round, p.Round)
				require.Equal(t, a.now, p.CloseTime)
				require.Equal(t, e.ourTxSet.ID(), p.TxSet)
			})
		}
	}
}
