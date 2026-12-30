package rcl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func TestPendingValidationReplacement(t *testing.T) {
	for _, held := range []uint32{99, 100} {
		for _, available := range []uint32{100, 101, 102} {
			for _, poll := range []bool{false, true} {
				for _, full := range []bool{false, true} {
					name := fmt.Sprintf("held=%d/available=%d/poll=%t/full=%t", held, available, poll, full)
					t.Run(name, func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							testPendingValidationReplacement(t, held, available, poll, full)
						})
					})
				}
			}
		}
	}
}

func testPendingValidationReplacement(t *testing.T, held, available uint32, poll, full bool) {
	_, headers := buildChain(102, 'a')
	id := func(seq uint32) consensus.LedgerID { return consensus.LedgerID{byte(seq), 'a'} }
	ready := uint32(100)
	provider := newBackgroundAncestryProvider(func(_ context.Context, hash [32]byte) (LedgerHeader, error) {
		if h := headers[hash]; h != nil && h.Sequence() <= ready {
			return h, nil
		}
		return nil, errors.New("unavailable")
	})
	a := newMockAdaptor()
	a.validator = false
	node := consensus.NodeID{2}
	a.setTrusted([]consensus.NodeID{node, {3}, {4}})
	for seq := uint32(99); seq <= 102; seq++ {
		a.ledgers[id(seq)] = &mockLedger{id: id(seq), seq: seq, parentID: id(seq - 1), closeTime: a.now.Add(-20 * time.Second)}
	}
	a.lastLCL = a.ledgers[id(held)]
	cfg := DefaultConfig()
	cfg.ManualTick = true
	cfg.Clock = a.Now
	e := NewEngine(a, cfg)
	e.SetLedgerAncestryProvider(provider)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: held + 1, ParentHash: id(held)}, false))

	load := func(seq uint32) {
		t.Helper()
		synctest.Wait()
		ready = seq
		provider.LedgerByID(id(seq))
		synctest.Wait()
		_, ok := provider.LedgerByID(id(seq))
		require.True(t, ok)
	}
	vote := func(seq uint32) {
		t.Helper()
		a.now = a.now.Add(time.Second)
		result, err := e.ProcessVerifiedValidation(&consensus.Validation{
			NodeID: node, LedgerID: id(seq), LedgerSeq: seq, Full: full,
			SignTime: a.now, SeenTime: a.now,
		}, consensus.ValidationOrigin{PeerID: 2})
		require.NoError(t, err)
		require.Equal(t, consensus.ValidationCurrent, result.Status)
		require.Equal(t, []consensus.NodeID{node}, e.validationTracker.currentNodeIDs())
		require.Equal(t, full, e.validationTracker.proposersValidated(id(seq)) == 1)
	}
	load(100)
	vote(100)
	require.Equal(t, id(held), e.getNetworkLedger())
	vote(101)
	require.Equal(t, id(held), e.getNetworkLedger())
	load(available)
	if poll {
		e.getNetworkLedger()
	}
	vote(102)
	want := held
	if available == 102 || (poll && available > held+1) {
		want = available
	}
	require.Equal(t, id(want), e.getNetworkLedger())
	e.TimerEntry()
	require.Equal(t, id(want), consensus.LedgerID(e.state.Round.ParentHash))

	load(102)
	preferred, ok := e.validationPreferredForLedgerLocked(a.ledgers[id(held)])
	require.True(t, ok)
	require.Equal(t, id(102), preferred)
}

func TestRejectedValidationKeepsPendingSupport(t *testing.T) {
	now := time.Now()
	_, headers := buildChain(3, 'a')
	next := consensus.LedgerID{2, 'a'}
	h := headers[next]
	delete(headers, next)
	node := consensus.NodeID{1}
	vt := NewValidationTracker(2)
	vt.SetNow(func() time.Time { return now })
	vt.setTrusted([]consensus.NodeID{node})
	vt.setLedgerAncestryProvider(newTestProvider(headers))
	first := consensus.LedgerID{1, 'a'}
	require.True(t, vt.Add(makeTrustedValidation(node, first, 1, now)))
	v := makeTrustedValidation(node, next, 2, now)
	require.True(t, vt.Add(v))
	headers[next] = h
	require.Equal(t, valStatusBadSeq, vt.addStatus(v))
	require.Equal(t, first, vt.trieTips[node].ID())
	require.Contains(t, vt.acquiring[acquiringKey{seq: 2, id: next}], node)
	tip, ok := vt.GetPreferred(0)
	require.True(t, ok)
	require.Equal(t, next, tip.ID)
}
