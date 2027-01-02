package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func (vt *ValidationTracker) hasLiveQuorum(id consensus.LedgerID, seq uint32) bool {
	vt.mu.RLock()
	defer vt.mu.RUnlock()
	return vt.hasLiveQuorumLocked(id, seq)
}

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
	require.True(t, vt.hasLiveQuorum(cold, 101))
	require.False(t, vt.hasLiveQuorum(cold, 102))

	now = now.Add(time.Nanosecond)
	vt.expireVotes()
	require.Equal(t, 1, vt.proposersValidated(protected))
	require.Len(t, vt.GetTrustedFullValidations(read, 102), 1)
	require.Empty(t, vt.GetTrustedFullValidations(cold, 101))
	require.False(t, vt.hasLiveQuorum(cold, 101))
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
	vt.SetTrustedAndQuorum(nodes, 2)
	require.Len(t, vt.ArchivedTrustedFullValidations(cold, 101), 3)
	require.False(t, vt.hasLiveQuorum(cold, 101))
	vt.updateTrustedQuorumAndNegativeUNL(nodes, 1, nodes[:1])
	require.False(t, vt.hasLiveQuorum(cold, 101))
	vt.updateTrustedQuorumAndNegativeUNL(nodes, 1, nil)
	require.True(t, vt.hasLiveQuorum(cold, 101))
	vt.flush()
	require.Empty(t, vt.GetTrustedFullValidations(cold, 101))
	require.Empty(t, vt.ArchivedTrustedFullValidations(cold, 101))
}

func TestValidationVoteAcceptance(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	vt := NewValidationTracker(1)
	vt.steadyNow = func() time.Time { return now }
	vt.SetNow(vt.steadyNow)
	nodes := []consensus.NodeID{{1}, {2}, {3}, {4}}
	vt.updateTrustedQuorumAndNegativeUNL(nodes, 1, nodes[1:2])
	parent := &mockLedger{id: consensus.LedgerID{100}, seq: 100, closeTime: now}
	vt.acceptedVoteTip = timingOf(parent)
	child := &mockLedger{id: consensus.LedgerID{101}, seq: 101, parentID: parent.ID(), closeTime: now}
	v := makeTrustedValidation(nodes[1], child.ID(), 101, now)
	v.SetLoadFee(0)
	require.True(t, vt.Add(v))
	v = makeTrustedValidation(nodes[2], parent.ID(), 99, now)
	v.SetLoadFee(500)
	require.True(t, vt.Add(v))
	v = makeTrustedValidation(nodes[3], child.ID(), 101, now)
	v.Full = false
	require.True(t, vt.Add(v))
	require.True(t, vt.Add(makeTrustedValidation(consensus.NodeID{5}, child.ID(), 101, now)))
	var samples [][]uint32
	vt.SetFeeSampleCallback(func(seq uint32, fees []uint32) {
		require.Equal(t, child.Seq(), seq)
		require.True(t, vt.hasLiveQuorum(child.ID(), seq))
		samples = append(samples, fees)
	})
	require.False(t, vt.ReadLedgerVotes(child, now))
	require.Empty(t, samples)
	require.True(t, vt.Add(makeTrustedValidation(nodes[0], child.ID(), 101, now)))
	require.True(t, vt.ReadLedgerVotes(child, now))
	require.True(t, vt.ReadLedgerVotes(child, now))
	require.Len(t, samples, 1)
	require.ElementsMatch(t, []uint32{0, 256, 500}, samples[0])

	// The next check uses the newly accepted height even before local handoff.
	for _, seq := range []uint32{111, 112} {
		require.True(t, vt.Add(makeTrustedValidation(nodes[1], consensus.LedgerID{byte(seq)}, seq, now)))
	}
	now = now.Add(time.Second)
	for _, seq := range []uint32{111, 112} {
		next := &mockLedger{id: consensus.LedgerID{byte(seq)}, seq: seq, closeTime: now}
		require.False(t, vt.ReadLedgerVotes(next, now))
	}
	now = now.Add(599 * time.Second)
	vt.expireVotes()
	require.Len(t, vt.GetTrustedFullValidations(consensus.LedgerID{111}, 111), 1)
	require.Empty(t, vt.GetTrustedFullValidations(consensus.LedgerID{112}, 112))
}

func TestValidationVoteBeforeArchiveFloor(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	vt := NewValidationTracker(1)
	vt.steadyNow = func() time.Time { return now }
	vt.SetNow(vt.steadyNow)
	node, id := consensus.NodeID{1}, consensus.LedgerID{2}
	vt.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
	vt.SetSeqToKeep(1023, 1280)
	vt.setMinSeq(1024)
	require.True(t, vt.Add(makeTrustedValidation(node, id, 1023, now)))
	require.Empty(t, vt.ArchivedTrustedFullValidations(id, 1023))
	later := makeTrustedValidation(node, consensus.LedgerID{3}, 1152, now)
	later.SignTime = vt.latestValidation(node).SignTime
	require.Equal(t, valStatusStale, vt.addStatus(later))
	require.Equal(t, id, vt.latestValidation(node).LedgerID)
	now = now.Add(10 * time.Minute)
	vt.expireVotes()
	require.Len(t, vt.GetTrustedFullValidations(id, 1023), 1)
}

func TestValidationVoteSequenceClocks(t *testing.T) {
	start := time.Unix(1_750_000_000, 0)
	steady, network := start, start
	vt := NewValidationTracker(2)
	vt.steadyNow = func() time.Time { return steady }
	vt.SetNow(func() time.Time { return network })
	nodes := []consensus.NodeID{{1}, {2}, {3}}
	vt.SetTrustedAndQuorum(nodes, 2)
	id := consensus.LedgerID{1}
	vt.SetSeqToKeep(100, 101)
	require.True(t, vt.Add(makeTrustedValidation(nodes[0], id, 100, network)))
	require.True(t, vt.Add(makeTrustedValidation(nodes[1], consensus.LedgerID{2}, 101, network)))
	steady, network = start.Add(599*time.Second), start.Add(601*time.Second)
	vt.flushStale()
	vt.expireVotes()
	partial := makeTrustedValidation(nodes[0], id, 100, network)
	partial.Full = false
	require.Equal(t, valStatusBadSeq, vt.addStatus(partial))
	require.True(t, vt.Add(makeTrustedValidation(nodes[2], consensus.LedgerID{2}, 101, network)))
	steady = start.Add(600 * time.Second)
	vt.expireVotes()
	require.Len(t, vt.GetTrustedFullValidations(id, 100), 1)
	require.Contains(t, vt.bySequence, uint32(100))
	require.NotContains(t, vt.bySequence, uint32(101))
	require.Equal(t, valStatusBadSeq, vt.addStatus(partial))
	steady = steady.Add(time.Nanosecond)
	require.True(t, vt.Add(partial))
	require.Empty(t, vt.GetTrustedFullValidations(id, 100))
}

func TestValidationVoteBelowArchiveFloorAtTip(t *testing.T) {
	a := newMockAdaptor()
	a.now = time.Unix(1_750_000_000, 0)
	a.lastLCL.(*mockLedger).seq = 1023
	id := a.lastLCL.ID()
	a.ledgers[id] = a.lastLCL
	a.validatedLedgerHashOverride = id
	nodes := []consensus.NodeID{{2}, {3}, {4}}
	a.setTrusted(nodes)
	a.quorum = 3
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	vt := e.validationTracker
	require.True(t, vt.Add(makeTrustedValidation(nodes[0], id, 1023, a.now)))
	vt.setMinSeq(1024)
	a.now = a.now.Add(599 * time.Second)
	partial := makeTrustedValidation(nodes[1], id, 1023, a.now)
	partial.Full = false
	result, err := e.ProcessVerifiedValidation(partial, consensus.ValidationOrigin{PeerID: 1})
	require.NoError(t, err)
	require.Equal(t, consensus.ValidationCurrent, result.Status)
	require.Equal(t, 1, vt.getValidationCount(id))
	a.now = a.now.Add(time.Second)
	vt.expireVotes()
	require.Len(t, vt.GetTrustedFullValidations(id, 1023), 1)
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

func TestValidationVoteConsensusBuilt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		localPeers  int
		alternative int
		wantVotes   int
	}{
		{"above quorum", 0, 9, 9},
		{"exact quorum", 0, 8, 0},
		{"our vote completes quorum", 7, 9, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMockAdaptor()
			start := time.Unix(1_750_000_000, 0)
			a.now = start
			a.lastLCL.(*mockLedger).closeTime = start
			a.validatedLedgerHashOverride = a.lastLCL.ID()
			nodes := []consensus.NodeID{a.nodeID, {2}, {3}, {4}, {5}, {6}, {7}, {8}, {9}, {10}}
			a.setTrusted(nodes)
			a.quorum = 8
			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			require.NoError(t, e.StartRound(consensus.RoundID{Seq: 101, ParentHash: a.lastLCL.ID()}, true))
			driveToEstablish(t, e, a)
			vt := e.validationTracker
			built, missing := consensus.LedgerID{101}, consensus.LedgerID{102}
			for _, node := range nodes[1 : 1+tc.localPeers] {
				require.True(t, vt.Add(makeTrustedValidation(node, built, 101, start)))
			}
			for _, node := range nodes[1 : 1+tc.alternative] {
				require.True(t, vt.Add(makeTrustedValidation(node, missing, 102, start)))
			}

			a.now = start.Add(time.Minute)
			e.mu.Lock()
			e.acceptLedger(consensus.ResultSuccess)
			e.mu.Unlock()
			require.Equal(t, built, a.lastLCL.ID())
			require.Len(t, a.validationsBroadcast, 1)
			require.True(t, a.validationsBroadcast[0].Full)
			a.opMode = consensus.OpModeDisconnected
			a.now = start.Add(10 * time.Minute)
			e.TimerEntry()
			require.Len(t, vt.GetTrustedFullValidations(missing, 102), tc.wantVotes)
			require.Len(t, vt.GetTrustedFullValidations(built, 101), tc.localPeers+1)
		})
	}
}

func TestValidationVoteQuorumDuringEstablish(t *testing.T) {
	a := newMockAdaptor()
	a.now = time.Unix(1_750_000_000, 0)
	a.lastLCL.(*mockLedger).closeTime = a.now
	a.validatedLedgerHashOverride = a.lastLCL.ID()
	nodes := []consensus.NodeID{a.nodeID, {2}, {3}, {4}, {5}}
	a.setTrusted(nodes)
	a.quorum = 4
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: 101, ParentHash: a.lastLCL.ID()}, true))
	e.mu.Lock()
	e.closeLedgerAt(a.now)
	e.mu.Unlock()
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Zero(t, e.BuildingLedgerSeq())

	id := consensus.LedgerID{101}
	a.ledgers[id] = &mockLedger{id: id, parentID: a.lastLCL.ID(), seq: 101, closeTime: a.now}
	a.onFullyValidated = func(hash consensus.LedgerID, _ uint32) {
		a.mu.Lock()
		a.validatedLedgerHashOverride = hash
		a.mu.Unlock()
	}
	var samples [][]uint32
	e.validationTracker.SetFeeSampleCallback(func(_ uint32, fees []uint32) {
		samples = append(samples, fees)
	})
	for i, node := range nodes[1:] {
		v := makeTrustedValidation(node, id, 101, a.now)
		if i >= 2 {
			v.SetLoadFee(512)
		}
		result, err := e.ProcessVerifiedValidation(v, consensus.ValidationOrigin{PeerID: 1})
		require.NoError(t, err)
		require.Equal(t, consensus.ValidationCurrent, result.Status)
	}
	require.Equal(t, id, a.GetValidatedLedgerHash())
	require.Empty(t, samples)
	e.mu.Lock()
	e.acceptLedger(consensus.ResultSuccess)
	e.mu.Unlock()
	require.Len(t, a.validationsBroadcast, 1)
	require.True(t, a.validationsBroadcast[0].Full)
	require.Len(t, samples, 1)
	require.ElementsMatch(t, []uint32{256, 256, 256, 512, 512}, samples[0])
}

type voteHandoffAdaptor struct {
	*mockAdaptor
	handoff func(consensus.Ledger)
}

func (a *voteHandoffAdaptor) OnConsensusReached(l consensus.Ledger, _ []*consensus.Validation, _ time.Duration) {
	a.handoff(l)
}

func TestValidationVoteDuringHandoff(t *testing.T) {
	a := &voteHandoffAdaptor{mockAdaptor: newMockAdaptor()}
	a.now = time.Unix(1_750_000_000, 0)
	a.lastLCL.(*mockLedger).closeTime = a.now
	parent := a.lastLCL
	a.validatedLedgerHashOverride = parent.ID()
	nodes := []consensus.NodeID{a.nodeID, {2}, {3}}
	a.setTrusted(nodes)
	a.quorum = 3
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: 101, ParentHash: parent.ID()}, true))
	e.mu.Lock()
	e.closeLedgerAt(a.now)
	e.mu.Unlock()
	vt := e.validationTracker
	require.True(t, vt.Add(makeTrustedValidation(nodes[1], consensus.LedgerID{101}, 101, a.now)))
	prior := makeTrustedValidation(nodes[2], parent.ID(), 100, a.now)
	require.True(t, vt.Add(prior))
	var samples [][]uint32
	vt.SetFeeSampleCallback(func(_ uint32, fees []uint32) { samples = append(samples, fees) })
	a.handoff = func(built consensus.Ledger) {
		require.Empty(t, samples)
		late := makeTrustedValidation(nodes[2], built.ID(), built.Seq(), a.now)
		late.SignTime = prior.SignTime
		result, err := e.ProcessVerifiedValidation(late, consensus.ValidationOrigin{PeerID: 1})
		require.NoError(t, err)
		require.Equal(t, consensus.ValidationStale, result.Status)
		require.Empty(t, samples)
	}
	e.mu.Lock()
	e.acceptLedger(consensus.ResultSuccess)
	e.mu.Unlock()
	require.Equal(t, [][]uint32{{256, 256, 256, 256}}, samples)
}

func TestValidationVoteAcceptanceBoundary(t *testing.T) {
	a := newMockAdaptor()
	start := time.Unix(1_750_000_000, 0)
	l := &mockLedger{id: consensus.LedgerID{9}, seq: 101, closeTime: start}
	a.ledgers[l.ID()] = l
	e := NewEngine(a, DefaultConfig())
	vt := NewValidationTracker(0)
	vt.setQuorumUnavailableFunc(func() bool { return true })
	require.False(t, vt.ReadLedgerVotes(l, start))
	vt.setQuorumUnavailableFunc(nil)
	a.now = start.Add(301 * time.Second)
	ok, err := e.CanAcceptLedger(l.ID())
	require.NoError(t, err)
	require.False(t, ok)
	require.False(t, vt.ReadLedgerVotes(l, a.now))
	a.now = a.now.Add(-time.Nanosecond)
	ok, err = e.CanAcceptLedger(l.ID())
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, vt.ReadLedgerVotes(l, a.now))
}

type voteTipAdaptor struct{ *mockAdaptor }

func (a *voteTipAdaptor) GetValidatedLedger() consensus.Ledger { return a.lastLCL }

func TestValidationVoteBuiltWithUncachedTip(t *testing.T) {
	a := &voteTipAdaptor{newMockAdaptor()}
	now := time.Unix(1_750_000_000, 0)
	a.now = now
	a.lastLCL.(*mockLedger).closeTime = now
	a.validatedLedgerHashOverride = a.lastLCL.ID()
	delete(a.ledgers, a.lastLCL.ID())
	node := consensus.NodeID{2}
	a.trusted[node] = true
	cfg := DefaultConfig()
	cfg.ManualTick = true
	cfg.Clock = func() time.Time { return now }
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	vt := e.validationTracker
	for _, seq := range []byte{100, 110, 111} {
		require.True(t, vt.Add(makeTrustedValidation(node, consensus.LedgerID{seq}, uint32(seq), now)))
	}
	now = now.Add(time.Minute)
	e.mu.Lock()
	for _, seq := range []byte{100, 110, 111} {
		e.readBuiltVotesLocked(&mockLedger{id: consensus.LedgerID{seq}, seq: uint32(seq), closeTime: a.now})
	}
	e.mu.Unlock()
	now = now.Add(9 * time.Minute)
	vt.expireVotes()
	require.Empty(t, vt.GetTrustedFullValidations(consensus.LedgerID{100}, 100))
	require.Len(t, vt.GetTrustedFullValidations(consensus.LedgerID{110}, 110), 1)
	require.Empty(t, vt.GetTrustedFullValidations(consensus.LedgerID{111}, 111))
}

func TestValidationVoteAlternativeSelection(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	vt := NewValidationTracker(1)
	vt.steadyNow = func() time.Time { return now }
	vt.SetNow(vt.steadyNow)
	nodes := []consensus.NodeID{{1}, {2}, {3}, {4}, {5}, {6}, {7}, {8}, {9}, {10}, {11}, {12}}
	vt.updateTrustedQuorumAndNegativeUNL(nodes, 1, []consensus.NodeID{{9}})
	add := func(seq byte, validators ...byte) {
		t.Helper()
		for _, node := range validators {
			v := makeTrustedValidation(consensus.NodeID{node}, consensus.LedgerID{seq}, uint32(seq), now)
			if node == 7 {
				v.Full = false
			}
			if node == 11 {
				v.SignTime = now.Add(-2 * time.Minute)
			}
			require.True(t, vt.Add(v))
		}
	}
	add(102, 1, 2, 3)
	add(103, 4, 5)
	add(104, 6, 7)   // Partial.
	add(105, 8, 9)   // Negative UNL.
	add(106, 10, 11) // Stale at the time of the build.
	add(107, 12, 13) // Untrusted.
	now = now.Add(time.Minute)
	a := newMockAdaptor()
	a.now = now
	a.lastLCL.(*mockLedger).closeTime = now
	a.validatedLedgerHashOverride = a.lastLCL.ID()
	e := NewEngine(a, DefaultConfig())
	e.validationTracker = vt
	vt.acceptedVoteTip = timingOf(a.lastLCL)
	e.readBuiltVotesLocked(&mockLedger{id: consensus.LedgerID{101}, seq: 101, closeTime: now})
	now = now.Add(9 * time.Minute)
	vt.expireVotes()
	require.Len(t, vt.GetTrustedFullValidations(consensus.LedgerID{103}, 103), 2)
	for _, seq := range []uint32{102, 104, 105, 106, 107} {
		require.Empty(t, vt.GetTrustedFullValidations(consensus.LedgerID{byte(seq)}, seq))
	}
}

func TestValidationVoteForcedClose(t *testing.T) {
	for _, mode := range []consensus.Mode{consensus.ModeObserving, consensus.ModeWrongLedger} {
		t.Run(mode.String(), func(t *testing.T) {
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
			id, seq := prev.ID(), prev.Seq()
			if mode == consensus.ModeWrongLedger {
				id, seq = consensus.LedgerID{9}, prev.Seq()+2
				require.True(t, vt.Add(makeTrustedValidation(node, id, seq, a.now)))
			}

			now = now.Add(time.Minute)
			e.TimerEntry()
			require.Equal(t, mode, e.Mode())
			require.Equal(t, consensus.PhaseEstablish, e.Phase())
			a.opMode = consensus.OpModeDisconnected
			now = now.Add(9 * time.Minute)
			e.TimerEntry()
			require.Len(t, vt.GetTrustedFullValidations(id, seq), 1)
			if mode == consensus.ModeWrongLedger {
				require.Empty(t, vt.GetTrustedFullValidations(prev.ID(), prev.Seq()))
			}
		})
	}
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
