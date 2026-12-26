package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/stretchr/testify/require"
)

func TestEngine_UnchangedTrustRefreshStaysOnHeldBranch(t *testing.T) {
	for _, tt := range []struct {
		name    string
		refresh func(*Engine, *mockAdaptor)
	}{
		{"accepted ledger", func(e *Engine, _ *mockAdaptor) {
			e.mu.Lock()
			e.setPhase(consensus.PhaseEstablish)
			e.acceptLedger(consensus.ResultSuccess)
			pending := e.takePendingPostUnlockLocked()
			e.mu.Unlock()
			runPostUnlock(pending)
		}},
		{"validation config notification", func(_ *Engine, a *mockAdaptor) { a.onValidationConfigChanged() }},
		{"trust notification", func(_ *Engine, a *mockAdaptor) { a.notifyTrustChanged() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := ledgertrietest.NewTestLedgerBuilder()
			held, missing := b.Build("abc"), b.Build("abcde")
			provider := newMapAncestryProvider()
			provider.add(held)

			nodes := []consensus.NodeID{{2}, {3}, {4}, {5}}
			adaptor := newMockAdaptor()
			adaptor.validator = false
			adaptor.setTrusted(nodes)
			adaptor.quorum = 4
			parent := &mockLedger{id: held.ID(), seq: held.Seq(), closeTime: adaptor.now}
			require.NoError(t, adaptor.StoreLedger(parent))

			config := DefaultConfig()
			config.ManualTick = true
			engine := NewEngine(adaptor, config)
			engine.SetLedgerAncestryProvider(provider)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { engine.Stop() })
			require.NoError(t, engine.StartRound(consensus.RoundID{Seq: held.Seq() + 1, ParentHash: held.ID()}, false))
			require.NoError(t, engine.OnProposal(&consensus.Proposal{
				Round:          consensus.RoundID{Seq: held.Seq() + 1, ParentHash: held.ID()},
				NodeID:         nodes[0],
				PreviousLedger: held.ID(),
				CloseTime:      adaptor.now,
				Timestamp:      adaptor.now,
			}, 1))
			for _, node := range nodes[:3] {
				require.NoError(t, engine.OnValidation(makeTrustedValidation(node, held.ID(), held.Seq(), adaptor.now), 1))
				require.NoError(t, engine.OnValidation(makeTrustedValidation(node, missing.ID(), missing.Seq(), adaptor.now.Add(time.Second)), 1))
			}

			tt.refresh(engine, adaptor)
			engine.TimerEntry()

			require.Equal(t, consensus.ModeObserving, engine.Mode())
			require.Equal(t, consensus.OpModeFull, adaptor.GetOperatingMode())
			require.Empty(t, adaptor.ledgersRequested)
		})
	}
}
