package rcl

import (
	"math"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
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

type laggardClock struct {
	*mockAdaptor
	next time.Time
}

func (a *laggardClock) Now() time.Time {
	now := a.next
	a.next = now.Add(time.Second)
	return now
}

func TestLaggardScan(t *testing.T) {
	decision := time.Unix(1_800_000_000, 0).UTC()
	a := &laggardClock{mockAdaptor: newMockAdaptor(), next: decision}
	peers := []consensus.NodeID{{2}, {3}, {4}}
	tracker := NewValidationTracker(3)
	tracker.SetNow(func() time.Time { return decision.Add(-time.Second) })
	tracker.setTrusted(peers)
	seen := decision.Add(-18 * time.Second)
	for _, id := range peers[:2] {
		require.True(t, tracker.Add(makeTrustedValidation(id, consensus.LedgerID{99}, 99, seen)))
	}
	e := &Engine{adaptor: a, validationTracker: tracker}
	lagging, offline := e.countLaggardsAndOfflineLocked(100, peers[:2])
	require.Equal(t, 1, lagging)
	require.Equal(t, 1, offline)
	require.NotNil(t, tracker.latestValidation(peers[1]))

	a.next = decision
	tracker = NewValidationTracker(3)
	tracker.SetNow(func() time.Time { return decision.Add(-time.Second) })
	tracker.setTrusted(peers)
	for i, times := range []struct{ signed, received time.Time }{
		{seen, time.Time{}},
		{decision.Add(-validationCurrentEarly), decision},
		{decision.Add(-validationCurrentEarly + time.Second), decision},
	} {
		require.True(t, tracker.Add(&consensus.Validation{
			NodeID: peers[i], LedgerID: consensus.LedgerID{99}, LedgerSeq: 99,
			SignTime: times.signed, SeenTime: times.received,
		}))
	}
	e.validationTracker = tracker
	lagging, offline = e.countLaggardsAndOfflineLocked(100, peers)
	require.Equal(t, 1, lagging)
	require.Equal(t, 2, offline)
	require.Nil(t, tracker.latestValidation(peers[1]))
}

func TestListedValidationDuringLaggardScan(t *testing.T) {
	a := &laggardClock{mockAdaptor: newMockAdaptor()}
	a.now = time.Unix(1_800_000_000, 0).UTC()
	peer, listed := consensus.NodeID{2}, consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{peer})
	e := NewEngine(a, DefaultConfig())
	vt := NewValidationTracker(1)
	vt.SetNow(a.mockAdaptor.Now)
	vt.setTrusted(a.GetTrustedValidators())
	b := ledgertrietest.NewTestLedgerBuilder()
	prev, child := b.Build("a"), b.Build("ab")
	provider := newMapAncestryProvider()
	provider.add(prev)
	provider.add(child)
	vt.setLedgerAncestryProvider(provider)
	require.True(t, vt.Add(&consensus.Validation{
		NodeID: peer, LedgerID: child.ID(), LedgerSeq: child.Seq(),
		SignTime: a.now.Add(-validationCurrentEarly + 3*time.Second), SeenTime: a.now,
	}))
	require.True(t, vt.Add(&consensus.Validation{
		NodeID: listed, LedgerID: prev.ID(), LedgerSeq: prev.Seq(), SignTime: a.now, SeenTime: a.now,
	}))
	e.prevLedger = &mockLedger{id: prev.ID(), seq: prev.Seq()}
	e.validationTracker = vt
	require.Equal(t, 1, vt.proposersFinished(e.prevLedger))
	a.next = a.now
	vt.SetNow(a.Now)
	require.False(t, e.shouldPause(time.Second))
	state, finished := e.checkConsensusState(3*time.Second, 0, 1)
	require.Equal(t, consensusStateNo, state)
	require.Zero(t, finished)
	require.Nil(t, vt.latestValidation(peer))
	require.NotNil(t, vt.latestValidation(listed))
}

func TestLaggardFutureBoundaries(t *testing.T) {
	a := newMockAdaptor()
	a.now = time.Unix(1_800_000_000, 0).UTC()
	peers := []consensus.NodeID{{2}, {3}, {4}}
	tracker := NewValidationTracker(3)
	tracker.SetNow(func() time.Time { return a.now.Add(time.Second) })
	tracker.setTrusted(peers)
	for i, peer := range peers {
		signed := a.now.Add(validationCurrentWall - time.Second)
		seen := a.now.Add(validationCurrentLocal - time.Second)
		switch i {
		case 0:
			signed = signed.Add(time.Second)
		case 1:
			seen = seen.Add(time.Second)
		}
		require.True(t, tracker.Add(&consensus.Validation{
			NodeID: peer, LedgerID: consensus.LedgerID{99}, LedgerSeq: 99,
			SignTime: signed, SeenTime: seen,
		}))
	}
	e := &Engine{adaptor: a, validationTracker: tracker}
	lagging, offline := e.countLaggardsAndOfflineLocked(100, peers)
	require.Equal(t, 1, lagging)
	require.Equal(t, 2, offline)
	require.NotNil(t, tracker.latestValidation(peers[2]))
}

type laggardValidator struct {
	*mockAdaptor
	configured bool
	validated  uint32
}

func (a *laggardValidator) HasValidatorKeys() bool          { return a.configured }
func (a *laggardValidator) GetValidatedLedgerIndex() uint32 { return a.validated }

type installingValidator struct {
	*laggardValidator
}

func (a *installingValidator) GetTrustedValidatorsAndQuorum() ([]consensus.NodeID, int) {
	a.validated = 99
	return a.mockAdaptor.GetTrustedValidatorsAndQuorum()
}

func TestFirstValidationDuringPauseDecision(t *testing.T) {
	a := &installingValidator{&laggardValidator{mockAdaptor: newMockAdaptor(), configured: true}}
	a.now = time.Unix(1_800_000_000, 0).UTC()
	a.quorum = 2
	peers := []consensus.NodeID{{1}, {2}, {3}}
	a.setTrusted(peers)
	e := NewEngine(a, DefaultConfig())
	e.prevLedger = a.lastLCL
	e.validationTracker = NewValidationTracker(a.quorum)
	e.validationTracker.SetNow(a.Now)
	e.validationTracker.setTrusted(peers)
	for i, seq := range []uint32{99, 100, 100} {
		require.True(t, e.validationTracker.Add(makeTrustedValidation(peers[i], consensus.LedgerID{byte(seq)}, seq, a.now)))
	}

	require.Zero(t, a.validated)
	require.True(t, e.shouldPause(time.Second))
	require.EqualValues(t, 99, a.validated)
	require.False(t, e.shouldPause(time.Second))
}

func TestLaggardPauseCountsLocalValidator(t *testing.T) {
	for _, tc := range []struct {
		name              string
		total, quorum     int
		validated         uint32
		self, peer        uint32
		age, elapsed      time.Duration
		configured, pause bool
	}{
		{"local only", 11, 9, 97, 99, 100, 0, 0, true, false},
		{"local and peer", 11, 9, 97, 99, 99, 0, 0, true, true},
		{"local silent", 5, 4, 99, 0, 99, 0, 0, true, true},
		{"unavailable quorum", 5, math.MaxInt, 99, 99, 100, 0, 0, true, false},
		{"boundary", 14, 12, 97, 100, 99, 19200 * time.Millisecond, 0, true, false},
		{"before boundary", 14, 12, 97, 100, 99, 19 * time.Second, 0, true, true},
		{"timeout fraction", 5, 4, 99, 99, 99, 0, 15000500 * time.Microsecond, true, true},
		{"past timeout", 5, 4, 99, 99, 99, 0, 15001 * time.Millisecond, true, false},
		{"no validated ledger", 5, 4, 0, 99, 99, 0, 0, true, false},
		{"observer", 5, 4, 99, 0, 99, 0, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &laggardValidator{mockAdaptor: newMockAdaptor(), configured: tc.configured, validated: tc.validated}
			a.now = time.Unix(1_800_000_000, 0).UTC()
			a.validator, a.quorum = false, tc.quorum
			for i := 1; i <= tc.total; i++ {
				a.trusted[consensus.NodeID{byte(i)}] = true
			}
			e := NewEngine(a, DefaultConfig())
			e.prevLedger = a.lastLCL
			e.validationTracker = NewValidationTracker(tc.quorum)
			e.validationTracker.SetNow(a.Now)
			e.validationTracker.setTrusted(a.GetTrustedValidators())
			for i := 1; i <= tc.total; i++ {
				seq, seen := uint32(100), a.now
				switch i {
				case 1:
					seq = tc.self
				case 2:
					seq, seen = tc.peer, seen.Add(-tc.age)
				}
				if seq == 0 {
					continue
				}
				v := makeTrustedValidation(consensus.NodeID{byte(i)}, consensus.LedgerID{byte(seq)}, seq, seen)
				v.Full = false
				require.True(t, e.validationTracker.Add(v))
			}
			require.Equal(t, tc.pause, e.shouldPause(tc.elapsed))
		})
	}
}

func TestPeerExpiryKeepsLocalLaggard(t *testing.T) {
	a := newMockAdaptor()
	a.now = time.Unix(1_800_000_000, 0).UTC()
	trusted := []consensus.NodeID{a.nodeID, {2}, {3}}
	tracker := NewValidationTracker(3)
	tracker.SetNow(a.Now)
	tracker.setTrusted(trusted)
	require.True(t, tracker.Add(makeTrustedValidation(a.nodeID, consensus.LedgerID{99}, 99, a.now.Add(-time.Second))))
	require.True(t, tracker.Add(makeTrustedValidation(trusted[1], consensus.LedgerID{100}, 100, a.now)))
	require.True(t, tracker.Add(makeTrustedValidation(trusted[2], consensus.LedgerID{99}, 99, a.now.Add(-19_200*time.Millisecond))))
	e := &Engine{adaptor: a, validationTracker: tracker}
	lagging, offline := e.countLaggardsAndOfflineLocked(100, trusted)
	require.Equal(t, 1, lagging)
	require.Equal(t, 1, offline)
}

func TestStaleSuccessorSupport(t *testing.T) {
	t.Run("expires before pause", func(t *testing.T) { checkSuccessorExpiry(t, true) })
	t.Run("expires after pause", func(t *testing.T) { checkSuccessorExpiry(t, false) })
}

func checkSuccessorExpiry(t *testing.T, beforePause bool) {
	t.Helper()
	a := newMockAdaptor()
	a.now = time.Unix(1_800_000_000, 0).UTC()
	peer := consensus.NodeID{2}
	tracker := NewValidationTracker(1)
	tracker.SetNow(a.Now)
	tracker.setTrusted([]consensus.NodeID{peer})
	b := ledgertrietest.NewTestLedgerBuilder()
	prev, child := b.Build("a"), b.Build("ab")
	provider := newMapAncestryProvider()
	provider.add(prev)
	provider.add(child)
	tracker.setLedgerAncestryProvider(provider)
	require.True(t, tracker.Add(&consensus.Validation{
		NodeID: peer, LedgerID: child.ID(), LedgerSeq: child.Seq(), Full: true,
		SignTime: a.now.Add(-validationCurrentEarly + time.Second), SeenTime: a.now,
	}))
	parent := &mockLedger{id: prev.ID(), seq: prev.Seq()}
	a.ledgers[parent.ID()] = parent
	a.validatedLedgerHashOverride = parent.ID()
	a.setTrusted([]consensus.NodeID{peer})
	a.quorum = 1
	tracker.flushStale()
	require.Equal(t, 1, tracker.proposersFinished(parent))

	e := NewEngine(a, DefaultConfig())
	e.validationTracker, e.prevLedger = tracker, parent
	if beforePause {
		a.now = a.now.Add(time.Second)
	}
	require.False(t, e.shouldPause(time.Second))
	if beforePause {
		require.Nil(t, tracker.latestValidation(peer))
	} else {
		require.NotNil(t, tracker.latestValidation(peer))
		a.now = a.now.Add(time.Second)
	}
	state, finished := e.checkConsensusState(3*time.Second, 1, 1)
	require.Equal(t, consensusStateYes, state)
	require.Zero(t, finished)
	require.Nil(t, tracker.latestValidation(peer))
	lagging, offline := e.countLaggardsAndOfflineLocked(parent.Seq(), []consensus.NodeID{peer})
	require.Zero(t, lagging)
	require.Equal(t, 1, offline)
	require.Zero(t, tracker.proposersFinished(parent))
	require.Equal(t, 1, tracker.proposersValidated(child.ID()))
}

func TestAgreementExpiresSuccessorBeforeBuild(t *testing.T) {
	decision := time.Unix(1_800_000_000, 0).UTC()
	a := newMockAdaptor()
	a.now = decision.Add(-5 * time.Second)
	peer := consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{a.nodeID, {2}, peer})
	a.quorum = 3
	e := startLaggardRound(t, a, decision)
	vt := e.validationTracker
	require.True(t, vt.Add(&consensus.Validation{
		NodeID: peer, LedgerID: consensus.LedgerID{4}, LedgerSeq: 101, Full: true,
		SignTime: decision.Add(-validationCurrentEarly + time.Second), SeenTime: decision,
	}))
	require.False(t, e.shouldPause(2100*time.Millisecond))
	require.NotNil(t, vt.latestValidation(peer))
	a.now = decision.Add(time.Second)
	expiredAtBuild := false
	a.buildLedgerHook = func() { expiredAtBuild = vt.latestValidation(peer) == nil }
	require.NotNil(t, vt.latestValidation(peer))
	e.mu.Lock()
	e.currentRoundTime = e.now().Sub(e.roundStartTime).Truncate(time.Millisecond)
	e.closeTime.haveConsensus = true
	e.checkConvergence(a.Now(), nil)
	e.mu.Unlock()
	require.True(t, expiredAtBuild)
	require.Equal(t, uint32(101), a.lastLCL.Seq())
}

func TestLaggardAfterKeyRotation(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	a := newMockAdaptor()
	a.now = now
	rotated, current, silent, outsider := consensus.NodeID{2}, consensus.NodeID{3}, consensus.NodeID{4}, consensus.NodeID{5}
	trusted := []consensus.NodeID{rotated, current, silent}
	tracker := NewValidationTracker(3)
	tracker.SetNow(a.Now)
	tracker.setTrusted(trusted)
	old := makeTrustedValidation(rotated, consensus.LedgerID{98}, 98, now.Add(-21*time.Second))
	old.SigningPubKey = consensus.SigningPubKey{1}
	require.True(t, tracker.Add(old))
	fresh := makeTrustedValidation(rotated, consensus.LedgerID{99}, 99, now.Add(-time.Second))
	fresh.SigningPubKey = consensus.SigningPubKey{2}
	require.True(t, tracker.Add(fresh))
	require.True(t, tracker.Add(makeTrustedValidation(current, consensus.LedgerID{100}, 100, now)))
	require.True(t, tracker.Add(makeTrustedValidation(outsider, consensus.LedgerID{99}, 99, now)))

	e := &Engine{adaptor: a, validationTracker: tracker}
	lagging, offline := e.countLaggardsAndOfflineLocked(100, trusted)
	require.Equal(t, 1, lagging)
	require.Equal(t, 1, offline)
}

func TestLaggardExpiryAtMinimumConsensus(t *testing.T) {
	decision := time.Unix(1_800_000_000, 0).UTC()
	a := newMockAdaptor()
	peer := consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{a.nodeID, {2}, peer})
	a.quorum = 3
	a.now = decision.Add(-5 * time.Second)
	e := startLaggardRound(t, a, decision)
	e.roundStartTime = decision.Add(-1950500 * time.Microsecond)
	seen := decision.Add(-20 * time.Second)
	require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, a.lastLCL.ParentID(), 99, seen)))

	a.now = decision.Add(-time.Microsecond)
	require.True(t, e.shouldPause(a.now.Sub(e.roundStartTime)))
	a.now = decision
	require.False(t, e.shouldPause(a.now.Sub(e.roundStartTime)))
	e.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Equal(t, 1950*time.Millisecond, e.currentRoundTime)
	require.Len(t, a.validationsBroadcast, 1)

	a.now = a.now.Add(500 * time.Microsecond)
	e.TimerEntry()
	require.Equal(t, consensus.PhaseOpen, e.Phase())
	require.Equal(t, uint32(101), a.lastLCL.Seq())
	require.Len(t, a.validationsBroadcast, 2)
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

func TestLaggardLocalFreshness(t *testing.T) {
	for _, tc := range []struct {
		name             string
		localAge         time.Duration
		lagging, offline int
		pause            bool
	}{
		{"fresh", 19 * time.Second, 1, 0, false},
		{"at cutoff", 20 * time.Second, 1, 1, true},
		{"stale", 21 * time.Second, 1, 1, true},
		{"missing after emission", 4 * time.Minute, 1, 1, true},
		{"offline without laggards", 21 * time.Second, 0, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := time.Unix(1_800_000_000, 0).UTC()
			a := newMockAdaptor()
			a.setTrusted([]consensus.NodeID{a.nodeID, {2}, {3}, {4}, {5}})
			a.quorum = 4
			a.now = decision.Add(-tc.localAge)
			e := startLaggardRound(t, a, decision)
			require.Len(t, a.GetTrustedValidators(), 5)
			require.Equal(t, uint32(100), e.ourLastValidatedSeq)
			e.validationTracker.flushStale()
			local := e.validationTracker.latestValidation(a.nodeID)
			if tc.localAge == 4*time.Minute {
				require.Nil(t, local)
			} else {
				require.NotNil(t, local)
				require.Equal(t, tc.localAge, decision.Sub(local.SeenTime))
			}

			seen := decision.Add(-time.Second)
			require.True(t, e.validationTracker.Add(makeTrustedValidation(consensus.NodeID{3}, a.lastLCL.ID(), 100, seen)))
			require.True(t, e.validationTracker.Add(&consensus.Validation{
				NodeID: consensus.NodeID{4}, LedgerID: a.lastLCL.ID(), LedgerSeq: 100,
				SignTime: seen, SeenTime: seen,
			}))
			if tc.lagging > 0 {
				require.True(t, e.validationTracker.Add(&consensus.Validation{
					NodeID: consensus.NodeID{5}, LedgerID: a.lastLCL.ParentID(), LedgerSeq: 99,
					SignTime: seen, SeenTime: seen,
				}))
			}
			checkLaggardDecision(t, e, a, tc.lagging, tc.offline, tc.pause)
		})
	}
}
