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
