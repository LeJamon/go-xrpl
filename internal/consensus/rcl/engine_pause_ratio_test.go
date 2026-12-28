package rcl

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func TestPauseThresholdsWithOfflineValidator(t *testing.T) {
	a := newMockAdaptor()
	a.now = time.Unix(1_800_000_000, 0).UTC()
	peer, silent := consensus.NodeID{2}, consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{a.nodeID, peer, silent})
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	e.prevLedger = a.lastLCL
	e.ourLastValidatedSeq = 100
	require.True(t, e.validationTracker.Add(makeTrustedValidation(a.nodeID, a.lastLCL.ID(), 100, a.now)))
	require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, consensus.LedgerID{99}, 99, a.now)))
	lagging, offline := e.countLaggardsAndOfflineLocked(100, a.GetTrustedValidators())
	require.Equal(t, 1, lagging)
	require.Equal(t, 1, offline)
	for _, tc := range []struct {
		validated byte
		quorum    int
		pause     bool
	}{
		{99, 2, true},
		{98, 2, true},
		{99, math.MaxInt, false},
		{98, math.MaxInt, true},
		{95, math.MaxInt, true},
		{94, math.MaxInt, false},
	} {
		id := consensus.LedgerID{tc.validated}
		a.ledgers[id] = &mockLedger{id: id, seq: uint32(tc.validated)}
		a.validatedLedgerHashOverride = id
		a.quorum = tc.quorum
		require.Equal(t, tc.pause, e.shouldPause(2*time.Second), "validated %d quorum %d", tc.validated, tc.quorum)
	}
}

func TestPauseRatioThresholds(t *testing.T) {
	const elapsed = 2100 * time.Millisecond
	for _, tc := range []struct {
		total, quorum, phase, lagging int
		pause                         bool
	}{
		{20, 16, 0, 4, false},
		{20, 16, 0, 5, true},
		{20, 16, 1, 2, false},
		{20, 16, 1, 3, false},
		{20, 16, 1, 4, true},
		{10, 8, 2, 1, false},
		{11, 9, 2, 0, false},
		{11, 9, 2, 1, false},
		{11, 9, 2, 2, true},
		{14, 12, 2, 0, false},
		{14, 12, 2, 1, true},
		{14, 12, 2, 2, true},
		{20, 16, 2, 2, false},
		{20, 16, 3, 1, false},
		{20, 16, 3, 2, true},
		{102, 82, 3, 4, false},
		{102, 82, 3, 5, true},
		{142, 114, 3, 7, false},
		{142, 114, 3, 8, true},
		{20, 16, 4, 1, true},
		{20, 16, 4, 0, false},
	} {
		t.Run(fmt.Sprintf("phase%d/lagging%dof%d", tc.phase, tc.lagging, tc.total), func(t *testing.T) {
			a := newMockAdaptor()
			a.now = time.Unix(1_800_000_000, 0).UTC()
			a.quorum = tc.quorum
			for i := 1; i <= tc.total; i++ {
				a.trusted[consensus.NodeID{byte(i)}] = true
			}
			parent := a.lastLCL.(*mockLedger)
			parent.closeTime, parent.parentID = a.now.Add(-10*time.Second), consensus.LedgerID{99}
			for seq := 99; seq >= 99-tc.phase; seq-- {
				id := consensus.LedgerID{byte(seq)}
				a.ledgers[id] = &mockLedger{id: id, seq: uint32(seq), parentID: consensus.LedgerID{byte(seq - 1)}}
				a.validatedLedgerHashOverride = id
			}

			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
			require.NoError(t, e.StartRound(round, true))
			e.mu.Lock()
			e.sendValidation(parent)
			e.closeLedger()
			e.mu.Unlock()
			require.Len(t, a.validationsBroadcast, 1)

			var silent *consensus.Validation
			// Partial validations count for the pause without advancing the validated tip.
			for i := 2; i <= tc.total; i++ {
				ledger := a.lastLCL
				if i > tc.total-tc.lagging {
					ledger = a.ledgers[parent.ParentID()]
				}
				peer := consensus.NodeID{byte(i)}
				v := makeTrustedValidation(peer, ledger.ID(), ledger.Seq(), a.now)
				v.Full = i < tc.quorum
				if tc.phase == 1 && tc.lagging == 3 && i == tc.quorum {
					silent = v
					continue
				}
				require.True(t, e.validationTracker.Add(v))
				if v.Full {
					require.NoError(t, e.OnProposal(&consensus.Proposal{
						NodeID: peer, Round: round, PreviousLedger: parent.ID(),
						CloseTime: a.now, Timestamp: a.now, TxSet: e.ourTxSet.ID(),
					}, uint64(i)))
				}
			}

			a.now = a.now.Add(elapsed)
			if silent != nil {
				lagging, offline := e.countLaggardsAndOfflineLocked(100, a.GetTrustedValidators())
				require.Equal(t, tc.lagging, lagging)
				require.Equal(t, 1, offline)
				require.True(t, e.shouldPause(elapsed))
				require.True(t, e.validationTracker.Add(silent))
			}
			require.Equal(t, tc.phase, int(parent.Seq()-e.validatedSeqLocked()-1)%5)
			require.Equal(t, tc.quorum-1, e.validationTracker.proposersValidated(parent.ID()))
			lagging, offline := e.countLaggardsAndOfflineLocked(100, a.GetTrustedValidators())
			require.Equal(t, tc.lagging, lagging)
			require.Zero(t, offline)
			require.Equal(t, tc.pause, e.shouldPause(elapsed))
			e.TimerEntry()
			if tc.pause {
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, uint32(100), a.lastLCL.Seq())
				require.Len(t, a.validationsBroadcast, 1)
			} else {
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.Equal(t, uint32(101), a.lastLCL.Seq())
				require.Len(t, a.validationsBroadcast, 2)
				require.True(t, a.validationsBroadcast[1].Full)
			}
		})
	}
}
