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
			eng := startCloseTimeRound(t, a, a, tc.self, tc.peers, true)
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
				return
			}
			require.Len(t, a.validationsBroadcast, 1)
			require.EqualValues(t, 101, a.lastLCL.Seq())
			require.Equal(t, early, a.lastLCL.CloseTime())

			// Fixed roots isolate the timestamp in the prefixed ledger header.
			raw := make([]byte, 4+118)
			copy(raw, "LWR\x00")
			body := raw[4:]
			binary.BigEndian.PutUint32(body, a.lastLCL.Seq())
			binary.BigEndian.PutUint64(body[4:], 1_000_000_000)
			body[12], body[44], body[76] = 1, 2, 3
			binary.BigEndian.PutUint32(body[108:], protocol.ToRippleTime(early.Add(-10*time.Second)))
			binary.BigEndian.PutUint32(body[112:], protocol.ToRippleTime(a.lastLCL.CloseTime()))
			body[116] = 10
			require.Equal(t, []byte{0x2F, 0xE1, 0x9E, 0x00}, body[112:116])
			hash := sha512.Sum512(raw)
			require.Equal(t, "0ED0805A29507AF3B5A133D98F09A6172737C5C63A747E5853518A685F6A5AB6", fmt.Sprintf("%X", hash[:32]))
		})
	}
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
		name    string
		retally bool
		want    time.Time
		correct bool
	}{
		{"peers expire", false, early, true},
		{"threshold rises before expiry", true, parent.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: parent},
				resolution: 10 * time.Second, closeAgree: true,
			}
			var flags []bool
			peers := []time.Time{early, early, early, late, late, late}
			eng := startCloseTimeRound(t, trackCloseTimeFlags(a, &flags), a, late, peers, false)
			a.now = late.Add(2 * time.Second)
			eng.TimerEntry()
			require.Equal(t, consensus.PhaseEstablish, eng.Phase())
			require.Equal(t, early, eng.determineCloseTime())
			if tc.retally {
				a.now = late.Add(3 * time.Second)
				eng.TimerEntry()
				require.Equal(t, consensus.PhaseEstablish, eng.Phase())
				require.True(t, eng.determineCloseTime().IsZero())
			}
			a.now = late.Add(23 * time.Second)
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
