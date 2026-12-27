package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func startLaggardRound(t *testing.T, a *mockAdaptor, decision time.Time) *Engine {
	t.Helper()
	parent := a.lastLCL.(*mockLedger)
	parent.closeTime, parent.parentID = a.now, consensus.LedgerID{99}
	a.ledgers[parent.parentID] = &mockLedger{id: parent.parentID, seq: 99, closeTime: a.now.Add(-10 * time.Second)}
	a.validatedLedgerHashOverride = parent.parentID

	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
	require.NoError(t, e.StartRound(round, true))
	e.mu.Lock()
	e.sendValidation(parent)
	e.mu.Unlock()
	require.Len(t, a.validationsBroadcast, 1)
	require.Equal(t, uint32(100), a.validationsBroadcast[0].LedgerSeq)
	require.True(t, a.validationsBroadcast[0].Full)

	a.now = decision.Add(-2100 * time.Millisecond)
	e.mu.Lock()
	e.closeLedger()
	e.mu.Unlock()
	peer := consensus.NodeID{2}
	require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, parent.ID(), 100, a.now)))
	require.NoError(t, e.OnProposal(&consensus.Proposal{
		Round: round, NodeID: peer, PreviousLedger: parent.ID(),
		CloseTime: a.now, Timestamp: a.now, TxSet: e.ourTxSet.ID(),
	}, 2))
	a.now = decision
	return e
}

func checkLaggardDecision(t *testing.T, e *Engine, a *mockAdaptor, wantLagging, wantOffline int, pause bool) {
	t.Helper()
	require.Equal(t, uint32(99), e.validatedSeqLocked())
	lagging, offline := e.countLaggardsAndOfflineLocked(100, a.GetTrustedValidators())
	require.Equal(t, wantLagging, lagging)
	require.Equal(t, wantOffline, offline)
	require.Equal(t, pause, e.shouldPause(a.now.Sub(e.roundStartTime)))
	e.TimerEntry()
	if pause {
		require.Equal(t, consensus.PhaseEstablish, e.Phase())
		require.Equal(t, uint32(100), a.lastLCL.Seq())
		require.Len(t, a.validationsBroadcast, 1)
	} else {
		require.Equal(t, consensus.PhaseOpen, e.Phase())
		require.Equal(t, uint32(101), a.lastLCL.Seq())
		require.Len(t, a.validationsBroadcast, 2)
		require.Equal(t, uint32(101), a.validationsBroadcast[1].LedgerSeq)
		require.True(t, a.validationsBroadcast[1].Full)
	}
}

func TestLaggardPeerFreshness(t *testing.T) {
	for _, tc := range []struct {
		name             string
		ageMS, offsetMS  int
		seq              uint32
		lagging, offline int
	}{
		{"fresh", 19_000, 0, 99, 1, 0},
		{"fraction crosses cutoff", 19_200, 0, 99, 0, 1},
		{"fraction shifted", 19_200, 300, 99, 1, 0},
		{"fractional decision", 19_400, 100, 99, 0, 1},
		{"fractional decision shifted", 19_400, 800, 99, 1, 0},
		{"at cutoff", 20_000, 0, 99, 0, 1},
		{"past cutoff", 21_000, 0, 99, 0, 1},
		{"current sequence", 19_000, 0, 100, 0, 0},
		{"current sequence at cutoff", 20_000, 0, 100, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := time.Unix(1_800_000_000, 0).UTC().Add(time.Duration(tc.offsetMS) * time.Millisecond)
			a := newMockAdaptor()
			peer := consensus.NodeID{3}
			a.setTrusted([]consensus.NodeID{a.nodeID, {2}, peer})
			a.quorum = 3
			a.now = decision.Add(-5 * time.Second)
			e := startLaggardRound(t, a, decision)
			seen := decision.Add(-time.Duration(tc.ageMS) * time.Millisecond)
			ledger := a.lastLCL.ID()
			if tc.seq < 100 {
				ledger = a.lastLCL.ParentID()
			}
			require.True(t, e.validationTracker.Add(&consensus.Validation{
				NodeID: peer, LedgerID: ledger, LedgerSeq: tc.seq,
				SeenTime: seen, SignTime: seen.Truncate(time.Second).Add(-time.Second),
			}))
			checkLaggardDecision(t, e, a, tc.lagging, tc.offline, tc.lagging > 0)
			require.NotNil(t, e.validationTracker.latestValidation(peer))
		})
	}
}
