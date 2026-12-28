package adaptor

import (
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/stretchr/testify/require"
)

type nextRoundAdaptor struct {
	*issue2065EmptyPoolAdaptor
	broadcast chan struct{}

	mu       sync.Mutex
	proposed [][][]byte
}

func (a *nextRoundAdaptor) GetProposableTxs(parent consensus.Ledger) [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.proposed = append(a.proposed, a.Adaptor.GetProposableTxs(parent))
	return nil
}

func (a *nextRoundAdaptor) proposals() [][][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([][][]byte(nil), a.proposed...)
}

func (a *nextRoundAdaptor) BroadcastValidation(validation *consensus.Validation) error {
	err := a.Adaptor.BroadcastValidation(validation)
	select {
	case a.broadcast <- struct{}{}:
	default:
	}
	return err
}

func TestNextRoundProposesTransactionsCarriedOverTheClose(t *testing.T) {
	svc := newTestService(t)
	t.Cleanup(svc.Stop)
	identity, err := NewValidatorIdentity(testValidatorSeed)
	require.NoError(t, err)
	base := New(Config{
		LedgerService: svc,
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID, {0x02}},
	})
	base.SetOperatingMode(consensus.OpModeFull)
	account := jtx.MasterAccount()
	closed, family := issue2065SuccessorParent(t, svc.GetClosedLedger(), account.AccountID())
	require.NoError(t, svc.SwitchToPreferredLedger(closed))
	blob, _ := issue2065SignedPaymentBlob(t, jtx.NewTestEnv(t), account, jtx.NewAccount("next-round"), 1_000_000, 1)
	family.armed.Store(true)

	adaptor := &nextRoundAdaptor{
		issue2065EmptyPoolAdaptor: &issue2065EmptyPoolAdaptor{
			Adaptor:       base,
			successorBlob: blob,
			signed:        make(chan *consensus.Validation, 1),
		},
		broadcast: make(chan struct{}, 1),
	}
	clock := jtx.NewManualClock()
	clock.Set(time.Now())
	config := rcl.DefaultConfig()
	config.ManualTick = true
	config.Clock = clock.Now
	config.Timing.LedgerMinClose = 0
	config.Timing.LedgerIdleInterval = 0
	config.Timing.LedgerMinConsensus = 0
	config.Timing.LedgerMaxConsensus = time.Millisecond
	config.Timing.LedgerAbandonConsensus = time.Second
	engine := rcl.NewEngine(adaptor, config)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() {
		family.unblock()
		require.NoError(t, engine.Stop())
	})
	require.NoError(t, engine.StartRound(consensus.RoundID{
		Seq:        closed.Sequence() + 1,
		ParentHash: consensus.LedgerID(closed.Hash()),
	}, true))

	tick := func() {
		engine.TimerEntry()
		clock.Advance(2 * time.Millisecond)
	}
	for range 3 {
		tick()
	}
	for _, reached := range []<-chan struct{}{family.entered, adaptor.broadcast} {
		select {
		case <-reached:
		case <-time.After(progressTimeout):
			t.Fatal("the validation was not broadcast during the open ledger rebuild")
		}
	}
	tick()
	require.Len(t, adaptor.proposals(), 1, "the next round closed before its open ledger was rebuilt")
	require.Equal(t, consensus.PhaseAccepted, engine.Phase())

	family.unblock()
	require.Eventually(t, func() bool {
		tick()
		return len(adaptor.proposals()) > 1
	}, progressTimeout, time.Millisecond)
	require.Equal(t, [][]byte{blob}, adaptor.proposals()[1])
}
