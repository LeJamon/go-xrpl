package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func TestValidationVoteExpiry(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	vt := NewValidationTracker(1)
	vt.steadyNow = func() time.Time { return now }
	vt.SetNow(vt.steadyNow)
	nodes := []consensus.NodeID{{1}, {2}, {3}, {4}}
	vt.SetTrustedAndQuorum(nodes, 1)
	protected, cold, read := consensus.LedgerID{1}, consensus.LedgerID{2}, consensus.LedgerID{3}
	require.True(t, vt.Add(makeTrustedValidation(nodes[0], protected, 100, now)))
	require.True(t, vt.Add(makeTrustedValidation(nodes[1], cold, 101, now)))
	require.True(t, vt.Add(makeTrustedValidation(nodes[2], read, 102, now)))
	vt.SetSeqToKeep(100, 101)
	now = now.Add(10*time.Minute - time.Nanosecond)
	require.Len(t, vt.GetTrustedFullValidations(read, 102), 1)
	require.True(t, vt.Add(makeTrustedValidation(nodes[3], cold, 101, now)))

	now = now.Add(time.Nanosecond)
	vt.expireVotes()
	require.Equal(t, 1, vt.proposersValidated(protected))
	require.Len(t, vt.GetTrustedFullValidations(read, 102), 1)
	require.Empty(t, vt.GetTrustedFullValidations(cold, 101))
	vt.SetSeqToKeep(101, 102)
	vt.expireVotes()
	require.Zero(t, vt.proposersValidated(cold))
	require.Equal(t, 2, vt.getValidationCount(cold), "retain both records for the archive")

	// A later validation for the same hash creates a fresh voting set.
	require.True(t, vt.Add(makeTrustedValidation(nodes[0], cold, 101, now)))
	got := vt.GetTrustedFullValidations(cold, 101)
	require.Len(t, got, 1)
	require.Equal(t, nodes[0], got[0].NodeID)
	require.Equal(t, 3, vt.getValidationCount(cold))
	vt.flush()
	require.Empty(t, vt.GetTrustedFullValidations(cold, 101))
}

func TestValidationVoteReplacement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     uint32
		protected bool
	}{
		{"into range", 99, true},
		{"out of range", 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_750_000_000, 0)
			vt := NewValidationTracker(1)
			vt.steadyNow = func() time.Time { return now }
			vt.SetNow(vt.steadyNow)
			node, id := consensus.NodeID{1}, consensus.LedgerID{2}
			vt.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
			vt.SetSeqToKeep(100, 101)
			require.True(t, vt.Add(makeTrustedValidation(node, id, tc.first, now)))
			now = now.Add(time.Second)
			require.True(t, vt.Add(makeTrustedValidation(node, id, tc.first+1, now)))
			now = now.Add(10 * time.Minute)
			vt.expireVotes()
			require.Empty(t, vt.GetTrustedFullValidations(id, tc.first))
			votes := vt.GetTrustedFullValidations(id, tc.first+1)
			if tc.protected {
				require.Len(t, votes, 1)
				require.Equal(t, tc.first+1, votes[0].LedgerSeq)
			} else {
				require.Empty(t, votes)
			}
		})
	}
}

func TestValidationVoteArrivalBelowQuorum(t *testing.T) {
	for _, tc := range []struct {
		name      string
		seq       uint32
		partial   bool
		refreshed bool
	}{
		{"behind tip", 99, false, false},
		{"at tip", 100, false, true},
		{"ahead", 101, false, true},
		{"partial", 101, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			a.now = time.Unix(1_750_000_000, 0)
			a.validatedLedgerHashOverride = a.lastLCL.ID()
			a.ledgers[a.lastLCL.ID()] = a.lastLCL
			nodes := []consensus.NodeID{{2}, {3}, {4}, {5}}
			a.setTrusted(nodes)
			a.quorum = 4
			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			id := consensus.LedgerID{9}
			vt := e.validationTracker
			require.True(t, vt.Add(makeTrustedValidation(nodes[0], id, tc.seq, a.now)))
			a.now = a.now.Add(599 * time.Second)
			v := makeTrustedValidation(nodes[1], id, tc.seq, a.now)
			v.Full = !tc.partial
			result, err := e.ProcessVerifiedValidation(v, consensus.ValidationOrigin{PeerID: 1})
			require.NoError(t, err)
			require.Equal(t, consensus.ValidationCurrent, result.Status)
			require.True(t, result.Trusted)
			a.now = a.now.Add(time.Second)
			vt.expireVotes()
			votes := vt.GetTrustedFullValidations(id, tc.seq)
			switch {
			case !tc.refreshed:
				require.Empty(t, votes)
			case tc.partial:
				require.Len(t, votes, 1)
				require.Equal(t, nodes[0], votes[0].NodeID)
			default:
				require.Len(t, votes, 2)
			}
			require.Equal(t, 2, vt.getValidationCount(id))
		})
	}
}

func TestValidationVoteForcedClose(t *testing.T) {
	a := newMockAdaptor()
	node := consensus.NodeID{2}
	a.trusted[node] = true
	prev := a.lastLCL
	a.now = prev.CloseTime().Add(10*time.Minute + time.Second)
	now := time.Unix(1_750_000_000, 0)
	cfg := DefaultConfig()
	cfg.ManualTick = true
	cfg.Clock = func() time.Time { return now }
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: prev.Seq() + 1, ParentHash: prev.ID()}, false))
	vt := e.validationTracker
	require.True(t, vt.Add(makeTrustedValidation(node, prev.ID(), prev.Seq(), a.now)))

	// The close is forced by the previous ledger's age. Counting its votes
	// still refreshes them before the sweep at ten minutes.
	now = now.Add(time.Minute)
	e.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	a.opMode = consensus.OpModeDisconnected
	now = now.Add(9 * time.Minute)
	e.TimerEntry()
	require.Len(t, vt.GetTrustedFullValidations(prev.ID(), prev.Seq()), 1)
}

func TestValidationVoteRefresh(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	vt := NewValidationTracker(1)
	vt.steadyNow = func() time.Time { return now }
	vt.SetNow(vt.steadyNow)
	node, id := consensus.NodeID{1}, consensus.LedgerID{1}
	vt.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
	require.True(t, vt.Add(makeTrustedValidation(node, id, 100, now)))
	vt.SetSeqToKeep(100, 101)
	vt.expireVotes()
	now = now.Add(580 * time.Second)
	vt.expireVotes()
	vt.SetSeqToKeep(101, 102)
	now = now.Add(599 * time.Second)
	vt.expireVotes()
	require.Len(t, vt.GetTrustedFullValidations(id, 100), 1)
	now = now.Add(600 * time.Second)
	vt.expireVotes()
	require.Empty(t, vt.GetTrustedFullValidations(id, 100))
}

func TestValidationVoteSweepInterval(t *testing.T) {
	a := newMockAdaptor()
	a.opMode = consensus.OpModeDisconnected
	node := consensus.NodeID{1}
	a.trusted[node] = true
	now := time.Unix(1_750_000_000, 0)
	cfg := DefaultConfig()
	cfg.ManualTick = true
	cfg.Clock = func() time.Time { return now }
	cfg.ValidationSweepInterval = 90 * time.Second
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	vt := e.validationTracker
	cold, read := consensus.LedgerID{1}, consensus.LedgerID{2}
	require.True(t, vt.Add(makeTrustedValidation(node, cold, 100, a.now)))
	require.True(t, vt.Add(makeTrustedValidation(node, read, 101, a.now)))
	now = now.Add(540 * time.Second)
	e.TimerEntry()
	now = now.Add(60 * time.Second)
	e.TimerEntry()
	require.Len(t, vt.GetTrustedFullValidations(read, 101), 1)
	now = now.Add(30 * time.Second)
	e.buildInProgress = true
	e.TimerEntry()
	e.buildInProgress = false
	require.Empty(t, vt.GetTrustedFullValidations(cold, 100))
	require.Len(t, vt.GetTrustedFullValidations(read, 101), 1)
}
