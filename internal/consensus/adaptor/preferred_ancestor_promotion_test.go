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

type skipListLedger struct {
	stubLedger
	hashes map[uint32]consensus.LedgerID
}

func (l skipListLedger) HashOfSeq(seq uint32) (consensus.LedgerID, bool, error) {
	id, ok := l.hashes[seq]
	return id, ok, nil
}

func TestOnConsensusReached_PreferredAncestorReadFromSkipList(t *testing.T) {
	builder := ledgertrietest.NewTestLedgerBuilder()
	ours, preferred := builder.Build("aaaaaa"), builder.Build("aaaa")
	for _, tt := range []struct {
		name     string
		ancestor consensus.LedgerID
		want     consensus.OperatingMode
	}{
		{"our ancestor", preferred.ID(), consensus.OpModeFull},
		{"another chain", builder.Build("aaab").ID(), consensus.OpModeConnected},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := consensus.NodeID{2}
			a := New(Config{LedgerService: newTestService(t), Validators: []consensus.NodeID{node}})
			a.SetOperatingMode(consensus.OpModeConnected)
			config := rcl.DefaultConfig()
			config.ManualTick = true
			engine := rcl.NewEngine(a, config)
			engine.SetLedgerAncestryProvider(heldLedgers{preferred.ID(): preferred})
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			require.True(t, a.validationHistorian.(*rcl.ValidationTracker).Add(&consensus.Validation{
				NodeID: node, LedgerID: preferred.ID(), LedgerSeq: preferred.Seq(), Full: true, SignTime: a.Now(), SeenTime: a.Now(),
			}))

			a.OnConsensusReached(skipListLedger{
				stubLedger: stubLedger{id: ours.ID(), seq: ours.Seq(), parentID: builder.Build("aaaaa").ID(), closeTime: a.Now()},
				hashes:     map[uint32]consensus.LedgerID{preferred.Seq(): tt.ancestor},
			}, nil, 0)

			require.Equal(t, tt.want, a.GetOperatingMode())
		})
	}
}
