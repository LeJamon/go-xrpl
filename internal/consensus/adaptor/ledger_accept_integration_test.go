package adaptor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/require"
)

func TestBroadcastValidationRejectsAuthenticatedConflictBeforeIssuingSequence(t *testing.T) {
	a, svc := newTestAdaptorWithService(t)
	t.Cleanup(svc.Stop)
	net := &fakeNetwork{}
	a.sender = net
	tracker := rcl.NewValidationTracker(2)
	nodes := []consensus.NodeID{{1}, {2}}
	tracker.SetTrustedAndQuorum(nodes, 2)
	a.SetValidationHistorian(tracker)
	canonical := consensus.LedgerID{9}
	now := time.Now()
	for _, node := range nodes {
		require.True(t, tracker.Add(&consensus.Validation{NodeID: node, LedgerID: canonical,
			LedgerSeq: 100, SignTime: now, SeenTime: now, Full: true}))
	}
	err := a.BroadcastValidation(&consensus.Validation{LedgerID: consensus.LedgerID{8}, LedgerSeq: 100, Full: true})
	require.ErrorIs(t, err, service.ErrConsensusPublicationStale)
	require.Empty(t, broadcastValidations(net))
	require.Zero(t, a.lastIssuedValidationSeq.Load())
	require.NoError(t, a.BroadcastValidation(&consensus.Validation{LedgerID: canonical, LedgerSeq: 100, Full: true}))
	require.Len(t, broadcastValidations(net), 1)
	require.Equal(t, uint32(100), a.lastIssuedValidationSeq.Load())
}

func broadcastValidations(net *fakeNetwork) []*consensus.Validation {
	calls := net.calls("BroadcastValidation")
	out := make([]*consensus.Validation, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.value.(*consensus.Validation))
	}
	return out
}

type blockedBuildAdaptor struct {
	*Adaptor
	entered       chan struct{}
	release       chan struct{}
	completed     chan struct{}
	enteredOnce   sync.Once
	releaseOnce   sync.Once
	completedOnce sync.Once
}

func (a *blockedBuildAdaptor) GetPendingTxs() [][]byte {
	return [][]byte{{0x01}}
}

func (a *blockedBuildAdaptor) GetProposableTxs(consensus.Ledger) [][]byte {
	return [][]byte{{0x01}}
}

func (a *blockedBuildAdaptor) BuildTxSet(_ [][]byte) (consensus.TxSet, error) {
	return a.Adaptor.BuildTxSet(nil)
}

func (a *blockedBuildAdaptor) BuildLedger(
	ctx context.Context,
	parent consensus.Ledger,
	txSet consensus.TxSet,
	closeTime time.Time,
	closeTimeCorrect bool,
	disputedTxs [][]byte,
	roundTime time.Duration,
) (consensus.Ledger, error) {
	a.enteredOnce.Do(func() { close(a.entered) })
	<-a.release
	ledger, err := a.Adaptor.BuildLedger(ctx, parent, txSet, closeTime, closeTimeCorrect, disputedTxs, roundTime)
	a.completedOnce.Do(func() { close(a.completed) })
	return ledger, err
}

func (a *blockedBuildAdaptor) releaseBuild() {
	a.releaseOnce.Do(func() { close(a.release) })
}

func TestProductionAdaptorAcceptanceKeepsTimerResponsiveDuringBlockedBuild(t *testing.T) {
	base, svc := newTestAdaptorWithService(t)
	t.Cleanup(svc.Stop)
	net := &fakeNetwork{}
	emitted := make(chan struct{})
	var emittedOnce sync.Once
	net.broadcastValidation = func(*consensus.Validation) error {
		emittedOnce.Do(func() { close(emitted) })
		return nil
	}
	base.sender = net
	base.SetOperatingMode(consensus.OpModeFull)

	blocked := &blockedBuildAdaptor{
		Adaptor:   base,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
		completed: make(chan struct{}),
	}
	config := rcl.DefaultConfig()
	config.ManualTick = true
	clock := jtx.NewManualClock()
	clock.Set(time.Now())
	config.Clock = clock.Now
	config.Timing.LedgerMinClose = 0
	config.Timing.LedgerIdleInterval = 0
	config.Timing.LedgerMinConsensus = 0
	config.Timing.LedgerMaxConsensus = time.Millisecond
	config.Timing.LedgerAbandonConsensus = time.Second
	engine := rcl.NewEngine(blocked, config)
	require.NoError(t, engine.Start(t.Context()))
	require.NotNil(t, base.validationHistorian, "engine did not wire the validation historian")
	t.Cleanup(func() {
		blocked.releaseBuild()
		select {
		case <-blocked.completed:
		case <-time.After(progressTimeout):
			t.Error("production ledger acceptance did not complete during cleanup")
		}
		require.NoError(t, engine.Stop())
	})

	closed := base.ledgerService.GetClosedLedger()
	require.NotNil(t, closed)
	require.NoError(t, engine.StartRound(consensus.RoundID{
		Seq:        closed.Sequence() + 1,
		ParentHash: consensus.LedgerID(closed.Hash()),
	}, true))

	runTick := func() {
		done := make(chan struct{})
		go func() {
			engine.TimerEntry()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(progressTimeout):
			t.Fatal("consensus timer blocked before the deferred acceptance started")
		}
	}
	runTick()
	runTick()
	clock.Advance(2 * time.Millisecond)
	runTick()

	select {
	case <-blocked.entered:
	case <-time.After(progressTimeout):
		t.Fatal("production acceptance did not enter the blocked build")
	}

	// A heartbeat arriving during the real BuildLedger call must park behind
	// the in-flight acceptance rather than wait on the ledger service.
	tickDone := make(chan struct{})
	go func() {
		engine.TimerEntry()
		close(tickDone)
	}()
	select {
	case <-tickDone:
	case <-time.After(progressTimeout):
		t.Fatal("consensus timer waited for the blocked production ledger build")
	}

	blocked.releaseBuild()
	select {
	case <-blocked.completed:
	case <-time.After(progressTimeout):
		t.Fatal("production ledger acceptance did not complete")
	}
	select {
	case <-emitted:
	case <-time.After(progressTimeout):
		t.Fatal("production ledger acceptance did not emit a validation")
	}

	validations := broadcastValidations(net)
	require.Len(t, validations, 1)
	require.True(t, validations[0].Full)
	require.Equal(t, closed.Sequence()+1, validations[0].LedgerSeq)
	accepted := base.ledgerService.GetClosedLedger()
	require.NotNil(t, accepted)
	require.Equal(t, consensus.LedgerID(accepted.Hash()), validations[0].LedgerID)
}

type validationEvents chan *consensus.ValidationReceivedEvent

func (events validationEvents) OnEvent(event consensus.Event) {
	if validation, ok := event.(*consensus.ValidationReceivedEvent); ok {
		events <- validation
	}
}

func TestOwnValidationReachesSubscribersOnceWhenEchoedByPeer(t *testing.T) {
	for _, test := range []struct {
		name         string
		broadcastErr error
	}{
		{name: "every peer reached"},
		{name: "slow peer", broadcastErr: &peermanagement.FanoutError{
			Attempted: 2, Failed: 1, Err: peermanagement.ErrSendBufferFull,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, svc := newTestAdaptorWithService(t)
			net := &fakeNetwork{broadcastValidation: func(*consensus.Validation) error { return test.broadcastErr }}
			a.sender = net
			a.SetOperatingMode(consensus.OpModeFull)
			a.closeOffsetNs.Store(int64(2 * time.Minute))

			clock := jtx.NewManualClock()
			config := rcl.DefaultConfig()
			config.ManualTick = true
			config.Clock = clock.Now
			engine := rcl.NewEngine(a, config)
			events := make(validationEvents, 8)
			engine.Subscribe(events)
			router := newRouterFixture(t, withService(svc), withAdaptor(a), withEngine(engine)).router
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { _ = engine.Stop() })

			closed := svc.GetClosedLedger()
			require.NoError(t, engine.StartRound(consensus.RoundID{
				Seq: closed.Sequence() + 1, ParentHash: consensus.LedgerID(closed.Hash()),
			}, true))
			for range 2 {
				clock.Advance(time.Minute)
				engine.TimerEntry()
			}

			var own *consensus.Validation
			select {
			case event := <-events:
				own = event.Validation
				require.True(t, event.Trusted)
			case <-time.After(progressTimeout):
				t.Fatal("own validation was not published")
			}
			sent := broadcastValidations(net)
			require.Len(t, sent, 1)
			require.Same(t, sent[0], own)

			echo, err := validationToMessageChecked(own)
			require.NoError(t, err)
			router.handleMessage(&peermanagement.InboundMessage{
				PeerID: 7, Type: message.TypeValidation, Payload: encodePayload(t, echo),
			})
			require.NoError(t, engine.Stop())
			require.Empty(t, events)
			require.Empty(t, net.calls("RelayValidation"))
		})
	}
}

func TestAcceptedLedgerFeeMetricsUseItsOwnRoundTime(t *testing.T) {
	const txsPerLedger = 10
	queue := txq.DefaultConfig()
	queue.Standalone = true
	queue.MinimumTxnInLedgerStandalone = 5
	queue.TargetTxnInLedger = 5
	base, svc := newTestAdaptorWithService(t, func(cfg *service.Config) { cfg.TxQ = &queue })
	base.sender = &fakeNetwork{}
	base.SetOperatingMode(consensus.OpModeFull)

	config := rcl.DefaultConfig()
	config.ManualTick = true
	clock := jtx.NewManualClock()
	clock.Set(time.Now())
	config.Clock = clock.Now
	config.Timing.LedgerMinClose = 0
	config.Timing.LedgerIdleInterval = 0
	config.Timing.LedgerMinConsensus = 0
	config.Timing.LedgerMaxConsensus = time.Millisecond
	engine := rcl.NewEngine(base, config)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	parent := svc.GetClosedLedger()
	require.NoError(t, engine.StartRound(consensus.RoundID{
		Seq:        parent.Sequence() + 1,
		ParentHash: consensus.LedgerID(parent.Hash()),
	}, true))

	env := jtx.NewTestEnv(t)
	destination := jtx.NewAccount("round-time-destination")
	sequence := uint32(1)
	for _, round := range []struct {
		name            string
		duration        time.Duration
		wantTxPerLedger uint64
	}{
		{name: "fast", duration: 2 * time.Second, wantTxPerLedger: 12},
		{name: "slow", duration: 10 * time.Second, wantTxPerLedger: 5},
	} {
		for range txsPerLedger {
			blob := routerSignedPaymentWithFee(t, env, jtx.MasterAccount(), destination, 1_000_000, sequence)
			result, err := svc.SubmitOpenLedgerTx(blob, false)
			require.NoError(t, err)
			require.Equal(t, openledger.ResultSuccess, result)
			sequence++
		}
		require.Eventually(t, func() bool {
			engine.TimerEntry()
			return engine.Phase() == consensus.PhaseEstablish
		}, progressTimeout, time.Millisecond)
		wantSeq := svc.GetClosedLedgerIndex() + 1
		clock.Advance(round.duration)
		engine.TimerEntry()
		require.Eventually(t, func() bool {
			return svc.GetClosedLedgerIndex() == wantSeq && engine.BuildingLedgerSeq() == 0
		}, progressTimeout, time.Millisecond)

		require.Equal(t, uint32(txsPerLedger), svc.GetClosedLedger().TxCount())
		require.Equal(t, round.wantTxPerLedger, svc.TxQMetrics().TxPerLedger, "expected ledger size after the %s round", round.name)
	}
}

func TestProductionAdaptorRejectsStaleBuildAndRecoversHeldCanonicalLedger(t *testing.T) {
	base, svc := newTestAdaptorWithService(t)
	var requests atomic.Int32
	base.events.ledgerRequested = func(consensus.LedgerID) error {
		requests.Add(1)
		return nil
	}
	t.Cleanup(svc.Stop)
	secondIdentity, err := NewValidatorIdentity("sn3nxiW7v8KXzPzAqzyHXbSSKNuN9")
	require.NoError(t, err)
	base.SetTrustedValidators(
		[]consensus.NodeID{base.identity.NodeID, secondIdentity.NodeID},
		[][33]byte{base.identity.MasterKey, secondIdentity.MasterKey},
	)
	net := &fakeNetwork{}
	base.sender = net
	base.SetOperatingMode(consensus.OpModeFull)

	parent := base.ledgerService.GetClosedLedger()
	require.NotNil(t, parent)
	canonical, err := ledger.NewOpen(parent, parent.CloseTime().Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, canonical.AddTransaction([32]byte{0xc1}, make([]byte, 12)))
	require.NoError(t, canonical.Close(canonical.CloseTime(), 0))
	stateMap, err := canonical.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := canonical.TxMapSnapshot()
	require.NoError(t, err)
	header := canonical.Header()
	require.NoError(t, svc.StoreLedgerWithState(t.Context(), &header, stateMap, txMap))
	_, held := base.ledgerService.GetCachedLedgerByHash(canonical.Hash())
	require.True(t, held, "canonical recovery ledger was not held locally")
	require.Equal(t, parent.Hash(), base.ledgerService.GetClosedLedger().Hash())

	blocked := &blockedBuildAdaptor{
		Adaptor:   base,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
		completed: make(chan struct{}),
	}
	config := rcl.DefaultConfig()
	config.ManualTick = true
	clock := jtx.NewManualClock()
	clock.Set(time.Now())
	config.Clock = clock.Now
	config.Timing.LedgerMinClose = 0
	config.Timing.LedgerIdleInterval = 0
	config.Timing.LedgerMinConsensus = 0
	config.Timing.LedgerMaxConsensus = time.Millisecond
	config.Timing.LedgerAbandonConsensus = time.Second
	engine := rcl.NewEngine(blocked, config)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() {
		blocked.releaseBuild()
		select {
		case <-blocked.completed:
		case <-time.After(progressTimeout):
			t.Error("production stale-build acceptance did not complete during cleanup")
		}
		require.NoError(t, engine.Stop())
	})
	require.NoError(t, engine.StartRound(consensus.RoundID{
		Seq:        parent.Sequence() + 1,
		ParentHash: consensus.LedgerID(parent.Hash()),
	}, true))

	driveToAcceptance := func() {
		for range 3 {
			engine.TimerEntry()
		}
		clock.Advance(2 * time.Millisecond)
		engine.TimerEntry()
	}
	driveToAcceptance()
	select {
	case <-blocked.entered:
	case <-time.After(progressTimeout):
		t.Fatal("production acceptance did not enter the blocked build")
	}
	svc.PromoteStoredValidatedLedgerAt(canonical.Sequence(), canonical.Hash(), canonical.CloseTime())
	require.Equal(t, canonical.Hash(), base.ledgerService.GetValidatedLedger().Hash())

	// A recovery request made while the production build is still running must
	// remain busy until the acceptance job has reconciled its result.
	result, err := engine.TrySwitchToLedger(consensus.LedgerID(canonical.Hash()))
	require.NoError(t, err)
	require.Equal(t, consensus.LedgerSwitchBusy, result)

	validationTime := base.Now()
	for _, identity := range []*ValidatorIdentity{base.identity, secondIdentity} {
		validation := &consensus.Validation{
			LedgerID:  consensus.LedgerID(canonical.Hash()),
			LedgerSeq: canonical.Sequence(),
			SignTime:  validationTime,
			SeenTime:  validationTime,
			Full:      true,
		}
		require.NoError(t, identity.SignValidation(validation))
		require.NoError(t, engine.OnValidation(validation, 0))
	}

	blocked.releaseBuild()
	select {
	case <-blocked.completed:
	case <-time.After(progressTimeout):
		t.Fatal("stale production acceptance did not complete")
	}
	require.Eventually(t, func() bool {
		return engine.BuildingLedgerSeq() == 0
	}, progressTimeout, time.Millisecond, "engine acceptance did not reconcile the completed build")
	require.Empty(t, broadcastValidations(net), "stale build must not emit a validation")

	// The canonical candidate is already held locally. The normal recovery path
	// should adopt it without requesting full state.
	require.Eventually(t, func() bool {
		closed := base.ledgerService.GetClosedLedger()
		return closed != nil && closed.Hash() == canonical.Hash()
	}, progressTimeout, time.Millisecond)
	require.Equal(t, canonical.Hash(), base.ledgerService.GetClosedLedger().Hash())
	require.Zero(t, requests.Load(), "held canonical ledger must not trigger acquisition")
	require.False(t, base.ledgerService.ReplayBlocked())
}
