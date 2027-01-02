package rcl

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/stretchr/testify/require"
)

func TestValidationNetworkSecond(t *testing.T) {
	base := time.Unix(1_750_000_000, 0).UTC()
	node := consensus.NodeID{2}
	builder := ledgertrietest.NewTestLedgerBuilder()
	held, other := builder.Build("aaa"), builder.Build("aab")
	for _, ms := range []int{0, 1, 125, 500, 999} {
		for _, offset := range []int{-181, -180, -179, 299, 300, 301} {
			for _, full := range []bool{false, true} {
				t.Run(fmt.Sprintf("ms=%d/sign=%d/full=%t", ms, offset, full), func(t *testing.T) {
					a := newMockAdaptor()
					a.now = base.Add(time.Duration(ms) * time.Millisecond)
					a.validator = false
					a.setTrusted([]consensus.NodeID{node, {3}, {4}})
					provider := newMapAncestryProvider()
					for _, tip := range []*ledgertrietest.TestLedger{held, other} {
						provider.add(tip)
						a.ledgers[tip.ID()] = &mockLedger{id: tip.ID(), seq: tip.Seq(), parentID: tip.Ancestor(tip.Seq() - 1), closeTime: base.Add(-20 * time.Second)}
					}
					a.lastLCL = a.ledgers[held.ID()]
					cfg := DefaultConfig()
					cfg.ManualTick = true
					cfg.Clock = a.Now
					e := NewEngine(a, cfg)
					e.SetLedgerAncestryProvider(provider)
					require.NoError(t, e.Start(t.Context()))
					t.Cleanup(func() { require.NoError(t, e.Stop()) })
					require.NoError(t, e.StartRound(consensus.RoundID{Seq: held.Seq() + 1, ParentHash: held.ID()}, false))

					v := &consensus.Validation{
						NodeID: node, LedgerID: other.ID(), LedgerSeq: other.Seq(), Full: full,
						SignTime: base.Add(time.Duration(offset) * time.Second), SeenTime: a.now,
					}
					got, err := e.ProcessVerifiedValidation(v, consensus.ValidationOrigin{PeerID: 2})
					require.NoError(t, err)
					want := held.ID()
					history := 0
					if offset == -179 || offset == 299 {
						require.Equal(t, consensus.ValidationCurrent, got.Status)
						require.Equal(t, []consensus.NodeID{node}, e.validationTracker.currentNodeIDs())
						want = other.ID()
						if full {
							history = 1
						}
					} else {
						require.Equal(t, consensus.ValidationStale, got.Status)
						require.Empty(t, e.validationTracker.currentNodeIDs())
					}
					require.Equal(t, history, e.validationTracker.proposersValidated(other.ID()))
					require.Equal(t, want, e.getNetworkLedger())
					e.TimerEntry()
					require.Equal(t, want, consensus.LedgerID(e.state.Round.ParentHash))
				})
			}
		}
	}
}

func TestIsCurrentReceiptSecond(t *testing.T) {
	base := time.Unix(1_750_000_000, 0).UTC()
	now := base.Add(999 * time.Millisecond)
	require.False(t, IsCurrent(now, base, base.Add(180*time.Second)))
	require.True(t, IsCurrent(now, base, base.Add(180*time.Second-time.Nanosecond)))
	require.True(t, IsCurrent(now, base, time.Time{}))
}
