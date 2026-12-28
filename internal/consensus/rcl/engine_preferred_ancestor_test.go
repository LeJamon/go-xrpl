package rcl

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/stretchr/testify/require"
)

func TestEngine_PreferredChildWhileAncestryLoads(t *testing.T) {
	base := newMockAdaptor()
	parent := base.lastLCL
	child := &mockLedger{id: consensus.LedgerID{2}, seq: parent.Seq() + 1, parentID: parent.ID()}
	node := consensus.NodeID{3}
	tracker := NewValidationTracker(1)
	tracker.SetNow(base.Now)
	tracker.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
	tracker.setLedgerAncestryProvider(newMapAncestryProvider())
	require.True(t, tracker.Add(makeTrustedValidation(node, child.ID(), child.Seq(), base.Now())))

	engine := NewEngine(base, DefaultConfig())
	engine.validationTracker = tracker
	engine.prevLedger = parent
	require.Equal(t, child.ID(), engine.getNetworkLedger())
	base.ledgers[child.ID()] = child
	require.Equal(t, parent.ID(), engine.getNetworkLedger())
}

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

func TestEngine_PreferredAncestorReadFromSkipList(t *testing.T) {
	preferred := consensus.LedgerID{0x98}
	for _, tt := range []struct {
		name  string
		ours  map[uint32]consensus.LedgerID
		stays bool
	}{
		{"our ancestor", map[uint32]consensus.LedgerID{98: preferred}, true},
		{"another chain", map[uint32]consensus.LedgerID{98: {0x97}}, false},
		{"unknown ancestor", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adaptor, engine := newManualEngine(t, consensus.NodeID{2})
			ours := &hashOfSeqTestLedger{mockLedger: chainLedger(100, 0x10, 0x99), hashes: tt.ours}
			adaptor.lastLCL = ours
			engine.prevLedger = ours
			require.NoError(t, engine.StartRound(consensus.RoundID{Seq: 101, ParentHash: ours.ID()}, true))
			require.NoError(t, engine.OnValidation(makeTrustedValidation(consensus.NodeID{2}, preferred, 98, adaptor.Now()), 1))

			engine.TimerEntry()

			require.Equal(t, ours.ID(), engine.prevLedger.ID())
			if tt.stays {
				require.Equal(t, consensus.ModeProposing, engine.Mode())
				require.Empty(t, adaptor.ledgersRequested)
			} else {
				require.Equal(t, consensus.ModeWrongLedger, engine.Mode())
				require.Equal(t, []consensus.LedgerID{preferred}, adaptor.ledgersRequested)
			}
		})
	}
}

func newManualEngine(t *testing.T, trusted ...consensus.NodeID) (*mockAdaptor, *Engine) {
	t.Helper()
	adaptor := newMockAdaptor()
	adaptor.setTrusted(trusted)
	adaptor.quorum = len(trusted)
	config := DefaultConfig()
	config.ManualTick = true
	engine := NewEngine(adaptor, config)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Stop()) })
	return adaptor, engine
}
