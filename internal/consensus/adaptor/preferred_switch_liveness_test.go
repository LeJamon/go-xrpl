package adaptor

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

type pausedSwitchAdaptor struct {
	*Adaptor
	preparing chan struct{}
	resume    chan struct{}
}

func (a *pausedSwitchAdaptor) PreparePreferredLedger(ctx context.Context, l consensus.Ledger) (consensus.PreferredLedgerPreparation, error) {
	prepared, err := a.Adaptor.PreparePreferredLedger(ctx, l)
	if err != nil {
		return nil, err
	}
	select {
	case a.preparing <- struct{}{}:
	default:
	}
	return pausedSwitch{prepared, a.resume}, nil
}

type pausedSwitch struct {
	consensus.PreferredLedgerPreparation
	resume chan struct{}
}

func (p pausedSwitch) Wait(ctx context.Context) error {
	<-p.resume
	return p.PreferredLedgerPreparation.Wait(ctx)
}

type pausedSwitchFixture struct {
	svc     *service.Service
	adaptor *pausedSwitchAdaptor
	engine  *rcl.Engine
	resume  func()
}

func newPausedSwitchFixture(t *testing.T) *pausedSwitchFixture {
	t.Helper()
	svc := newTestService(t, nonStandaloneServiceConfig)
	parent := storeClosedLedger(t, svc, svc.GetClosedLedger(), time.Now().Add(-time.Hour))
	require.NoError(t, svc.SwitchToPreferredLedger(parent))
	a := &pausedSwitchAdaptor{New(Config{LedgerService: svc}), make(chan struct{}, 1), make(chan struct{})}
	a.SetOperatingMode(consensus.OpModeConnected)
	cfg := rcl.DefaultConfig()
	cfg.ManualTick = true
	engine := rcl.NewEngine(a, cfg)
	require.NoError(t, engine.Start(t.Context()))
	f := &pausedSwitchFixture{svc, a, engine, sync.OnceFunc(func() { close(a.resume) })}
	t.Cleanup(func() {
		f.resume()
		svc.Stop()
		_ = engine.Stop()
	})
	require.NoError(t, engine.StartRound(consensus.RoundID{Seq: parent.Sequence() + 1, ParentHash: parent.Hash()}, false))
	return f
}

func storeClosedLedger(t *testing.T, svc *service.Service, l *ledger.Ledger, closeTime time.Time) *ledger.Ledger {
	t.Helper()
	state, err := l.StateMapSnapshot()
	require.NoError(t, err)
	txs, err := l.TxMapSnapshot()
	require.NoError(t, err)
	h := l.Header()
	h.CloseTime = closeTime
	h.Validated = false
	h.Hash = header.CalculateHash(h)
	require.NoError(t, svc.StoreLedgerWithState(t.Context(), &h, state, txs))
	stored, err := svc.GetLedgerByHash(h.Hash)
	require.NoError(t, err)
	return stored
}

func (f *pausedSwitchFixture) reportPeers(hash [32]byte) {
	for peer := uint64(1); peer <= 3; peer++ {
		f.adaptor.UpdatePeerLCL(peer, hash)
	}
}

func (f *pausedSwitchFixture) startSwitch(t *testing.T, target *ledger.Ledger) {
	t.Helper()
	f.reportPeers(target.Hash())
	result, err := f.engine.TrySwitchToLedger(target.Hash())
	require.NoError(t, err)
	require.Equal(t, consensus.LedgerSwitchBusy, result)
	select {
	case <-f.adaptor.preparing:
	case <-time.After(progressTimeout):
		t.Fatal("ledger switch preparation did not start")
	}
}

func (f *pausedSwitchFixture) tick(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.engine.TimerEntry()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat is blocked by the ledger switch preparation")
	}
}

func TestCloseKeepsHeldTransactionsDuringPreferredSwitch(t *testing.T) {
	f := newPausedSwitchFixture(t)
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	first, _ := signedPaymentFrame(t, env, 1)
	next, nextID := signedPaymentFrame(t, env, 2)
	outcome, err := f.svc.SubmitOpenLedgerTxDetailed(next, false)
	require.NoError(t, err)
	require.Equal(t, ter.TerPRE_SEQ, outcome.Result)

	peer := newTestService(t)
	outcome, err = peer.SubmitOpenLedgerTxDetailed(first, false)
	require.NoError(t, err)
	require.True(t, outcome.Applied)
	_, err = peer.AcceptLedger(t.Context())
	require.NoError(t, err)
	network := storeClosedLedger(t, f.svc, peer.GetClosedLedger(), time.Now().Add(-time.Hour))

	f.startSwitch(t, network)
	f.tick(t)
	require.Equal(t, consensus.PhaseEstablish, f.engine.Phase())
	applied, err := f.svc.OpenLedgerHasTx(nextID)
	require.NoError(t, err)
	require.False(t, applied)

	f.resume()
	require.Eventually(t, func() bool {
		return f.engine.Mode() == consensus.ModeSwitchedLedger && f.svc.GetClosedLedger().Hash() == network.Hash()
	}, progressTimeout, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		f.engine.TimerEntry()
		applied, err := f.svc.OpenLedgerHasTx(nextID)
		return err == nil && applied
	}, progressTimeout, 5*time.Millisecond)
}

func TestClosedLedgerChangeDuringPreferredSwitch(t *testing.T) {
	f := newPausedSwitchFixture(t)
	parent := f.svc.GetClosedLedger()
	_, child, _, _ := buildSuccessorAgainstParent(t, parent)
	_, grandchild, _, _ := buildSuccessorAgainstParent(t, child)
	network := storeClosedLedger(t, f.svc, child, time.Now())
	closed := storeClosedLedger(t, f.svc, grandchild, time.Now())
	require.NoError(t, f.svc.SwitchToPreferredLedger(closed))

	f.startSwitch(t, network)
	f.reportPeers(parent.Hash())
	f.tick(t)

	f.resume()
	require.Eventually(t, func() bool {
		return f.engine.Mode() == consensus.ModeSwitchedLedger &&
			f.engine.GetJSON(false)["ledger_seq"] == closed.Sequence()+1
	}, progressTimeout, 5*time.Millisecond)
	require.Equal(t, closed.Hash(), f.svc.GetClosedLedger().Hash())
}
