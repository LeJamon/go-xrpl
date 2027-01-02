package rcl

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/consensus"
)

type negativeUNLAdaptor struct {
	*mockAdaptor
	bySeq   map[uint32][]consensus.NodeID
	network uint32
}

func (a *negativeUNLAdaptor) NetworkValidatedLedgerSeq() uint32 { return a.network }

func (a *negativeUNLAdaptor) SetNegativeUNL(prev consensus.Ledger) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.bySeq[prev.Seq()]
	if slices.Equal(a.negativeUNL, next) {
		return false
	}
	a.negativeUNL = next
	return true
}

func TestEngine_NegativeUNLFollowsRoundStart(t *testing.T) {
	const startSeq, switchSeq = 100, 105
	onStart, onAccept, onSwitch := consensus.NodeID{0xA0}, consensus.NodeID{0xA1}, consensus.NodeID{0xA5}

	switchTo := func(t *testing.T, e *Engine, id consensus.LedgerID) {
		t.Helper()
		result, err := e.TrySwitchToLedger(id)
		require.NoError(t, err)
		require.Equal(t, consensus.LedgerSwitchAccepted, result)
		require.Equal(t, consensus.ModeSwitchedLedger, e.Mode())
	}
	acceptOutOfSync := func(t *testing.T, e *Engine, a *mockAdaptor) {
		t.Helper()
		driveToEstablish(t, e, a)
		e.mu.Lock()
		e.acceptLedger(consensus.ResultSuccess)
		e.mu.Unlock()
		require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
		require.Equal(t, consensus.PhaseAccepted, e.Phase())
	}
	tests := []struct {
		name string
		run  func(t *testing.T, e *Engine, a *mockAdaptor, target consensus.Ledger)
		want consensus.NodeID
	}{
		{
			name: "engine start and first round",
			run:  func(*testing.T, *Engine, *mockAdaptor, consensus.Ledger) {},
			want: onStart,
		},
		{
			name: "round accepted out of sync",
			run: func(t *testing.T, e *Engine, a *mockAdaptor, _ consensus.Ledger) {
				acceptOutOfSync(t, e, a)
			},
			want: onAccept,
		},
		{
			name: "switch during the round to an unvalidated ledger",
			run: func(t *testing.T, e *Engine, a *mockAdaptor, target consensus.Ledger) {
				a.peerLCLs = []consensus.LedgerID{target.ID(), target.ID()}
				switchTo(t, e, target.ID())
			},
			want: onStart,
		},
		{
			name: "round after that switch",
			run: func(t *testing.T, e *Engine, a *mockAdaptor, target consensus.Ledger) {
				a.peerLCLs = []consensus.LedgerID{target.ID(), target.ID()}
				switchTo(t, e, target.ID())
				require.NoError(t, e.StartRound(consensus.RoundID{Seq: switchSeq + 1, ParentHash: target.ID()}, true))
			},
			want: onSwitch,
		},
		{
			name: "switch during the round to the validated ledger",
			run: func(t *testing.T, e *Engine, a *mockAdaptor, target consensus.Ledger) {
				a.validatedLedgerHashOverride = target.ID()
				switchTo(t, e, target.ID())
			},
			want: onStart,
		},
		{
			name: "switch by the timer during the round, far behind the network",
			run: func(t *testing.T, e *Engine, a *mockAdaptor, target consensus.Ledger) {
				a.peerLCLs = []consensus.LedgerID{target.ID(), target.ID()}
				e.TimerEntry()
				require.Equal(t, consensus.ModeSwitchedLedger, e.Mode())
				require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
			},
			want: onStart,
		},
		{
			name: "switch between two rounds",
			run: func(t *testing.T, e *Engine, a *mockAdaptor, target consensus.Ledger) {
				acceptOutOfSync(t, e, a)
				a.validatedLedgerHashOverride = target.ID()
				switchTo(t, e, target.ID())
			},
			want: onSwitch,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &negativeUNLAdaptor{mockAdaptor: newMockAdaptor(), network: switchSeq + 5, bySeq: map[uint32][]consensus.NodeID{
				startSeq:     {onStart},
				startSeq + 1: {onAccept},
				switchSeq:    {onSwitch},
			}}
			target := chainLedger(switchSeq, 0xB5, 0xB4)
			a.ledgers[target.ID()] = target
			config := DefaultConfig()
			config.ManualTick = true
			e := NewEngine(a, config)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			require.Equal(t, map[consensus.NodeID]bool{onStart: true}, e.validationTracker.negUNL)
			require.NoError(t, e.StartRound(consensus.RoundID{Seq: startSeq + 1, ParentHash: consensus.LedgerID{1}}, true))

			tc.run(t, e, a.mockAdaptor, target)

			require.Equal(t, []consensus.NodeID{tc.want}, a.GetNegativeUNL())
			require.Equal(t, map[consensus.NodeID]bool{tc.want: true}, e.validationTracker.negUNL)
		})
	}
}

func TestEngine_FollowerNegativeUNLWhileRoundsAreOnHold(t *testing.T) {
	const startSeq, firstHeldSeq, lastHeldSeq, ticks = 100, 105, 110, 60
	onStart, onFirst, onLast, onCaughtUp := consensus.NodeID{0xA0}, consensus.NodeID{0xA5}, consensus.NodeID{0xAA}, consensus.NodeID{0xC0}

	type follower struct {
		tick     func()
		network  func(seq uint32)
		switchTo func(seq uint32)
		start    func(seq uint32)
	}
	tests := []struct {
		name string
		run  func(f follower)
		want consensus.NodeID
	}{
		{
			name: "switch out of a round on hold",
			run: func(f follower) {
				f.tick()
				f.switchTo(firstHeldSeq)
			},
			want: onFirst,
		},
		{
			name: "two switches between ticks",
			run: func(f follower) {
				f.tick()
				f.switchTo(firstHeldSeq)
				f.switchTo(lastHeldSeq)
			},
			want: onLast,
		},
		{
			name: "switch during a resumed round",
			run: func(f follower) {
				f.tick()
				f.network(startSeq + 1)
				f.tick()
				f.switchTo(firstHeldSeq)
			},
			want: onStart,
		},
		{
			name: "switch during a round started after the hold",
			run: func(f follower) {
				f.tick()
				f.start(startSeq + 1)
				f.switchTo(firstHeldSeq)
			},
			want: onStart,
		},
		{
			name: "round ended after catching up",
			run: func(f follower) {
				f.tick()
				f.switchTo(firstHeldSeq)
				f.tick()
				f.switchTo(lastHeldSeq)
				f.network(lastHeldSeq + 1)
				for range ticks {
					f.tick()
				}
			},
			want: onCaughtUp,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &negativeUNLAdaptor{mockAdaptor: newMockAdaptor(), network: lastHeldSeq + 5, bySeq: map[uint32][]consensus.NodeID{
				startSeq:     {onStart},
				firstHeldSeq: {onFirst},
				lastHeldSeq:  {onLast},
			}}
			for seq := range uint32(ticks) {
				a.bySeq[lastHeldSeq+1+seq] = []consensus.NodeID{onCaughtUp}
			}
			a.validator = false
			a.SetOperatingMode(consensus.OpModeTracking)

			config := DefaultConfig()
			config.ManualTick = true
			config.Clock = a.Now
			e := NewEngine(a, config)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			f := follower{
				tick: func() {
					a.mu.Lock()
					a.now = a.now.Add(time.Second)
					a.mu.Unlock()
					e.TimerEntry()
				},
				network: func(seq uint32) { a.network = seq },
				switchTo: func(seq uint32) {
					t.Helper()
					target := chainLedger(seq, byte(seq), byte(seq-1))
					a.ledgers[target.ID()] = target
					a.validatedLedgerHashOverride = target.ID()
					result, err := e.TrySwitchToLedger(target.ID())
					require.NoError(t, err)
					require.Equal(t, consensus.LedgerSwitchAccepted, result)
				},
				start: func(seq uint32) {
					t.Helper()
					require.NoError(t, e.StartRound(consensus.RoundID{Seq: seq, ParentHash: consensus.LedgerID{1}}, false))
				},
			}
			f.start(startSeq + 1)

			tc.run(f)

			require.Equal(t, []consensus.NodeID{tc.want}, a.GetNegativeUNL())
			require.Equal(t, map[consensus.NodeID]bool{tc.want: true}, e.validationTracker.negUNL)
		})
	}
}
