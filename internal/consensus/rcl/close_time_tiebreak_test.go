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

func TestCloseTimeTieWithDisagreement(t *testing.T) {
	early := time.Unix(1_750_000_000, 0).UTC()
	for _, peer := range []uint32{0, 1, ^uint32(0)} {
		t.Run(fmt.Sprint(peer), func(t *testing.T) {
			a := newMockAdaptor()
			a.lastLCL = &resolutionLedger{
				mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
				resolution: 10 * time.Second, closeAgree: true,
			}
			adaptor := &cancelingBuildAdaptor{mockAdaptor: a}
			var flags []bool
			adaptor.build = func(ctx context.Context, parent consensus.Ledger, txs consensus.TxSet, closeTime time.Time,
				correct bool, disputed [][]byte, duration time.Duration) (consensus.Ledger, error) {
				flags = append(flags, correct)
				return a.BuildLedger(ctx, parent, txs, closeTime, correct, disputed, duration)
			}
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
	a := newMockAdaptor()
	a.lastLCL = &resolutionLedger{
		mockLedger: &mockLedger{id: consensus.LedgerID{1}, seq: 100, closeTime: early.Add(-10 * time.Second)},
		resolution: 10 * time.Second, closeAgree: true,
	}
	eng := startCloseTimeRound(t, a, a, late, []time.Time{early, early, early, late, late, late}, false)
	a.now = a.now.Add(2 * time.Second)
	eng.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, eng.Phase())
	require.Equal(t, early, eng.determineCloseTime())
	a.now = a.now.Add(21 * time.Second)
	eng.TimerEntry()
	require.Empty(t, a.proposalsBroadcast)
	require.EqualValues(t, 101, a.lastLCL.Seq())
	require.Equal(t, early, a.lastLCL.CloseTime())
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
