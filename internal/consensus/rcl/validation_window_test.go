package rcl

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func TestFreshValidationAfterLedgerClose(t *testing.T) {
	for _, closed := range []bool{false, true} {
		for _, full := range []bool{false, true} {
			for _, seq := range []uint32{271, 272, 273} {
				for _, minimum := range []uint32{0, 259, 400} {
					name := fmt.Sprintf("closed=%t/full=%t/seq=%d/min=%d", closed, full, seq, minimum)
					t.Run(name, func(t *testing.T) {
						testFreshValidationAfterLedgerClose(t, closed, full, seq, minimum)
					})
				}
			}
		}
	}
}

func testFreshValidationAfterLedgerClose(t *testing.T, closed, full bool, seq, minimum uint32) {
	start := time.Unix(1_750_000_000, 0).UTC()
	node := consensus.NodeID{5}
	a := newMockAdaptor()
	a.now, a.validator = start, false
	a.setTrusted([]consensus.NodeID{node, {6}, {7}})

	// A and F share a parent at 259. The engine holds A400.
	headers := make(map[[32]byte]LedgerHeader)
	appendLedger := func(seq uint32, branch byte, parent consensus.LedgerID) consensus.LedgerID {
		id := consensus.LedgerID{branch, byte(seq >> 8), byte(seq)}
		headers[id] = &fakeHeader{hash: id, seq: seq, parent: parent}
		a.ledgers[id] = &mockLedger{id: id, seq: seq, parentID: parent, closeTime: start.Add(-50 * time.Second)}
		return id
	}
	initial := uint32(400)
	if closed {
		initial = 399
		a.now = start.Add(-27 * time.Second)
	}
	var mainID, shared consensus.LedgerID
	for n := uint32(1); n <= initial; n++ {
		mainID = appendLedger(n, 'A', mainID)
		if n == 259 {
			shared = mainID
		}
	}
	a.lastLCL = a.ledgers[mainID]
	forkID := shared
	for n := uint32(260); n <= seq; n++ {
		forkID = appendLedger(n, 'F', forkID)
	}
	nextID := appendLedger(seq+1, 'F', forkID)

	cfg := DefaultConfig()
	cfg.ManualTick, cfg.Clock = true, a.Now
	e := NewEngine(a, cfg)
	e.SetLedgerAncestryProvider(newTestProvider(headers))
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, e.StartRound(consensus.RoundID{Seq: a.lastLCL.Seq() + 1, ParentHash: a.lastLCL.ID()}, false))
	if closed {
		a.now = start.Add(-20 * time.Second)
		e.TimerEntry()
		require.Equal(t, consensus.PhaseEstablish, e.Phase())
		a.now = start.Add(-4 * time.Second)
		e.TimerEntry()
		a.now = start
	}
	require.Equal(t, uint32(400), e.prevLedger.Seq())
	require.Equal(t, e.prevLedger.ID(), a.lastLCL.ID())
	switch minimum {
	case 259:
		a.validatedLedgerHashOverride = shared
	case 400:
		a.validatedLedgerHashOverride = e.prevLedger.ID()
	}
	require.Equal(t, minimum, e.validatedSeqLocked())

	tracker := e.validationTracker
	observe := func(id consensus.LedgerID, height uint32, status consensus.ValidationStatus) {
		t.Helper()
		d, err := e.ProcessVerifiedValidation(&consensus.Validation{
			LedgerID: id, LedgerSeq: height, NodeID: node, Full: full,
			SignTime: a.now, SeenTime: a.now,
		}, consensus.ValidationOrigin{})
		require.NoError(t, err)
		require.True(t, d.Tracked && d.Trusted)
		require.Equal(t, status, d.Status)
		require.Equal(t, []consensus.NodeID{node}, tracker.currentNodeIDs())
		preferred, ok := tracker.GetPreferred(0)
		require.True(t, ok)
		require.Equal(t, id, preferred.ID)
		want := id
		if height < minimum {
			want = e.prevLedger.ID()
		}
		require.Equal(t, want, e.getNetworkLedger())
	}

	observe(forkID, seq, consensus.ValidationCurrent)
	observe(forkID, seq, consensus.ValidationBadSeq)
	a.now = a.now.Add(time.Second)
	observe(nextID, seq+1, consensus.ValidationCurrent)
	require.Empty(t, a.fullyValidatedCalls)
	tracker.ExpireOld(400)
	require.Contains(t, tracker.validations, forkID)
	require.Contains(t, tracker.validations, nextID)
	wantCount := 0
	if full {
		wantCount = 1
	}
	require.Equal(t, wantCount, tracker.proposersValidated(forkID))
	require.Equal(t, wantCount, tracker.proposersValidated(nextID))
	a.now = a.now.Add(validationSetExpires)
	tracker.ExpireOld(400)
	require.Empty(t, tracker.validations)
}
