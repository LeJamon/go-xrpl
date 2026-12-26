package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrie"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/stretchr/testify/require"
)

type heldLedgers map[consensus.LedgerID]ledgertrie.Ledger

func (h heldLedgers) LedgerByID(id consensus.LedgerID) (ledgertrie.Ledger, bool) {
	ledger, ok := h[id]
	return ledger, ok
}

func TestOnConsensusReached_PreferredLedgerKnownOnlyAsAncestor(t *testing.T) {
	for _, tt := range []struct {
		name string
		ours string
		want consensus.OperatingMode
	}{
		{"child of our ledger", "aaaa", consensus.OpModeFull},
		{"child of another ledger", "aaax", consensus.OpModeConnected},
	} {
		t.Run(tt.name, func(t *testing.T) {
			builder := ledgertrietest.NewTestLedgerBuilder()
			ours, preferred := builder.Build(tt.ours), builder.Build("aaaab")
			tips := []*ledgertrietest.TestLedger{
				builder.Build("aaaabc"), builder.Build("aaaabc"), builder.Build("aaaad"), builder.Build("aaaae"),
			}
			nodes := []consensus.NodeID{{2}, {3}, {4}, {5}}
			held := heldLedgers{}
			for _, tip := range tips {
				held[tip.ID()] = tip
			}
			a := New(Config{LedgerService: newTestService(t), Validators: nodes})
			a.SetOperatingMode(consensus.OpModeConnected)
			config := rcl.DefaultConfig()
			config.ManualTick = true
			engine := rcl.NewEngine(a, config)
			engine.SetLedgerAncestryProvider(held)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			tracker := a.validationHistorian.(*rcl.ValidationTracker)
			for i, tip := range tips {
				require.True(t, tracker.Add(&consensus.Validation{
					NodeID: nodes[i], LedgerID: tip.ID(), LedgerSeq: tip.Seq(), Full: true, SignTime: a.Now(), SeenTime: a.Now(),
				}))
			}
			pref, ok := tracker.GetPreferred(0)
			require.True(t, ok)
			require.Equal(t, preferred.ID(), pref.ID)

			current := stubLedger{id: ours.ID(), seq: ours.Seq(), closeTime: a.Now()}
			a.OnConsensusReached(current, nil, 0)
			require.Equal(t, tt.want, a.GetOperatingMode())

			tracker.SetTrustedAndQuorum(nil, 1)
			_, ok = tracker.GetPreferred(0)
			require.False(t, ok)
			id, _ := a.resolvePreferredVsCurrent(pref, current)
			require.Equal(t, tt.want == consensus.OpModeFull, id == ours.ID())
		})
	}
}
