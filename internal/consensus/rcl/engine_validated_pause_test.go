package rcl

import (
	"errors"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

type pauseLedgerAdaptor struct {
	*mockAdaptor
	validated uint32
	pending   bool
}

func (a *pauseLedgerAdaptor) GetValidatedLedgerIndex() uint32 { return a.validated }

func (a *pauseLedgerAdaptor) GetTxSet(id consensus.TxSetID) (consensus.TxSet, error) {
	if a.pending && id == (consensus.TxSetID{1}) {
		return nil, errors.New("transaction set pending")
	}
	return a.mockAdaptor.GetTxSet(id)
}

func TestValidatedIndexWithoutCachedLedger(t *testing.T) {
	a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: 102}
	a.now = time.Unix(1_800_000_000, 0).UTC()
	a.validatedLedgerHashOverride = consensus.LedgerID{102}
	require.NotContains(t, a.ledgers, a.GetValidatedLedgerHash())
	e := NewEngine(a, DefaultConfig())
	current := a.lastLCL
	require.Equal(t, uint32(100), current.Seq())
	eligible, _ := e.roundPreferenceLocked(current)
	require.False(t, eligible)

	peer := consensus.NodeID{2}
	e.validationTracker = NewValidationTracker(1)
	e.validationTracker.SetNow(a.Now)
	e.validationTracker.setTrusted([]consensus.NodeID{peer})
	tip, chain := buildChain(100, 'b')
	e.validationTracker.setLedgerAncestryProvider(newTestProvider(chain))
	fork := consensus.LedgerID(tip.hash)
	require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, fork, 100, a.now)))
	for _, tc := range []struct {
		minSeq uint32
		want   consensus.LedgerID
	}{
		{101, current.ID()},
		{100, fork},
		{99, fork},
	} {
		a.validated = tc.minSeq
		a.validatedLedgerHashOverride = consensus.LedgerID{byte(tc.minSeq)}
		require.NotContains(t, a.ledgers, a.GetValidatedLedgerHash())
		preferred, ok := e.validationPreferredForLedgerLocked(current)
		require.True(t, ok)
		require.Equal(t, tc.want, preferred, "minimum sequence %d", tc.minSeq)
	}
}

func TestStartRoundWithValidatedTipOneAhead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached bool
		fork   bool
	}{
		{name: "cached child", cached: true},
		{name: "uncached child"},
		{name: "competing tip", fork: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: 101}
			a.now = time.Unix(1_800_000_000, 0).UTC()
			peer := consensus.NodeID{2}
			a.setTrusted([]consensus.NodeID{a.nodeID, peer})
			a.maxDisallowedSeq = 100
			parent := &mockLedger{id: consensus.LedgerID{100}, seq: 100, closeTime: a.now.Add(-5 * time.Second)}
			a.lastLCL, a.ledgers[parent.ID()] = parent, parent
			var branch byte
			if tc.fork {
				branch = 'b'
			}
			tip, chain := buildChain(101, branch)
			id := consensus.LedgerID(tip.hash)
			a.validatedLedgerHashOverride = id

			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			if tc.cached {
				a.ledgers[id] = &mockLedger{id: id, seq: tip.seq, parentID: consensus.LedgerID(tip.parent)}
			} else {
				e.SetLedgerAncestryProvider(newTestProvider(chain))
			}
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, id, tip.seq, a.now)))
			round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
			require.NoError(t, e.StartRound(round, true))
			e.mu.Lock()
			e.closeLedger()
			e.mu.Unlock()

			if tc.fork {
				require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
				require.Equal(t, consensus.ModeObserving, e.Mode())
				require.Empty(t, a.proposalsBroadcast)
				return
			}
			require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
			require.Equal(t, consensus.ModeProposing, e.Mode())
			require.Len(t, a.proposalsBroadcast, 1)
			require.Equal(t, round, a.proposalsBroadcast[0].Round)
			require.Equal(t, parent.ID(), a.proposalsBroadcast[0].PreviousLedger)
		})
	}
}

type peerPreferenceAdaptor struct {
	*pauseLedgerAdaptor
	tip consensus.Ledger
}

func (a *peerPreferenceAdaptor) GetValidatedLedger() consensus.Ledger { return a.tip }

func TestSwitchWithUncachedValidatedLedger(t *testing.T) {
	a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: 101}
	a.now = time.Unix(1_800_000_000, 500_000_000).UTC()
	tip := &mockLedger{id: consensus.LedgerID{101}, seq: 101, closeTime: a.now}
	a.validatedLedgerHashOverride = tip.ID()
	e := NewEngine(&peerPreferenceAdaptor{pauseLedgerAdaptor: a, tip: tip}, DefaultConfig())
	require.NotContains(t, a.ledgers, tip.ID())

	candidate := &mockLedger{
		id: consensus.LedgerID{102}, seq: 102, parentID: tip.ID(),
		closeTime: a.now.Truncate(time.Second).Add(-5 * time.Minute),
	}
	require.True(t, e.canSwitchToLedgerLocked(candidate))
	candidate.closeTime = candidate.closeTime.Add(-time.Second)
	require.False(t, e.canSwitchToLedgerLocked(candidate))
	candidate.closeTime = a.now
	candidate.parentID = consensus.LedgerID{99}
	require.False(t, e.canSwitchToLedgerLocked(candidate))
	candidate.parentID = tip.ID()
	candidate.seq = 112
	require.False(t, e.canBeCurrentLocked(candidate))
}

func TestPeerPreferenceBeforeBufferedClose(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reports  []consensus.LedgerID
		trusted  bool
		older    bool
		expired  bool
		switched bool
		uncached bool
		missing  bool
	}{
		{name: "no reports"},
		{name: "peer majority", reports: []consensus.LedgerID{{101}, {101}}, switched: true},
		{name: "uncached validated child", reports: []consensus.LedgerID{{101}, {101}}, switched: true, uncached: true},
		{name: "higher hash wins tie", reports: []consensus.LedgerID{{101}}, switched: true},
		{name: "our parent", reports: []consensus.LedgerID{{99}, {99}}},
		{name: "incompatible fork", reports: []consensus.LedgerID{{102}, {102}}},
		{name: "older than uncached tip", reports: []consensus.LedgerID{{103}, {103}}, uncached: true},
		{name: "same height as uncached tip", reports: []consensus.LedgerID{{102}, {102}}, uncached: true},
		{name: "missing target", reports: []consensus.LedgerID{{104}, {104}}, missing: true},
		{name: "trusted child", reports: []consensus.LedgerID{{101}, {101}}, trusted: true},
		{name: "support below validated index", reports: []consensus.LedgerID{{101}, {101}}, older: true},
		{name: "expired support", reports: []consensus.LedgerID{{101}, {101}}, expired: true, switched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: 101}
			a.now = time.Unix(1_800_000_000, 0).UTC()
			peer := consensus.NodeID{2}
			a.setTrusted([]consensus.NodeID{a.nodeID, peer})
			parent := &mockLedger{id: consensus.LedgerID{100}, parentID: consensus.LedgerID{99}, seq: 100, closeTime: a.now}
			child := &mockLedger{id: consensus.LedgerID{101}, parentID: parent.ID(), seq: 101, closeTime: a.now}
			fork := &mockLedger{id: consensus.LedgerID{102}, parentID: parent.ID(), seq: 101, closeTime: a.now}
			a.lastLCL, a.ledgers[parent.ID()] = parent, parent
			a.ledgers[child.ID()], a.ledgers[fork.ID()] = child, fork
			a.validatedLedgerHashOverride = child.ID()
			a.peerLCLs = tc.reports
			if tc.uncached {
				delete(a.ledgers, child.ID())
				a.ledgers[consensus.LedgerID{103}] = &mockLedger{id: consensus.LedgerID{103}, seq: 100, closeTime: a.now}
			}

			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(&peerPreferenceAdaptor{pauseLedgerAdaptor: a, tip: child}, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			if tc.older {
				require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, parent.ID(), parent.Seq(), a.now)))
			}
			if tc.trusted || tc.expired {
				validation := makeTrustedValidation(peer, child.ID(), child.Seq(), a.now)
				validation.SignTime = a.now
				require.True(t, e.validationTracker.Add(validation))
				if tc.expired {
					a.now = a.now.Add(validationCurrentEarly)
				}
			}
			round := consensus.RoundID{Seq: 101, ParentHash: parent.ID()}
			require.NoError(t, e.OnProposal(&consensus.Proposal{
				Round: round, NodeID: peer, PreviousLedger: parent.ID(), CloseTime: a.now, Timestamp: a.now,
			}, 2))
			require.NoError(t, e.StartRound(round, true))
			if tc.missing {
				require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
				require.Equal(t, consensus.ModeWrongLedger, e.Mode())
				require.Equal(t, []consensus.LedgerID{{104}}, a.ledgersRequested)
				require.Empty(t, a.proposalsBroadcast)
				return
			}
			if tc.switched {
				require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
				require.Equal(t, []consensus.Ledger{child}, a.switchedLedgers)
				require.Empty(t, a.ledgersRequested)
				require.Equal(t, child.ID(), e.prevLedger.ID())
				require.Empty(t, a.proposalsBroadcast)
				require.Equal(t, consensus.ModeObserving, e.Mode())
				e.mu.Lock()
				e.closeLedger()
				e.acceptLedger(consensus.ResultSuccess)
				e.mu.Unlock()
				require.Equal(t, 1, a.adjustCloseTimeCalls)
				return
			}
			require.Empty(t, a.switchedLedgers)
			require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
			require.Equal(t, consensus.PhaseEstablish, e.Phase())
			require.Len(t, a.proposalsBroadcast, 1)
			require.Equal(t, parent.ID(), a.proposalsBroadcast[0].PreviousLedger)
		})
	}
}

func TestIncompatiblePeerLedgerKeepsOpenRoundProposing(t *testing.T) {
	a := newMockAdaptor()
	parent := a.lastLCL
	child := chainLedger(101, 2, parent.ID()[0])
	fork := chainLedger(101, 3, parent.ID()[0])
	a.ledgers[child.ID()], a.ledgers[fork.ID()] = child, fork
	a.validatedLedgerHashOverride = child.ID()
	a.peerLCLs = []consensus.LedgerID{fork.ID(), fork.ID()}

	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: 101, ParentHash: parent.ID()}, true))
	for range 2 {
		e.TimerEntry()
		require.Equal(t, consensus.PhaseOpen, e.Phase())
		require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
		require.Equal(t, consensus.ModeProposing, e.Mode())
		require.Equal(t, parent.ID(), e.prevLedger.ID())
	}
}

type preRoundRecoveryAdaptor struct {
	*preferredRecoveryTestAdaptor
	retries int
}

func (a *preRoundRecoveryAdaptor) RetryHeldTransactions() { a.retries++ }

func startPreRoundPeerSwitch(t *testing.T) (*Engine, *preRoundRecoveryAdaptor, <-chan consensus.Ledger) {
	t.Helper()
	base := newMockAdaptor()
	parent := chainLedger(254, 1, 0)
	parent.closeTime = base.now.Add(-2 * time.Minute)
	child := chainLedger(255, 2, 1)
	base.lastLCL, base.ledgers[parent.ID()] = parent, parent
	base.ledgers[child.ID()] = child
	base.validatedLedgerHashOverride = child.ID()
	base.peerLCLs = []consensus.LedgerID{child.ID(), child.ID()}
	base.setTrusted([]consensus.NodeID{base.nodeID})
	switched := make(chan consensus.Ledger, 1)
	notify := func(l consensus.Ledger) {
		if len(base.proposalsRelayed) != 0 {
			t.Error("relayed a buffered proposal before notifying the switch")
		}
		switched <- l
	}
	a := &preRoundRecoveryAdaptor{preferredRecoveryTestAdaptor: &preferredRecoveryTestAdaptor{
		mockAdaptor:     base,
		prepareStarted:  make(chan struct{}),
		prepareRelease:  make(chan struct{}),
		preferredNotify: notify,
	}}
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	e.mu.Lock()
	e.driveNegativeUNLNewValidatorsLocked()
	e.mu.Unlock()
	peer := consensus.NodeID{2}
	base.setTrusted([]consensus.NodeID{base.nodeID, peer})
	base.notifyTrustChanged()

	e.TimerEntry()
	select {
	case <-a.prepareStarted:
	case <-time.After(progressTimeout):
		t.Fatal("preferred ledger preparation did not start")
	}
	require.Equal(t, consensus.PhaseOpen, e.Phase())
	require.NoError(t, e.OnProposal(&consensus.Proposal{
		Round:          consensus.RoundID{Seq: 255, ParentHash: parent.ID()},
		NodeID:         peer,
		PreviousLedger: parent.ID(),
		CloseTime:      a.now,
		Timestamp:      a.now,
	}, 2))
	e.TimerEntry()
	require.Equal(t, consensus.PhaseOpen, e.Phase())
	require.Zero(t, a.retries)
	require.Empty(t, a.onUNLChangeCalls)
	require.Empty(t, a.proposalsBroadcast)
	require.Empty(t, a.proposalsRelayed)
	return e, a, switched
}

func TestPreRoundPeerSwitchWaitsForPublication(t *testing.T) {
	e, a, switched := startPreRoundPeerSwitch(t)
	target := a.GetValidatedLedgerHash()
	require.NoError(t, e.OnProposal(&consensus.Proposal{
		Round:          consensus.RoundID{Seq: 256, ParentHash: target},
		NodeID:         consensus.NodeID{2},
		PreviousLedger: target,
		CloseTime:      a.now,
		Timestamp:      a.now,
	}, 2))
	close(a.prepareRelease)
	select {
	case l := <-switched:
		require.Equal(t, target, l.ID())
	case <-time.After(progressTimeout):
		t.Fatal("prepared ledger was not adopted")
	}
	require.Equal(t, target, e.prevLedger.ID())
	require.Equal(t, consensus.ModeObserving, e.Mode())
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Equal(t, 1, a.retries)
	require.Equal(t, []onUNLChangeCall{{upcomingSeq: 256, nowTrusted: []consensus.NodeID{{2}}}}, a.onUNLChangeCalls)
}

func TestWithdrawnPreRoundPeerSwitchResumesBufferedRound(t *testing.T) {
	e, a, switched := startPreRoundPeerSwitch(t)
	e.preferredRecovery.mu.Lock()
	done := e.preferredRecovery.active.done
	e.preferredRecovery.mu.Unlock()
	a.mu.Lock()
	a.peerLCLs = nil
	a.validatedLedgerHashOverride = consensus.LedgerID{}
	a.mu.Unlock()
	close(a.prepareRelease)
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("withdrawn preparation did not finish")
	}
	e.TimerEntry()
	require.Empty(t, switched)
	require.Equal(t, a.lastLCL.ID(), e.prevLedger.ID())
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Equal(t, 1, a.retries)
	require.Equal(t, []onUNLChangeCall{{upcomingSeq: 255, nowTrusted: []consensus.NodeID{{2}}}}, a.onUNLChangeCalls)
}

func TestPauseWithValidatedLedger(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		movedOn, pending, cacheMiss bool
		validated                   uint32
	}{
		{"moved on", true, false, false, 99},
		{"moved on with acquisition pending", true, true, false, 99},
		{"moved on without cached history", true, false, true, 99},
		{"ordinary acceptance", false, false, false, 99},
		{"ordinary acceptance without a validated ledger", false, false, false, 0},
		{"moved on without a validated ledger", true, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &pauseLedgerAdaptor{mockAdaptor: newMockAdaptor(), validated: tc.validated, pending: tc.pending}
			a.now = time.Unix(1_800_000_000, 0).UTC()
			peer, laggard := consensus.NodeID{2}, consensus.NodeID{3}
			a.setTrusted([]consensus.NodeID{a.nodeID, peer, laggard})
			a.quorum, a.maxDisallowedSeq = 3, 99
			parent := &mockLedger{id: consensus.LedgerID{99}, seq: 99, closeTime: a.now.Add(-10 * time.Second)}
			a.lastLCL, a.ledgers[parent.ID()] = parent, parent
			if tc.validated != 0 {
				a.validatedLedgerHashOverride = parent.ID()
			}

			cfg := DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := NewEngine(a, cfg)
			_, chain := buildChain(101, 0)
			e.SetLedgerAncestryProvider(newTestProvider(chain))
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			require.NoError(t, e.StartRound(consensus.RoundID{Seq: 100, ParentHash: parent.ID()}, true))

			closeWithPeer := func(node consensus.NodeID, set consensus.TxSetID) {
				t.Helper()
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.True(t, e.IsProposing())
				e.mu.Lock()
				e.closeLedger()
				e.mu.Unlock()
				require.Empty(t, e.ourTxSet.Txs())
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					NodeID: node, Round: e.state.Round, PreviousLedger: a.lastLCL.ID(),
					CloseTime: a.now, Timestamp: a.now, TxSet: set,
				}, uint64(node[0])))
			}

			require.True(t, e.validationTracker.Add(&consensus.Validation{
				NodeID: laggard, LedgerID: parent.ID(), LedgerSeq: 99, SignTime: a.now, SeenTime: a.now,
			}))
			if tc.movedOn {
				tx := consensus.TxID{1}
				other, err := a.BuildTxSet([][]byte{tx[:]})
				require.NoError(t, err)
				closeWithPeer(laggard, other.ID())
				if tc.pending {
					require.Contains(t, a.txSetsRequested, other.ID())
					require.Zero(t, e.disputeTracker.count())
				} else {
					require.Equal(t, 1, e.disputeTracker.count())
				}
			} else {
				closeWithPeer(peer, consensus.TxSetID{})
			}

			child := &mockLedger{id: consensus.LedgerID{100}, seq: 100, parentID: parent.ID(), closeTime: a.now}
			a.ledgers[child.ID()] = child
			a.now = a.now.Add(5 * time.Second)
			require.True(t, e.validationTracker.Add(makeTrustedValidation(peer, child.ID(), 100, a.now)))
			require.Equal(t, 1, e.validationTracker.proposersFinished(parent))
			agree, disagree := e.countAgreement()
			want := consensusStateYes
			if tc.movedOn {
				want = consensusStateMovedOn
			}
			state, finished := e.checkConsensusState(5*time.Second, agree, agree+disagree)
			require.Equal(t, want, state)
			require.Equal(t, 1, finished)
			e.TimerEntry()
			require.Equal(t, child.ID(), a.lastLCL.ID())
			require.Equal(t, tc.validated, e.validatedSeqLocked())
			if tc.movedOn {
				require.Empty(t, a.validationsBroadcast)
				require.Zero(t, e.ourLastValidatedSeq)
			} else {
				require.Len(t, a.validationsBroadcast, 1)
				require.Equal(t, uint32(100), e.ourLastValidatedSeq)
			}
			if tc.cacheMiss {
				delete(a.ledgers, parent.ID())
			}

			before := len(a.validationsBroadcast)
			a.now = a.now.Add(5 * time.Second)
			closeWithPeer(peer, consensus.TxSetID{})
			a.now = a.now.Add(2100 * time.Millisecond)
			require.Equal(t, tc.validated, e.validatedSeqLocked())
			e.TimerEntry()
			require.Equal(t, uint32(99), a.GetMaxDisallowedLedgerSeq())
			if tc.validated != 0 {
				require.Equal(t, consensus.PhaseEstablish, e.Phase())
				require.Equal(t, child.ID(), a.lastLCL.ID())
				require.Len(t, a.validationsBroadcast, before)
			} else {
				require.Equal(t, consensus.PhaseOpen, e.Phase())
				require.Equal(t, uint32(101), a.lastLCL.Seq())
				require.Len(t, a.validationsBroadcast, before+1)
				require.Equal(t, uint32(101), a.validationsBroadcast[before].LedgerSeq)
			}
		})
	}
}
