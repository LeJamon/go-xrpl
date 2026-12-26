package rcl

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/stretchr/testify/require"
)

func TestEngine_PreferredLedgerKnownOnlyAsAncestor(t *testing.T) {
	for _, tt := range []struct {
		name string
		ours string
		want consensus.Mode
	}{
		{"child of our ledger", "aaaa", consensus.ModeProposing},
		{"child of another ledger", "aaax", consensus.ModeWrongLedger},
	} {
		t.Run(tt.name, func(t *testing.T) {
			builder := ledgertrietest.NewTestLedgerBuilder()
			ours, preferred := builder.Build(tt.ours), builder.Build("aaaab")
			tips := []*ledgertrietest.TestLedger{
				builder.Build("aaaabc"), builder.Build("aaaabc"), builder.Build("aaaad"), builder.Build("aaaae"),
			}
			provider := newMapAncestryProvider()
			for _, tip := range tips {
				provider.add(tip)
			}
			adaptor := newMockAdaptor()
			nodes := []consensus.NodeID{{2}, {3}, {4}, {5}}
			adaptor.setTrusted(nodes)
			adaptor.quorum = 4
			parent := &mockLedger{id: ours.ID(), seq: ours.Seq(), closeTime: adaptor.now}
			require.NoError(t, adaptor.StoreLedger(parent))

			config := DefaultConfig()
			config.ManualTick = true
			engine := NewEngine(adaptor, config)
			engine.SetLedgerAncestryProvider(provider)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			require.NoError(t, engine.StartRound(consensus.RoundID{Seq: ours.Seq() + 1, ParentHash: ours.ID()}, true))
			for i, tip := range tips {
				require.NoError(t, engine.OnValidation(makeTrustedValidation(nodes[i], tip.ID(), tip.Seq(), adaptor.now), 1))
			}
			pref, ok := engine.validationTracker.GetPreferred(0)
			require.True(t, ok)
			require.Equal(t, preferred.ID(), pref.ID)
			require.Equal(t, builder.Build("aaaa").ID(), pref.ParentID)

			engine.TimerEntry()

			require.Equal(t, tt.want, engine.Mode())
		})
	}
}
