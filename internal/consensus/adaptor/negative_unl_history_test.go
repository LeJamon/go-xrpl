package adaptor

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type voteHistoryAdaptor struct {
	*Adaptor
	now       time.Time
	prev      consensus.Ledger
	finalized uint32
}

func (a *voteHistoryAdaptor) Now() time.Time { return a.now }

func (a *voteHistoryAdaptor) GetLastClosedLedger() (consensus.Ledger, error) {
	return a.prev, nil
}

func (a *voteHistoryAdaptor) OnLedgerFullyValidated(_ consensus.LedgerID, seq uint32) {
	a.finalized = seq
}

func (a *voteHistoryAdaptor) GetLedgerForAcceptance(id consensus.LedgerID) consensus.Ledger {
	if a.prev.ID() == id {
		return a.prev
	}
	return a.Adaptor.GetLedgerForAcceptance(id)
}

func TestCompletedLedgerVoteExpiry(t *testing.T) {
	svc := newTestService(t, nonStandaloneServiceConfig)
	parent := svc.GetClosedLedger()
	svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
	require.NotNil(t, svc.GetValidatedLedger())
	when := parent.CloseTime().Add(10 * time.Second)
	next, err := ledger.NewOpen(parent, when)
	require.NoError(t, err)
	require.NoError(t, next.Close(when, 0))

	for _, tc := range []struct {
		name      string
		candidate *ledger.Ledger
		delay     time.Duration
		completed bool
		wantVotes int
	}{
		{"below quorum", next, 20 * time.Second, true, 1},
		{"at time limit", next, 300*time.Second + 900*time.Millisecond, true, 1},
		{"too old", next, 301 * time.Second, true, 0},
		{"validated tip", parent, 20 * time.Second, true, 0},
		{"historical recheck", next, 20 * time.Second, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []consensus.NodeID{{2}, {3}, {4}}
			a := &voteHistoryAdaptor{
				Adaptor: New(Config{LedgerService: svc, Validators: nodes}),
				now:     parent.CloseTime(),
				prev:    WrapLedger(parent),
			}
			cfg := rcl.DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			a.SetOperatingMode(consensus.OpModeDisconnected)
			tracker := a.validationHistorian.(*rcl.ValidationTracker)
			candidate := WrapLedger(tc.candidate)
			id, seq := candidate.ID(), candidate.Seq()
			require.True(t, tracker.Add(&consensus.Validation{
				NodeID: nodes[0], LedgerID: id, LedgerSeq: seq,
				SignTime: a.now, SeenTime: a.now, Full: true,
			}))
			a.now = a.now.Add(tc.delay)
			if tc.completed {
				a.readCompletedVotes(candidate, a.now)
			}
			_, result := a.recheckFullyValidated(seq, id)
			require.Equal(t, validationRecheckBelowQuorum, result)

			a.now = parent.CloseTime().Add(10 * time.Minute)
			engine.TimerEntry()
			require.Len(t, tracker.GetTrustedFullValidations(id, seq), tc.wantVotes)
			_, result = a.recheckFullyValidated(seq, id)
			require.Equal(t, validationRecheckBelowQuorum, result)
		})
	}
}

func TestValidationVoteTrustChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		publish bool
		delay   time.Duration
	}{
		{"missing ledger", false, 599 * time.Second},
		{"published ledger", true, 599 * time.Second},
		{"published after expiry", true, 600 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(t, nonStandaloneServiceConfig)
			parent := svc.GetClosedLedger()
			svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
			require.NoError(t, svc.SwitchToPreferredLedger(parent))
			start := time.Unix(1_750_000_000, 0).UTC()
			now := start
			id, seq := consensus.LedgerID{9}, parent.Sequence()+1
			if tc.publish {
				_, err := svc.AcceptConsensusResult(t.Context(), parent, nil, nil, start.Add(-10*time.Second), true)
				require.NoError(t, err)
				id = svc.GetClosedLedger().Hash()
			}
			nodes := []consensus.NodeID{{1}, {2}, {3}, {4}}
			a := New(Config{LedgerService: svc, Validators: nodes})
			require.Equal(t, 4, a.GetQuorum())
			cfg := rcl.DefaultConfig()
			cfg.ManualTick = true
			cfg.Clock = func() time.Time { return now }
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			tracker := a.validationHistorian.(*rcl.ValidationTracker)
			tracker.SetNow(cfg.Clock)
			parentID := consensus.LedgerID(parent.Hash())
			require.True(t, tracker.Add(&consensus.Validation{
				NodeID: nodes[0], LedgerID: parentID, LedgerSeq: seq - 1, SignTime: now.Add(-time.Second), Full: true,
			}))
			for _, node := range nodes[:3] {
				require.True(t, tracker.Add(&consensus.Validation{
					NodeID: node, LedgerID: id, LedgerSeq: seq, SignTime: now, Full: true, LoadFee: 320,
				}))
			}
			require.Equal(t, parent.Sequence(), svc.GetValidatedLedgerIndex())
			// The parent expires a minute after the child unless fee sampling reads it.
			now = start.Add(time.Minute)
			require.Len(t, tracker.GetTrustedFullValidations(parentID, seq-1), 1)
			svc.FeeTrack().SetRemoteFee(777)
			now = start.Add(tc.delay)
			if tc.delay == 10*time.Minute {
				engine.TimerEntry()
				require.Empty(t, tracker.GetTrustedFullValidations(id, seq))
			}
			a.SetTrustedValidators(nodes[:3], [][33]byte{{1}, {2}, {3}})
			require.Equal(t, 3, a.GetQuorum())
			require.Equal(t, seq, a.NetworkValidatedLedgerSeq())
			if tc.publish {
				require.Equal(t, seq, svc.GetValidatedLedgerIndex())
				svc.SetValidatedLedgerAgeClock(cfg.Clock)
				require.Equal(t, tc.delay, svc.GetValidatedLedgerAge())
			} else {
				require.Equal(t, parent.Sequence(), svc.GetValidatedLedgerIndex())
			}
			require.Equal(t, uint32(777), svc.FeeTrack().RemoteFee())
			now = start.Add(10 * time.Minute)
			engine.TimerEntry()
			require.Empty(t, tracker.GetTrustedFullValidations(id, seq))
			now = start.Add(11 * time.Minute)
			engine.TimerEntry()
			require.Empty(t, tracker.GetTrustedFullValidations(parentID, seq-1))
			signTime, result := a.recheckFullyValidated(seq, id)
			require.Equal(t, validationRecheckAccepted, result)
			require.Equal(t, start, signTime)
		})
	}
}

type voteClockAdaptor struct {
	*Adaptor
	now time.Time
}

func (a *voteClockAdaptor) Now() time.Time { return a.now }

func TestValidationVoteHeldLedger(t *testing.T) {
	for _, tc := range []struct {
		name       string
		age        time.Duration
		trustOnly  bool
		wantParent int
		wantFee    uint32
	}{
		{"current", 300*time.Second + 900*time.Millisecond, false, 1, 320},
		{"stale parent", 301 * time.Second, false, 0, 777},
		{"trust change only", time.Minute, true, 0, 777},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(t, nonStandaloneServiceConfig)
			parent := svc.GetClosedLedger()
			svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
			require.NoError(t, svc.SwitchToPreferredLedger(parent))
			start := parent.CloseTime()
			seq, err := svc.AcceptConsensusResult(t.Context(), parent, nil, nil, start.Add(5*time.Second), true)
			require.NoError(t, err)
			id := consensus.LedgerID(svc.GetClosedLedger().Hash())
			nodes := []consensus.NodeID{{1}, {2}, {3}, {4}}
			a := &voteClockAdaptor{Adaptor: New(Config{LedgerService: svc, Validators: nodes}), now: start}
			cfg := rcl.DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			tracker := a.validationHistorian.(*rcl.ValidationTracker)
			require.True(t, tracker.Add(&consensus.Validation{
				NodeID: nodes[0], LedgerID: parent.Hash(), LedgerSeq: seq - 1, SignTime: start, Full: true,
			}))
			a.now = start.Add(5 * time.Second)
			for _, node := range nodes[:3] {
				require.True(t, tracker.Add(&consensus.Validation{
					NodeID: node, LedgerID: id, LedgerSeq: seq, SignTime: a.now, Full: true, LoadFee: 320,
				}))
			}
			svc.FeeTrack().SetRemoteFee(777)
			a.now = start.Add(tc.age)
			if tc.trustOnly {
				a.SetTrustedValidators(nodes[:3], [][33]byte{{1}, {2}, {3}})
			} else {
				result, err := engine.ProcessVerifiedValidation(&consensus.Validation{
					NodeID: nodes[3], LedgerID: id, LedgerSeq: seq, SignTime: a.now, Full: true, LoadFee: 320,
				}, consensus.ValidationOrigin{PeerID: 1})
				require.NoError(t, err)
				require.Equal(t, consensus.ValidationCurrent, result.Status)
			}
			require.Equal(t, seq, svc.GetValidatedLedgerIndex())
			require.Equal(t, tc.wantFee, svc.FeeTrack().RemoteFee())
			a.now = start.Add(610 * time.Second)
			engine.TimerEntry()
			require.Len(t, tracker.GetTrustedFullValidations(parent.Hash(), seq-1), tc.wantParent)
			if tc.trustOnly {
				require.Empty(t, tracker.GetTrustedFullValidations(id, seq))
			} else {
				require.Len(t, tracker.GetTrustedFullValidations(id, seq), 4)
			}
		})
	}
}

func TestValidationVoteRoundNegativeUNL(t *testing.T) {
	key := makeRawMasterKey(1)
	nodes := []consensus.NodeID{consensus.CalcNodeID(key), {2}, {3}, {4}, {5}}
	raw, err := pseudo.SerializeNegativeUNLSLE(&pseudo.NegativeUNLSLE{
		DisabledValidators: []pseudo.DisabledValidator{{PublicKey: key[:], FirstLedgerSequence: 256}},
	})
	require.NoError(t, err)
	for _, tc := range []struct {
		name        string
		archiveLead bool
		voters      []consensus.NodeID
		wantQuorum  bool
	}{
		{"newly disabled still counts during build", true, nodes[:4], true},
		{"disabled at round start despite archive lag", false, nodes[:4], false},
		{"other voters reach quorum", false, nodes[1:], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(t, nonStandaloneServiceConfig)
			parent := svc.GetClosedLedger()
			svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
			require.NoError(t, svc.SwitchToPreferredLedger(parent))
			when := parent.CloseTime().Add(5 * time.Second)
			flag, err := ledger.NewOpen(parent, when)
			require.NoError(t, err)
			require.NoError(t, flag.Insert(keylet.NegativeUNL(), raw))
			require.NoError(t, flag.Close(when, 0))
			prev, candidate := parent, flag
			if !tc.archiveLead {
				prev = flag
				when = when.Add(5 * time.Second)
				candidate, err = ledger.NewOpen(prev, when)
				require.NoError(t, err)
				require.NoError(t, candidate.Close(when, 0))
			}
			a := &voteHistoryAdaptor{
				Adaptor: New(Config{LedgerService: svc, Validators: nodes}),
				now:     when,
				prev:    WrapLedger(prev),
			}
			cfg := rcl.DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			e := rcl.NewEngine(a, cfg)
			require.NoError(t, e.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, e.Stop()) })
			tracker := a.validationHistorian.(*rcl.ValidationTracker)
			for _, node := range tc.voters {
				require.True(t, tracker.Add(&consensus.Validation{
					NodeID: node, LedgerID: candidate.Hash(), LedgerSeq: candidate.Sequence(),
					SignTime: when, Full: true,
				}))
			}
			if tc.archiveLead {
				require.NoError(t, svc.SwitchToPreferredLedger(flag))
				svc.SetValidatedLedgerAt(flag.Sequence(), flag.Hash(), when)
				require.Equal(t, nodes[:1], a.GetNegativeUNL())
			} else {
				require.Empty(t, a.GetNegativeUNL())
			}
			require.Equal(t, tc.wantQuorum, tracker.ReadLedgerVotes(WrapLedger(candidate), when))
		})
	}
}

func TestValidationVoteAcceptanceOrder(t *testing.T) {
	for _, scenario := range []string{"local build", "trust then arrival", "held by hash"} {
		t.Run(scenario, func(t *testing.T) {
			svc := newTestService(t, nonStandaloneServiceConfig)
			parent := svc.GetClosedLedger()
			svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
			require.NoError(t, svc.SwitchToPreferredLedger(parent))
			when := parent.CloseTime().Add(5 * time.Second)
			probe := newTestService(t, nonStandaloneServiceConfig)
			require.NoError(t, probe.SwitchToPreferredLedger(parent))
			seq, err := probe.AcceptConsensusResult(t.Context(), parent, nil, nil, when, true)
			require.NoError(t, err)
			child := probe.GetClosedLedger()
			id := consensus.LedgerID(child.Hash())
			nodes := []consensus.NodeID{{1}, {2}, {3}, {4}, {5}}
			cfg := Config{LedgerService: svc, Validators: nodes}
			switch scenario {
			case "trust then arrival":
				cfg.Validators = append(nodes, consensus.NodeID{6})
				_, err := svc.AcceptConsensusResult(t.Context(), parent, nil, nil, when, true)
				require.NoError(t, err)
				require.Equal(t, child.Hash(), svc.GetClosedLedger().Hash())
			case "held by hash":
				storeRecoveryLedger(t, svc, child)
				cfg.LedgerService = uncachedValidatedLedgers{svc}
			}
			a := &voteClockAdaptor{Adaptor: New(cfg), now: when}
			config := rcl.DefaultConfig()
			config.ManualTick, config.Clock = true, a.Now
			engine := rcl.NewEngine(a, config)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			svc.FeeTrack().SetRemoteFee(777)
			send := func(node int, hash consensus.LedgerID, reported, fee uint32) consensus.ValidationStatus {
				t.Helper()
				result, err := engine.ProcessVerifiedValidation(&consensus.Validation{
					NodeID: nodes[node], LedgerID: hash, LedgerSeq: reported, SignTime: a.now, Full: true, LoadFee: fee,
				}, consensus.ValidationOrigin{PeerID: 1})
				require.NoError(t, err)
				return result.Status
			}
			for i, fee := range []uint32{256, 256, 512} {
				require.Equal(t, consensus.ValidationCurrent, send(i, id, seq, fee))
			}
			if scenario == "held by hash" {
				// Equal signing times retain the child's vote without triggering acceptance.
				require.Equal(t, consensus.ValidationCurrent, send(3, parent.Hash(), seq-1, 512))
				require.Equal(t, consensus.ValidationStale, send(3, id, seq, 512))
				require.Equal(t, uint32(777), svc.FeeTrack().RemoteFee())
				require.Equal(t, consensus.ValidationCurrent, send(4, id, seq+1, 512))
				require.Equal(t, uint32(512), svc.FeeTrack().RemoteFee())
				return
			}
			require.Equal(t, consensus.ValidationCurrent, send(3, id, seq, 512))
			if scenario == "local build" {
				set, err := a.BuildTxSet(nil)
				require.NoError(t, err)
				built, err := a.BuildLedger(t.Context(), WrapLedger(parent), set, when, true, nil, 0)
				require.NoError(t, err)
				require.Equal(t, id, built.ID())
			} else {
				require.Equal(t, 5, a.GetQuorum())
				a.SetTrustedValidators(nodes, [][33]byte{{1}, {2}, {3}, {4}, {5}})
			}
			require.Equal(t, 4, a.GetQuorum())
			require.Equal(t, seq, svc.GetValidatedLedgerIndex())
			require.Equal(t, uint32(777), svc.FeeTrack().RemoteFee())
			require.Equal(t, consensus.ValidationCurrent, send(4, id, seq, 256))
			require.Equal(t, uint32(256), svc.FeeTrack().RemoteFee())
		})
	}
}

func TestValidationVoteGenericQuorum(t *testing.T) {
	nodes := []consensus.NodeID{{2}, {3}}
	f := newRouterFixture(t, withReplaySupport(), withoutIdentity(), withUNL(nodes...),
		withServiceConfig(nonStandaloneServiceConfig))
	parent := f.svc.GetClosedLedger()
	f.svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
	require.NoError(t, f.svc.SwitchToPreferredLedger(parent))
	f.adaptor.closeOffsetNs.Store(int64(time.Until(parent.CloseTime())))
	child := buildStandardReplayTestChain(t, f.router, parent, 1)[0]
	start := time.Unix(1_750_000_000, 0)
	now := start
	cfg := rcl.DefaultConfig()
	cfg.ManualTick = true
	cfg.Clock = func() time.Time { return now }
	engine := rcl.NewEngine(f.adaptor, cfg)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	tracker := f.adaptor.validationHistorian.(*rcl.ValidationTracker)
	require.True(t, tracker.Add(&consensus.Validation{
		NodeID: nodes[0], LedgerID: parent.Hash(), LedgerSeq: parent.Sequence(),
		SignTime: f.adaptor.Now().Add(-time.Second), Full: true,
	}))
	trackCatchupPeer(f.router, 7, child.seq)
	_, started, reference := f.router.RequestLedger(child.hash, 0)
	require.True(t, started)
	require.False(t, reference)
	f.svc.FeeTrack().SetRemoteFee(777)
	for _, node := range nodes {
		require.True(t, tracker.Add(&consensus.Validation{
			NodeID: node, LedgerID: child.hash, LedgerSeq: child.seq,
			SignTime: f.adaptor.Now(), Full: true, LoadFee: 320,
		}))
	}
	il := f.router.catchupReplay.registry.Find(child.hash)
	require.NotNil(t, il)
	require.Equal(t, inbound.ReasonGeneric, il.Reason())
	require.Equal(t, uint32(777), f.svc.FeeTrack().RemoteFee())
	now = start.Add(time.Minute)
	completeIssue1863FullStatePivot(t, f.router, child)
	require.Equal(t, parent.Sequence(), f.svc.GetValidatedLedgerIndex())
	require.Equal(t, uint32(320), f.svc.FeeTrack().RemoteFee())

	f.adaptor.SetOperatingMode(consensus.OpModeDisconnected)
	now = start.Add(610 * time.Second)
	engine.TimerEntry()
	require.Len(t, tracker.GetTrustedFullValidations(child.hash, child.seq), 2)
	require.Len(t, tracker.GetTrustedFullValidations(parent.Hash(), parent.Sequence()), 1)

	// A later handoff of the same ledger must not renew either set.
	now = start.Add(700 * time.Second)
	f.adaptor.readCompletedVotes(WrapLedger(child.ledger), f.adaptor.Now())
	now = start.Add(1210 * time.Second)
	engine.TimerEntry()
	require.Empty(t, tracker.GetTrustedFullValidations(child.hash, child.seq))
	require.Empty(t, tracker.GetTrustedFullValidations(parent.Hash(), parent.Sequence()))
}

type failedGenericLedgerStore struct {
	catchupLedgers
	attempted bool
}

func (s *failedGenericLedgerStore) StorePreparedLedger(context.Context, *service.PreparedLedger) error {
	s.attempted = true
	return context.Canceled
}

type historyVoteStore struct {
	catchupLedgers
	lookups int
}

func (s *historyVoteStore) GetLedgerByHash(hash [32]byte) (*ledger.Ledger, error) {
	s.lookups++
	return s.catchupLedgers.GetLedgerByHash(hash)
}

func TestValidationVoteHistoryAcquisition(t *testing.T) {
	node := consensus.NodeID{2}
	f := newRouterFixture(t, withReplaySupport(), withoutIdentity(), withUNL(node, consensus.NodeID{3}),
		withServiceConfig(nonStandaloneServiceConfig), withHistory(true, 256, false))
	parent := f.svc.GetClosedLedger()
	f.svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
	require.NoError(t, f.svc.SwitchToPreferredLedger(parent))
	f.adaptor.closeOffsetNs.Store(int64(time.Until(parent.CloseTime())))
	links := buildStandardReplayTestChain(t, f.router, parent, 2)
	missing, tip := links[0], links[1]
	now := time.Unix(1_750_000_000, 0)
	cfg := rcl.DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, func() time.Time { return now }
	engine := rcl.NewEngine(f.adaptor, cfg)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	tracker := f.adaptor.validationHistorian.(*rcl.ValidationTracker)
	require.True(t, tracker.Add(&consensus.Validation{
		NodeID: node, LedgerID: missing.hash, LedgerSeq: missing.seq,
		SignTime: f.adaptor.Now(), Full: true,
	}))
	require.NoError(t, f.svc.SwitchToPreferredLedger(tip.ledger))
	f.svc.SetValidatedLedger(tip.seq, tip.hash)
	require.Equal(t, tip.seq, f.svc.GetValidatedLedgerIndex())
	c := f.router.catchupReplay
	store := &historyVoteStore{catchupLedgers: f.svc}
	c.ledgers = store
	require.NotNil(t, c.prepareHistoryAcquisition(missing.seq, missing.hash, 7))
	now = now.Add(time.Minute)
	completeIssue1863FullStatePivot(t, f.router, missing)
	require.Zero(t, store.lookups)
	require.Equal(t, tip.seq, f.svc.GetValidatedLedgerIndex())
	f.adaptor.SetOperatingMode(consensus.OpModeDisconnected)
	now = now.Add(9 * time.Minute)
	engine.TimerEntry()
	require.Len(t, tracker.GetTrustedFullValidations(missing.hash, missing.seq), 1)
}

func TestValidationVoteAcquisition(t *testing.T) {
	generic := func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
		t.Helper()
		l := links[0]
		trackCatchupPeer(f.router, 7, l.seq)
		_, started, reference := f.router.RequestLedger(l.hash, 0)
		require.True(t, started)
		require.False(t, reference)
		il := f.router.catchupReplay.registry.Find(l.hash)
		require.NotNil(t, il)
		require.Equal(t, inbound.ReasonGeneric, il.Reason())
		completeIssue1863FullStatePivot(t, f.router, l)
	}

	for _, tc := range []struct {
		name      string
		wantVotes int
		complete  func(*testing.T, *routerFixture, []standardReplayTestLink)
	}{
		{"generic by hash", 1, generic},
		{"replay superseded after storage", 1, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			armStandardReplayPipeline(t, f, links)
			p := &f.router.catchupReplay.replay
			p.phase = syncAcquiringPivot
			completeStandardReplayTestLink(t, f.router, links[0])
			p.phase = syncPivotReady
			owner := p.beginDrain()
			require.NotNil(t, owner)
			p.runDrain(owner)
			require.Len(t, p.results, 1)
			result := <-p.results
			require.NoError(t, result.err)
			p.acquisitionMu.Lock()
			identity := p.identityLocked()
			p.acquisitionMu.Unlock()
			_, canceled := p.cancelIfCurrent(identity, "test_queued_superseded")
			require.True(t, canceled)
			p.handleDrainResult(result)
			require.Zero(t, p.replayPipelineApplied.Load())
			_, err := f.svc.GetLedgerByHash(links[0].hash)
			require.NoError(t, err)
		}},
		{"pivot behind advancing target", 1, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			pivot, target := links[0], links[1]
			c := f.router.catchupReplay
			trackCatchupPeer(f.router, 7, target.seq, target.hash)
			require.True(t, c.recovery.beginFrozenPivotRecovery(pivot.seq, pivot.hash, 7))
			require.True(t, c.recovery.continueFrozenPivotRecovery(target.seq, target.hash, 7))
			completeIssue1863FullStatePivot(t, f.router, pivot)
			require.Equal(t, target.hash, c.replay.targetHash)
			require.True(t, c.replay.phase.isPivotReady())
		}},
		{"network replacement", 1, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			armStandardReplayPipeline(t, f, links)
			c, l := f.router.catchupReplay, links[0]
			require.True(t, c.recovery.reserveReplacement(c.replay.generation, l.seq, l.hash, 7, time.Now()))
			completeIssue1863FullStatePivot(t, f.router, l)
			require.Nil(t, c.replay.replacement)
		}},
		{"local replacement", 0, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			armStandardReplayPipeline(t, f, links)
			c, l := f.router.catchupReplay, links[0]
			storeRecoveryLedger(t, f.svc, l.ledger)
			require.True(t, c.recovery.reserveReplacement(c.replay.generation, l.seq, l.hash, 7, time.Now()))
			require.Nil(t, c.replay.replacement)
			require.Equal(t, l.hash, c.replay.anchorHash)
		}},
		{"stored anchor recheck", 0, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			l := links[0]
			storeRecoveryLedger(t, f.svc, l.ledger)
			require.True(t, f.router.catchupReplay.replay.tryArm(f.svc, l.ledger, l.seq, l.hash, 7))
		}},
		{"switch to stored ledger", 1, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			l := links[0]
			storeRecoveryLedger(t, f.svc, l.ledger)
			require.NoError(t, f.adaptor.OnLedgerSwitched(WrapLedger(l.ledger)))
			require.Equal(t, l.hash, f.svc.GetClosedLedger().Hash())
		}},
		{"failed generic store", 0, func(t *testing.T, f *routerFixture, links []standardReplayTestLink) {
			// A prior copy is still readable when the new publication fails.
			storeRecoveryLedger(t, f.svc, links[0].ledger)
			store := &failedGenericLedgerStore{catchupLedgers: f.svc}
			f.router.catchupReplay.ledgers = store
			generic(t, f, links)
			require.True(t, store.attempted)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := consensus.NodeID{2}
			f := newRouterFixture(t, withReplaySupport(), withoutIdentity(), withUNL(node, consensus.NodeID{3}),
				withServiceConfig(nonStandaloneServiceConfig))
			parent := f.svc.GetClosedLedger()
			f.svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
			require.NoError(t, f.svc.SwitchToPreferredLedger(parent))
			f.adaptor.closeOffsetNs.Store(int64(time.Until(parent.CloseTime())))
			links := buildStandardReplayTestChain(t, f.router, parent, 2)
			l := links[0]
			now := time.Unix(1_750_000_000, 0)
			cfg := rcl.DefaultConfig()
			cfg.ManualTick = true
			cfg.Clock = func() time.Time { return now }
			engine := rcl.NewEngine(f.adaptor, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			tracker := f.adaptor.validationHistorian.(*rcl.ValidationTracker)
			require.True(t, tracker.Add(&consensus.Validation{
				NodeID: node, LedgerID: l.hash, LedgerSeq: l.seq,
				SignTime: f.adaptor.Now(), Full: true,
			}))

			now = now.Add(time.Minute)
			tc.complete(t, f, links)
			require.Equal(t, parent.Sequence(), f.svc.GetValidatedLedgerIndex())
			f.adaptor.SetOperatingMode(consensus.OpModeDisconnected)
			now = now.Add(9 * time.Minute)
			engine.TimerEntry()
			require.Len(t, tracker.GetTrustedFullValidations(l.hash, l.seq), tc.wantVotes)
			_, result := f.adaptor.recheckFullyValidated(l.seq, l.hash)
			require.Equal(t, validationRecheckBelowQuorum, result)
		})
	}
}

func TestNegativeUNLVoteHistory(t *testing.T) {
	zero := time.Unix(1_750_000_000, 0).UTC()
	at := func(seq uint32) time.Time { return zero.Add(time.Duration(int(seq)-1023) * 5 * time.Second) }
	chain := make(map[uint32]*ledger.Ledger)
	prev := newTestService(t).GetClosedLedger()
	for prev.Sequence() < 1279 {
		when := at(prev.Sequence() + 1)
		next, err := ledger.NewOpen(prev, when)
		require.NoError(t, err)
		require.NoError(t, next.Close(when, 0))
		prev = next
		if prev.Sequence() >= 767 {
			chain[prev.Sequence()] = prev
		}
	}

	identity, err := NewValidatorIdentity(testValidatorSeed)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, identity.Close()) })
	keys := make([][33]byte, 10)
	keys[0] = identity.MasterKey
	for i := 1; i < len(keys); i++ {
		seed := [32]byte{byte(i)}
		keys[i][0] = 0xed
		copy(keys[i][1:], ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey))
	}
	nodes := make([]consensus.NodeID, len(keys))
	for i, k := range keys {
		nodes[i] = consensus.CalcNodeID(k)
	}
	for _, tc := range []struct {
		name        string
		observe1024 bool
		partial     uint32
		local, peer uint32
		vote        bool
	}{
		{"observed flag ledger", true, 1, 123, 123, false},
		{"proposed flag ledger", false, 0, 256, 256, true},
		{"at threshold", false, 26, 230, 256, false},
		{"above threshold", false, 25, 231, 256, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &voteHistoryAdaptor{
				Adaptor: New(Config{Identity: identity, Validators: nodes, ValidatorMasterKeys: keys}),
				now:     zero.Add(-1308 * time.Second),
				prev:    WrapLedger(chain[767]),
			}
			require.False(t, a.IsStandalone())
			require.Equal(t, 8, a.GetQuorum())
			cfg := rcl.DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			tracker := a.validationHistorian.(*rcl.ValidationTracker)

			// Sweep at T+12+60k seconds. The last sweep is at T+1272.
			// The parent reads last touch 1156 at T+670 and 1157 at T+675.
			sweep := a.now.Add(time.Minute)
			for seq := uint32(767); seq <= 1279; seq++ {
				if sweep.Before(at(seq)) {
					a.now = sweep
					engine.TimerEntry()
					sweep = sweep.Add(time.Minute)
				}
				a.now, a.prev = at(seq), WrapLedger(chain[seq])
				for i, node := range nodes {
					if i == 9 && seq > 1023 {
						continue
					}
					result, err := engine.ProcessVerifiedValidation(&consensus.Validation{
						NodeID: node, LedgerID: a.prev.ID(), LedgerSeq: seq,
						SignTime: a.now, SeenTime: a.now,
						Full: i != 0 || seq < 1024 || seq >= 1024+tc.partial,
					}, consensus.ValidationOrigin{PeerID: uint64(i + 1)})
					require.NoError(t, err)
					require.Equal(t, consensus.ValidationCurrent, result.Status)
				}
				require.Equal(t, seq, a.finalized)
				if seq == 767 || (seq == 1023 && !tc.observe1024) {
					a.now = a.now.Add(2 * time.Second)
					require.Empty(t, a.GenerateNegativeUNLPseudoTx(a.prev))
				}
			}
			a.now = a.now.Add(2 * time.Second)
			require.True(t, a.IsFeatureEnabledOnLedger(a.prev, "NegativeUNL"))
			blobs := a.GenerateNegativeUNLPseudoTx(a.prev)
			scores, ok := a.buildNegativeUNLScoreTable(chain[1279], tracker)
			require.True(t, ok)
			assert.Equal(t, tc.local, scores[nodes[0]])
			assert.EqualValues(t, 1, scores[nodes[9]])
			for _, node := range nodes[1:9] {
				assert.Equal(t, tc.peer, scores[node])
			}
			set, err := a.BuildTxSet(blobs)
			require.NoError(t, err)
			if !tc.vote {
				require.Empty(t, blobs)
				require.Zero(t, set.ID())
				return
			}
			require.Len(t, blobs, 1)
			id := set.ID()
			require.Equal(t, "b474f439f9e224c3dd2bf1d2fb31441e118df1f6c20519bc926487775bfbf55e", hex.EncodeToString(id[:]))
			tx := decodeTx(t, blobs[0])
			require.Equal(t, "UNLModify", tx["TransactionType"])
			require.EqualValues(t, 1280, asUint(tx["LedgerSequence"]))
			require.EqualValues(t, 1, asUint(tx["UNLModifyDisabling"]))
			require.Equal(t, hex.EncodeToString(keys[9][:]), stringFold(tx["UNLModifyValidator"]))
		})
	}
}
