package rcl

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
	"github.com/stretchr/testify/require"
)

func TestValidationExpiryDuringLedgerBuild(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		for _, form := range []string{"none", "partial", "full"} {
			for _, elapsed := range []time.Duration{
				180*time.Second - time.Millisecond,
				180 * time.Second,
				180*time.Second + 100*time.Millisecond,
				181 * time.Second,
			} {
				t.Run(fmt.Sprintf("deferred=%t/%s/%s", deferred, form, elapsed), func(t *testing.T) {
					testValidationExpiryDuringLedgerBuild(t, deferred, form, elapsed)
				})
			}
		}
	}
}

func testValidationExpiryDuringLedgerBuild(t *testing.T, deferred bool, form string, elapsed time.Duration) {
	start := time.Unix(1_750_000_000, 0).UTC()
	a := newMockAdaptor()
	a.now, a.validator, a.quorum = start, false, 8
	for i := byte(2); i <= 10; i++ {
		a.trusted[consensus.NodeID{i}] = true
	}

	tip, chain := buildChain(99, 0)
	parent := &mockLedger{id: tip.hash, seq: 99, parentID: tip.parent, closeTime: start.Add(-30 * time.Second)}
	sibling := &mockLedger{id: consensus.LedgerID{100, 1}, seq: 100, parentID: parent.ID(), closeTime: start.Add(-20 * time.Second)}
	chain[sibling.ID()] = &fakeHeader{hash: sibling.ID(), seq: sibling.Seq(), parent: parent.ID()}
	a.validatedLedgerHashOverride = parent.ID()
	a.lastLCL = &resolutionLedger{mockLedger: parent, resolution: 10 * time.Second, closeAgree: true}
	a.ledgers = map[consensus.LedgerID]consensus.Ledger{parent.ID(): a.lastLCL, sibling.ID(): sibling}

	var adaptor consensus.Adaptor = a
	worker := &deferredAcceptAdaptor{mockAdaptor: a}
	if deferred {
		adaptor = worker
	}
	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(adaptor, cfg)
	e.SetLedgerAncestryProvider(newTestProvider(chain))
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	round := consensus.RoundID{Seq: 100, ParentHash: parent.ID()}
	require.NoError(t, e.StartRound(round, false))
	a.now = start.Add(177 * time.Second)
	e.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	for id := byte(2); id <= 5; id++ {
		require.NoError(t, e.OnProposal(&consensus.Proposal{
			Round: round, NodeID: consensus.NodeID{id}, PreviousLedger: parent.ID(),
			CloseTime: a.now, Timestamp: a.now, TxSet: e.ourTxSet.ID(),
		}, 0))
	}

	tracker := e.validationTracker
	observer := consensus.NodeID{10}
	a.buildLedgerHook = func() {
		a.now = start.Add(179_500 * time.Millisecond)
		if form != "none" {
			d, err := e.ProcessVerifiedValidation(&consensus.Validation{
				NodeID: observer, LedgerID: sibling.ID(), LedgerSeq: sibling.Seq(), Full: form == "full",
				SignTime: start, SeenTime: a.now, CloseTime: sibling.CloseTime(),
			}, consensus.ValidationOrigin{})
			require.NoError(t, err)
			require.Equal(t, consensus.ValidationCurrent, d.Status)
			require.True(t, d.Tracked && d.Trusted)
		}
		tracker.flushStale()
		a.now = start.Add(elapsed)
	}
	a.now = start.Add(179_400 * time.Millisecond)
	e.TimerEntry()
	if deferred {
		worker.completion(t)()
	}

	require.Equal(t, consensus.PhaseOpen, e.Phase())
	require.Equal(t, consensus.ModeObserving, e.Mode())
	require.Equal(t, consensus.LedgerID{100}, a.lastLCL.ID())
	require.Equal(t, start.Add(180*time.Second), a.lastLCL.CloseTime().UTC())
	require.Equal(t, uint32(99), e.validatedSeqLocked())
	require.Empty(t, a.fullyValidatedCalls)
	require.Empty(t, a.validationsBroadcast)

	wantParent := a.lastLCL.ID()
	live := form != "none" && elapsed < 180*time.Second
	if live {
		wantParent = sibling.ID()
	}
	require.Equal(t, consensus.RoundID{Seq: 101, ParentHash: wantParent}, e.state.Round)
	require.Equal(t, wantParent, e.prevLedger.ID())
	preferred, ok := e.validationPreferredForLedgerLocked(a.lastLCL)
	require.Equal(t, live, ok)
	if live {
		require.Equal(t, sibling.ID(), preferred)
		require.Equal(t, []consensus.NodeID{observer}, tracker.currentNodeIDs())
	} else {
		require.Empty(t, tracker.currentNodeIDs())
		require.Nil(t, tracker.latestValidation(observer))
	}
	history := 0
	if form == "full" {
		history = 1
	}
	require.Equal(t, history, tracker.proposersValidated(sibling.ID()))
	tracker.flushStale()
	require.Equal(t, wantParent, consensus.LedgerID(e.state.Round.ParentHash))
}

func TestPreferredValidationExpiresBeforeAcquisition(t *testing.T) {
	vt := NewValidationTracker(2)
	start := time.Unix(1_750_000_000, 0)
	now := start
	vt.SetNow(func() time.Time { return now })
	node := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{node})
	provider := newMapAncestryProvider()
	vt.setLedgerAncestryProvider(provider)
	b := ledgertrietest.NewTestLedgerBuilder()
	known, pending := b.Build("ab"), b.Build("abc")
	provider.add(known)
	for _, ledger := range []*ledgertrietest.TestLedger{known, pending} {
		require.True(t, vt.Add(&consensus.Validation{
			NodeID: node, LedgerID: ledger.ID(), LedgerSeq: ledger.Seq(), SignTime: now, SeenTime: now, Full: true,
		}))
		now = now.Add(time.Second)
	}
	provider.add(pending)
	now = start.Add(181 * time.Second)
	pref, ok := vt.GetPreferred(0)
	require.True(t, ok)
	require.Equal(t, known.ID(), pref.ID)
	require.Empty(t, vt.acquiring)
	require.Nil(t, vt.latestValidation(node))
	require.Equal(t, 1, vt.proposersValidated(pending.ID()))
}

func TestPreferredFromValidationsExpiresWithoutTrie(t *testing.T) {
	vt := NewValidationTracker(2)
	start := time.Unix(1_750_000_000, 0)
	now := start
	vt.SetNow(func() time.Time { return now })
	node := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{node})
	v := &consensus.Validation{NodeID: node, LedgerID: consensus.LedgerID{100}, LedgerSeq: 100, SignTime: start, Full: true}
	require.True(t, vt.Add(v))
	id, seq, ok := vt.PreferredFromValidations(99)
	require.True(t, ok)
	require.Equal(t, v.LedgerID, id)
	require.Equal(t, v.LedgerSeq, seq)
	now = start.Add(180 * time.Second)
	_, _, ok = vt.PreferredFromValidations(99)
	require.False(t, ok)
	require.Equal(t, 1, vt.proposersValidated(v.LedgerID))
}
