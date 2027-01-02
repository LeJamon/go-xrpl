package rcl

import (
	"context"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestLastPeerExpiryAtAcceptance(t *testing.T) {
	start := protocol.FromRippleTime(800_000_000)
	later := start.Add(10 * time.Second)
	for _, tc := range []struct {
		name                string
		proposing           bool
		previous            time.Duration
		acceptAt            int
		initial, want       time.Time
		remaining, reported int
	}{
		{"observer retains selection", false, 18 * time.Second, 20, later, later, 0, 1},
		{"tie with remaining peer", true, 18 * time.Second, 20, start, start, 1, 2},
		{"empty snapshot", false, 19 * time.Second, 21, later, later, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.validator = tc.proposing
			a.now = start
			a.setTrusted([]consensus.NodeID{{1}, {2}, {3}})
			e := startClosedRound(t, a, a, a.Now)
			e.prevProposers, e.prevRoundTime = 4, tc.previous
			e.roundCloseResolution = 10 * time.Second
			round := e.state.Round
			propose := func(node byte, parent consensus.LedgerID, closeTime time.Time) {
				t.Helper()
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					NodeID: consensus.NodeID{node}, Round: round, PreviousLedger: parent,
					TxSet: e.ourTxSet.ID(), Timestamp: a.now, CloseTime: closeTime,
				}, uint64(node)))
			}
			propose(2, round.ParentHash, tc.initial)
			for i := 1; i < tc.acceptAt; i++ {
				a.now = start.Add(time.Duration(i) * time.Second)
				e.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
			}
			if tc.proposing {
				propose(3, round.ParentHash, later)
			} else if tc.reported == 0 {
				propose(3, consensus.LedgerID{99}, later)
				require.Positive(t, e.recentTrustedProposerCount())
			}
			a.now = start.Add(time.Duration(tc.acceptAt) * time.Second)
			e.TimerEntry()
			require.Equal(t, round.Seq, e.prevLedger.Seq())
			require.Equal(t, tc.want, e.prevLedger.CloseTime())
			require.Equal(t, tc.remaining, e.prevProposers)
			reported, elapsed := e.GetLastCloseInfo()
			require.Equal(t, tc.reported, reported)
			require.Equal(t, time.Duration(tc.acceptAt)*time.Second, elapsed)
			if !tc.proposing {
				require.Empty(t, a.proposalsBroadcast)
			}
		})
	}
}

func TestCloseTimeTieBreak(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	late := early.Add(10 * time.Second)
	for _, tc := range []struct {
		name     string
		self     time.Time
		peers    []time.Time
		position uint32
		accept   bool
	}{
		{"earlier self", early, []time.Time{late}, 0, true},
		{"later self", late, []time.Time{early}, 1, true},
		{"unanimous", early, []time.Time{early}, 0, true},
		{"split earlier self", early, []time.Time{early, early, late, late, late}, 0, false},
		{"split later self", late, []time.Time{early, early, early, late, late}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			var flags []bool
			eng := startCloseTimeRound(t, trackCloseTimeFlags(a, &flags), a, tc.self, tc.peers, true)
			a.now = a.now.Add(2 * time.Second)
			eng.TimerEntry()
			require.Len(t, a.proposalsBroadcast, 1+int(tc.position))
			last := a.proposalsBroadcast[tc.position]
			require.Equal(t, tc.position, last.Position)
			require.Equal(t, early, last.CloseTime)
			if !tc.accept {
				require.Equal(t, consensus.PhaseEstablish, eng.Phase())
				require.EqualValues(t, 100, a.lastLCL.Seq())
				require.Empty(t, a.validationsBroadcast)
				require.Empty(t, flags)
				return
			}
			require.Len(t, a.validationsBroadcast, 1)
			require.EqualValues(t, 101, a.lastLCL.Seq())
			require.Equal(t, early, a.lastLCL.CloseTime())

			require.Equal(t, []bool{true}, flags)
			checkCloseTimeHeader(t, a.lastLCL, early.Add(-10*time.Second), 10, flags[0],
				[]byte{0x2F, 0xE1, 0x9E, 0x00}, "0ED0805A29507AF3B5A133D98F09A6172737C5C63A747E5853518A685F6A5AB6")
		})
	}
}

// Fixed roots isolate the timestamp and agreement flag in the prefixed header.
func checkCloseTimeHeader(t *testing.T, ledger consensus.Ledger, parent time.Time, resolution byte, correct bool, wantTime []byte, wantHash string) {
	t.Helper()
	raw := make([]byte, 4+118)
	copy(raw, "LWR\x00")
	body := raw[4:]
	binary.BigEndian.PutUint32(body, ledger.Seq())
	binary.BigEndian.PutUint64(body[4:], 1_000_000_000)
	body[12], body[44], body[76] = 1, 2, 3
	binary.BigEndian.PutUint32(body[108:], protocol.ToRippleTime(parent))
	binary.BigEndian.PutUint32(body[112:], protocol.ToRippleTime(ledger.CloseTime()))
	body[116] = resolution
	if !correct {
		body[117] = 1 // lcfNoConsensusTime
	}
	require.Equal(t, wantTime, body[112:116])
	hash := sha512.Sum512(raw)
	require.Equal(t, wantHash, fmt.Sprintf("%X", hash[:32]))
}

func trackCloseTimeFlags(a *mockAdaptor, flags *[]bool) *cancelingBuildAdaptor {
	adaptor := &cancelingBuildAdaptor{mockAdaptor: a}
	adaptor.build = func(ctx context.Context, parent consensus.Ledger, txs consensus.TxSet, closeTime time.Time,
		correct bool, disputed [][]byte, duration time.Duration) (consensus.Ledger, error) {
		*flags = append(*flags, correct)
		return a.BuildLedger(ctx, parent, txs, closeTime, correct, disputed, duration)
	}
	return adaptor
}

func TestUnchangedCloseTimePosition(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resolution time.Duration
		self, peer uint32
		want       uint32
	}{
		{"rounds to zero", 10 * time.Second, 4294967291, 4294967290, 4294967282},
		{"round once", 60 * time.Second, 4294967260, 4294967261, 4294967280},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, proposing := range []bool{true, false} {
				a := newMockAdaptor()
				self := protocol.FromRippleTime(tc.self)
				a.lastLCL = &resolutionLedger{
					mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: self.Add(-10 * time.Second)},
					resolution: tc.resolution, closeAgree: true,
				}
				var flags []bool
				peers := []time.Time{protocol.FromRippleTime(tc.peer)}
				if !proposing {
					peers = append(peers, self)
				}
				eng := startCloseTimeRound(t, trackCloseTimeFlags(a, &flags), a, self, peers, proposing)
				a.now = a.now.Add(2 * time.Second)
				eng.TimerEntry()
				require.Equal(t, []bool{true}, flags)
				require.Equal(t, protocol.FromRippleTime(tc.want), a.lastLCL.CloseTime())
				if proposing {
					require.Len(t, a.proposalsBroadcast, 1)
					require.Equal(t, self, a.proposalsBroadcast[0].CloseTime)
				} else {
					require.Empty(t, a.proposalsBroadcast)
				}
			}
		})
	}
}

func TestRefreshedPositionBreaksNextTie(t *testing.T) {
	self := protocol.FromRippleTime(4294967260)
	other := protocol.FromRippleTime(4294967261)
	parent := protocol.FromRippleTime(4294967200)
	a := newMockAdaptor()
	a.lastLCL = &resolutionLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: parent},
		resolution: 60 * time.Second, closeAgree: true,
	}
	adaptor := &pendingSetAdaptor{&deferredAcceptAdaptor{mockAdaptor: a}}
	eng := startCloseTimeRound(t, adaptor, a, self, []time.Time{other}, true)
	eng.prevRoundTime = 30 * time.Second
	propose := func(seq uint32, txSet consensus.TxSetID, closeTime time.Time) {
		t.Helper()
		require.NoError(t, eng.OnProposal(&consensus.Proposal{
			Round: eng.state.Round, PreviousLedger: eng.state.Round.ParentHash, NodeID: consensus.NodeID{2},
			Position: seq, TxSet: txSet, CloseTime: closeTime, Timestamp: a.now,
		}, 1))
	}
	a.now = self.Add(time.Second)
	propose(1, consensus.TxSetID{9}, other)
	a.now = self.Add(12 * time.Second)
	eng.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, eng.Phase())
	require.Len(t, a.proposalsBroadcast, 2)
	rounded := protocol.FromRippleTime(4294967280)
	require.Equal(t, rounded, a.proposalsBroadcast[1].CloseTime)
	require.Equal(t, rounded, eng.determineCloseTime())

	a.now = self.Add(13 * time.Second)
	propose(2, eng.ourTxSet.ID(), protocol.FromRippleTime(4294967220))
	eng.TimerEntry()
	require.Len(t, a.proposalsBroadcast, 2)
	require.Equal(t, rounded, eng.determineCloseTime())
	adaptor.completion(t)()
	require.Equal(t, parent.Add(time.Second), a.lastLCL.CloseTime())
}

func TestCloseTimeTieAtRenewal(t *testing.T) {
	early := protocol.FromRippleTime(800_000_000)
	self := early.Add(10*time.Second + 900*time.Millisecond)
	a := &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()}
	a.lastLCL = &resolutionLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
		resolution: 10 * time.Second, closeAgree: true,
	}
	eng := startCloseTimeRound(t, a, a.mockAdaptor, self, []time.Time{early}, true)
	eng.prevRoundTime = 30 * time.Second
	a.now = self.Truncate(time.Second).Add(eng.timing.ProposeInterval)
	eng.TimerEntry()
	require.Len(t, a.signed, 2)
	require.Equal(t, a.signed, a.proposalsBroadcast)
	require.Equal(t, self, a.signed[0].CloseTime)
	require.Equal(t, uint32(1), a.signed[1].Position)
	require.Equal(t, a.now, a.signed[1].Timestamp)
	require.Equal(t, early, a.signed[1].CloseTime)
	require.Equal(t, early, a.lastLCL.CloseTime())
}

type failingRevisionSigner struct{ *mockAdaptor }

func (a *failingRevisionSigner) SignProposal(p *consensus.Proposal) error {
	if p.Position > 0 {
		return context.Canceled
	}
	return a.mockAdaptor.SignProposal(p)
}

func TestCloseTimeTieWhenSigningFails(t *testing.T) {
	early := protocol.FromRippleTime(800_000_000)
	late := early.Add(10 * time.Second)
	a := newMockAdaptor()
	a.lastLCL.(*mockLedger).closeTime = early.Add(-10 * time.Second)
	eng := startCloseTimeRound(t, &failingRevisionSigner{a}, a, late, []time.Time{early}, true)
	a.now = late.Add(2 * time.Second)
	eng.TimerEntry()
	require.Len(t, a.proposalsBroadcast, 1)
	require.Equal(t, late, a.proposalsBroadcast[0].CloseTime)
	require.Equal(t, early, a.lastLCL.CloseTime())
}

func TestIdleCloseUsesHeartbeatTime(t *testing.T) {
	a := &delayedHeartbeatAdaptor{
		proposalRecordingAdaptor: &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()},
	}
	start := protocol.FromRippleTime(800_000_004)
	a.now = start.Add(900 * time.Millisecond)
	parent := &idleLedger{&reporterLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{101}, seq: 101, closeTime: start.Add(-19 * time.Second)},
		closeAgree: true, parentCloseTime: start.Add(-29 * time.Second),
	}}
	require.NoError(t, a.StoreLedger(parent))
	a.validatedLedgerHashOverride = parent.ID()
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: 102, ParentHash: parent.ID()}, true))
	a.delay = 200 * time.Millisecond
	e.TimerEntry()
	require.Equal(t, consensus.PhaseOpen, e.Phase())
	require.Empty(t, a.signed)
	e.TimerEntry()
	require.Len(t, a.signed, 1)
	require.Equal(t, a.now, a.signed[0].CloseTime)
}

type delayedRelayAdaptor struct{ *mockAdaptor }

func (*delayedRelayAdaptor) CloseTimeResolution() time.Duration { return 10 * time.Second }

func (a *delayedRelayAdaptor) RelayProposal(p *consensus.Proposal, peer uint64) error {
	a.mu.Lock()
	a.now = a.now.Add(200 * time.Millisecond)
	a.mu.Unlock()
	return a.mockAdaptor.RelayProposal(p, peer)
}

func TestReplayCloseUsesRoundStartTime(t *testing.T) {
	a := &delayedRelayAdaptor{newMockAdaptor()}
	early := protocol.FromRippleTime(800_000_000)
	start := early.Add(4900 * time.Millisecond)
	a.now = start
	parent := a.lastLCL.(*mockLedger)
	parent.closeTime = early.Add(-10 * time.Second)
	peer := consensus.NodeID{2}
	a.setTrusted([]consensus.NodeID{a.nodeID, peer})
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
	e.proposalTracker.bufferRecent(&consensus.Proposal{
		NodeID: peer, Round: round, PreviousLedger: parent.ID(),
		CloseTime: early.Add(10 * time.Second), Timestamp: start,
	})
	require.NoError(t, e.StartRound(round, true))
	require.Len(t, a.proposalsBroadcast, 1)
	require.Equal(t, start, a.proposalsBroadcast[0].CloseTime)
	require.Equal(t, start.Add(200*time.Millisecond), a.proposalsBroadcast[0].Timestamp)
	a.now = a.now.Add(2 * time.Second)
	e.TimerEntry()
	require.Equal(t, round.Seq, a.lastLCL.Seq())
	require.Equal(t, early, a.lastLCL.CloseTime())
}

func TestReplayOnLedgerSwitchUsesHeartbeatTime(t *testing.T) {
	a := &delayedHeartbeatAdaptor{
		proposalRecordingAdaptor: &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()},
	}
	early := protocol.FromRippleTime(800_000_000)
	start := early.Add(4900 * time.Millisecond)
	a.now = start
	peer := consensus.NodeID{2}
	a.setTrusted([]consensus.NodeID{a.nodeID, peer})
	e := startClosedRound(t, a, a.mockAdaptor, a.Now)
	target := &resolutionLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{105}, seq: 105, closeTime: early.Add(-10 * time.Second)},
		resolution: 10 * time.Second, closeAgree: true,
	}
	require.NoError(t, a.StoreLedger(target))
	round := consensus.RoundID{Seq: 106, ParentHash: target.ID()}
	e.proposalTracker.bufferRecent(&consensus.Proposal{
		NodeID: peer, Round: round, PreviousLedger: target.ID(),
		CloseTime: early.Add(10 * time.Second), Timestamp: start,
	})
	a.delay = 200 * time.Millisecond
	e.TimerEntry()
	require.Equal(t, consensus.ModeSwitchedLedger, e.Mode())
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Equal(t, start, e.state.CloseTimes.Self)
	bows := a.bowOuts()
	require.Len(t, bows, 1)
	require.Equal(t, start, bows[0].Timestamp)
	a.now = start.Add(20 * time.Second)
	e.TimerEntry()
	require.Equal(t, round.Seq, a.lastLCL.Seq())
	require.Equal(t, early, a.lastLCL.CloseTime())
}

func TestLastClosePublishedBeforeFailedBuild(t *testing.T) {
	base := newMockAdaptor()
	base.now = protocol.FromRippleTime(800_000_000)
	peer := consensus.NodeID{2}
	base.setTrusted([]consensus.NodeID{base.nodeID, peer})
	e := startClosedRound(t, base, base, base.Now)
	round := e.state.Round
	require.NoError(t, e.OnProposal(&consensus.Proposal{
		NodeID: peer, Round: round, PreviousLedger: round.ParentHash, TxSet: e.ourTxSet.ID(),
		CloseTime: base.now, Timestamp: base.now,
	}, 1))
	var count int
	var elapsed time.Duration
	base.buildLedgerErr = context.Canceled
	base.buildLedgerHook = func() {
		count, elapsed = e.GetLastCloseInfo()
	}
	base.now = base.now.Add(20 * time.Second)
	e.TimerEntry()
	require.Equal(t, 1, count)
	require.Equal(t, 20*time.Second, elapsed)
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	after, duration := e.GetLastCloseInfo()
	require.Equal(t, count, after)
	require.Equal(t, elapsed, duration)
}

func TestCloseAndBowOutUseHeartbeatTime(t *testing.T) {
	a := &delayedHeartbeatAdaptor{
		proposalRecordingAdaptor: &proposalRecordingAdaptor{mockAdaptor: newMockAdaptor()},
	}
	start := protocol.FromRippleTime(800_000_004).Add(900 * time.Millisecond)
	a.now = start
	parent := a.lastLCL.(*mockLedger)
	parent.closeTime = start.Add(-30 * time.Second)
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	eng := NewEngine(a, cfg)
	require.NoError(t, eng.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, eng.Stop()) })
	require.NoError(t, eng.StartRound(consensus.RoundID{Seq: 101, ParentHash: parent.ID()}, true))

	a.delay = 200 * time.Millisecond
	eng.TimerEntry()
	require.Len(t, a.signed, 1)
	require.Equal(t, start, eng.state.CloseTimes.Self)
	require.Equal(t, start, a.signed[0].CloseTime)
	require.Equal(t, start.Add(200*time.Millisecond), a.signed[0].Timestamp)

	a.opMode = consensus.OpModeConnected
	a.now, a.delay = start.Add(time.Second), 200*time.Millisecond
	eng.TimerEntry()
	require.Len(t, a.signed, 2)
	require.Equal(t, a.signed, a.proposalsBroadcast)
	require.Equal(t, uint32(bowOutPosition), a.signed[1].Position)
	require.Equal(t, start, a.signed[1].CloseTime)
	require.Equal(t, start.Add(time.Second), a.signed[1].Timestamp)
}

func TestCloseTimeAfterBowOut(t *testing.T) {
	parent := protocol.FromRippleTime(10)
	self := protocol.FromRippleTime(20).Add(900 * time.Millisecond)
	// Both a retained raw time and a renewed zero vote build at second 11.
	// Only the agreement flag distinguishes the two ledger hashes.
	for _, tc := range []struct {
		name    string
		bowOut  bool
		now     uint32
		correct bool
		hash    string
	}{
		{"observer renewal", false, 32, false, "C3A5140EF1E9BB91113BF6FAFE7FE03DB5EA0455232EE4CD7FD6BF912DBCF2CC"},
		{"bow-out resets cutoff", true, 32, true, "0DE3ED91FDC929FBE88E688F0247D84061F257D405F0533B1E27FC5DDEB3A671"},
		{"bow-out renewal", true, 33, false, "C3A5140EF1E9BB91113BF6FAFE7FE03DB5EA0455232EE4CD7FD6BF912DBCF2CC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: parent},
				resolution: 60 * time.Second, closeAgree: true,
			}
			var flags []bool
			eng := startCloseTimeRound(t, trackCloseTimeFlags(a, &flags), a, self, []time.Time{self}, tc.bowOut)
			a.opMode = consensus.OpModeConnected
			a.now = self.Add(time.Second)
			eng.TimerEntry()
			require.Equal(t, consensus.ModeObserving, eng.Mode())
			a.now = protocol.FromRippleTime(tc.now)
			eng.TimerEntry()
			require.Equal(t, []bool{tc.correct}, flags)
			require.Equal(t, parent.Add(time.Second), a.lastLCL.CloseTime())
			checkCloseTimeHeader(t, a.lastLCL, parent, 60, flags[0], []byte{0, 0, 0, 11}, tc.hash)
			if tc.bowOut {
				require.Len(t, a.proposalsBroadcast, 2)
				require.Equal(t, uint32(bowOutPosition), eng.state.OurPosition.Position)
				require.Equal(t, self, a.proposalsBroadcast[1].CloseTime)
			} else {
				require.Empty(t, a.proposalsBroadcast)
			}
		})
	}
}

func TestSetChangePublishesWinningCloseTime(t *testing.T) {
	self := protocol.FromRippleTime(800_000_002)
	selected := protocol.FromRippleTime(800_000_000)
	a := newMockAdaptor()
	a.lastLCL = &resolutionLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: selected.Add(-10 * time.Second)},
		resolution: 10 * time.Second, closeAgree: true,
	}
	x, y := makeTxID('X'), makeTxID('Y')
	a.proposableOverride = [][]byte{x[:]}
	xy, err := a.BuildTxSet([][]byte{x[:], y[:]})
	require.NoError(t, err)
	eng := startCloseTimeRound(t, a, a, self, []time.Time{selected, selected, selected}, true)
	for id := byte(2); id <= 4; id++ {
		require.NoError(t, eng.OnProposal(&consensus.Proposal{
			Round: eng.state.Round, PreviousLedger: eng.state.Round.ParentHash, NodeID: consensus.NodeID{id},
			Position: 1, TxSet: xy.ID(), CloseTime: selected, Timestamp: a.now,
		}, uint64(id-1)))
	}
	a.now = self.Add(2 * time.Second)
	eng.TimerEntry()
	require.Len(t, a.proposalsBroadcast, 2)
	require.Equal(t, xy.ID(), a.proposalsBroadcast[1].TxSet)
	require.Equal(t, selected, a.proposalsBroadcast[1].CloseTime)
	require.Equal(t, selected, a.lastLCL.CloseTime())
}

func TestCloseTimeTieWithDisagreement(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	for _, peer := range []uint32{0, 1, ^uint32(0)} {
		t.Run(fmt.Sprint(peer), func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			var flags []bool
			adaptor := trackCloseTimeFlags(a, &flags)
			eng := startCloseTimeRound(t, adaptor, a, early, []time.Time{protocol.FromRippleTime(peer)}, true)
			a.now = a.now.Add(2 * time.Second)
			eng.TimerEntry()
			require.Equal(t, []bool{false}, flags)
			require.Len(t, a.proposalsBroadcast, 2)
			require.True(t, a.proposalsBroadcast[1].CloseTime.IsZero())
			require.Equal(t, early.Add(-9*time.Second), a.lastLCL.CloseTime())
		})
	}
}

func TestObserverRetainsTiedCloseTime(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	late := early.Add(10 * time.Second)
	parent := early.Add(-10 * time.Second)
	for _, tc := range []struct {
		name           string
		self, selected time.Time
		retally        bool
		want           time.Time
		correct        bool
	}{
		{"peers expire", late, early, false, early, true},
		{"peers expire after later selection", early, late, false, late, true},
		{"threshold rises before expiry", late, early, true, parent.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: parent},
				resolution: 10 * time.Second, closeAgree: true,
			}
			var flags []bool
			later := tc.selected.Add(10 * time.Second)
			peers := []time.Time{tc.selected, tc.selected, tc.selected, later, later, later}
			eng := startCloseTimeRound(t, trackCloseTimeFlags(a, &flags), a, tc.self, peers, false)
			a.now = tc.self.Add(2 * time.Second)
			eng.TimerEntry()
			require.Equal(t, consensus.PhaseEstablish, eng.Phase())
			require.Equal(t, tc.selected, eng.determineCloseTime())
			position := eng.GetJSON(true)["our_position"].(map[string]any)
			require.Equal(t, fmt.Sprint(protocol.ToRippleTime(tc.selected)), position["close_time"])
			require.Equal(t, uint32(1), position["propose_seq"])
			if tc.retally {
				a.now = tc.self.Add(3 * time.Second)
				eng.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, eng.Phase())
				require.True(t, eng.determineCloseTime().IsZero())
			}
			a.now = tc.self.Add(23 * time.Second)
			eng.TimerEntry()
			require.Empty(t, a.proposalsBroadcast)
			require.EqualValues(t, 101, a.lastLCL.Seq())
			require.Equal(t, tc.want, a.lastLCL.CloseTime())
			require.Equal(t, []bool{tc.correct}, flags)
		})
	}
}

func TestDetermineCloseTimeObserver(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	late := early.Add(10 * time.Second)
	for _, tc := range []struct {
		name  string
		votes map[time.Time]int
		want  time.Time
	}{
		{"tie", map[time.Time]int{early: 3, late: 3}, early},
		{"unique winner", map[time.Time]int{early: 3, late: 4}, late},
		{"disagreement wins tie", map[time.Time]int{{}: 3, early: 3}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &Engine{adaptor: newMockAdaptor(), state: &roundState{CloseTimes: consensus.CloseTimes{Self: late, Peers: tc.votes}}}
			require.Equal(t, tc.want, eng.determineCloseTime())
		})
	}
}

func TestUpdateCloseTimePositionProposesDisagreement(t *testing.T) {
	adaptor := newMockAdaptor()
	base := adaptor.now.Truncate(time.Second)
	engine := NewEngine(adaptor, DefaultConfig())
	engine.mu.Lock()
	defer engine.mu.Unlock()
	engine.mode = consensus.ModeProposing
	engine.roundStartTime = adaptor.now
	engine.prevRoundTime = 10 * time.Second
	engine.state = &roundState{
		Round: consensus.RoundID{Seq: 2, ParentHash: consensus.LedgerID{1}},
		OurPosition: &consensus.Proposal{
			Position:  3,
			CloseTime: base,
		},
		CloseTimes: consensus.CloseTimes{Peers: make(map[time.Time]int)},
	}

	for i := byte(1); i <= 4; i++ {
		node := consensus.NodeID{i}
		adaptor.trusted[node] = true
		engine.proposalTracker.proposals[node] = &consensus.Proposal{
			NodeID:    node,
			CloseTime: base.Add(time.Duration(i) * time.Minute),
		}
	}

	engine.updateCloseTimePosition()
	engine.publishPositionLocked(engine.adaptor.Now())

	if !engine.state.OurPosition.CloseTime.IsZero() {
		t.Fatalf("close time = %v, want zero disagreement position", engine.state.OurPosition.CloseTime)
	}
	if engine.state.OurPosition.Position != 4 {
		t.Fatalf("proposal sequence = %d, want 4", engine.state.OurPosition.Position)
	}
	if engine.closeTime.haveConsensus {
		t.Fatal("split close-time votes unexpectedly reached consensus")
	}
	if got := engine.determineCloseTime(); !got.IsZero() {
		t.Fatalf("determineCloseTime() = %v, want proposing disagreement position", got)
	}
}
