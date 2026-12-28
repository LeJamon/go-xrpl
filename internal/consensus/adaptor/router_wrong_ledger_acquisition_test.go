package adaptor

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdaptorRequestLedgerTracksExactConsensusTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	target := [32]byte{0xA1}
	targetSeq := svc.GetClosedLedgerIndex() + 1
	trackCatchupPeer(r, 7, targetSeq)

	require.NoError(t, a.RequestLedger(consensus.LedgerID(target)))
	il := r.catchupReplay.registry.Find(target)
	require.NotNil(t, il)
	assert.Equal(t, uint32(0), il.Seq())
	assert.Equal(t, inbound.ReasonConsensus, il.Reason())
	legacy := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, legacy, 1)
	require.Equal(t, uint64(7), legacy[0].peer)
	require.Equal(t, target, legacy[0].hash)
	require.Zero(t, legacy[0].seq)

	require.NoError(t, a.RequestLedger(consensus.LedgerID(target)))
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
	assert.Equal(t, 1, r.catchupReplay.catchupInFlight())

	r.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7,
		Type:   message.TypeLedgerData,
		Payload: encodePayload(t, &message.LedgerData{
			LedgerHash: target[:],
			LedgerSeq:  targetSeq,
			InfoType:   message.LedgerInfoBase,
			Nodes:      []message.LedgerNode{{NodeData: []byte{1, 2, 3}}},
		}),
	})
	require.Same(t, il, r.catchupReplay.registry.Find(target))
	assert.Zero(t, il.Seq(), "a malformed header cannot establish the target sequence")
}

func networkLedgerBase(t *testing.T, peerID peermanagement.PeerID, seq uint32, txHash ...[32]byte) (header.LedgerHeader, *peermanagement.InboundMessage) {
	t.Helper()
	rootHash, rootData, _ := buildSelfHealSourceState(t)
	h := header.LedgerHeader{
		CloseTimeResolution: 10,
		LedgerIndex:         seq,
		ParentHash:          [32]byte{0x91},
		AccountHash:         rootHash,
		CloseTime:           time.Unix(1_700_000_200, 0),
	}
	if len(txHash) != 0 {
		h.TxHash = txHash[0]
	}
	h.Hash = header.CalculateHash(h)
	return h, &peermanagement.InboundMessage{
		PeerID: peerID,
		Type:   message.TypeLedgerData,
		Payload: encodePayload(t, &message.LedgerData{
			LedgerHash: h.Hash[:],
			LedgerSeq:  seq,
			InfoType:   message.LedgerInfoBase,
			Nodes:      []message.LedgerNode{{NodeData: header.AddRaw(h, false)}, {NodeData: rootData}},
		}),
	}
}

func TestConsensusRequestIgnoresStatusSequence(t *testing.T) {
	const distance = 60
	for _, tc := range []struct {
		name      string
		validated []uint32
		known     bool
	}{
		{name: "status only"},
		{name: "status and validation", validated: []uint32{0}, known: true},
		{name: "conflicting validations", validated: []uint32{0, distance / 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, c := f.router, f.router.catchupReplay
			h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
			r.handleMessage(statusChangeMessage(t, 7, h.LedgerIndex+distance, h.Hash))
			for _, offset := range tc.validated {
				c.recordValidationSeqHash(h.LedgerIndex+offset, h.Hash)
			}
			require.Nil(t, c.registry.Find(h.Hash))
			var want uint32
			if tc.known {
				want = h.LedgerIndex
			}

			require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(h.Hash)))
			il := c.registry.Find(h.Hash)
			require.NotNil(t, il)
			assert.Equal(t, want, il.Seq())
			assert.Equal(t, []netCall{
				{method: "RequestLedgerBaseFromPeer", peer: 7, hash: h.Hash, seq: want},
			}, f.net.calls("RequestLedgerBaseFromPeer"))

			r.handleMessage(reply)
			assert.Equal(t, h.LedgerIndex, il.Seq())
			assert.True(t, il.Snapshot().HaveHeader)
		})
	}
}

func TestPeerTargetTakesSequenceFromHeader(t *testing.T) {
	for _, requested := range []bool{false, true} {
		t.Run(fmt.Sprintf("requested=%t", requested), func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, c := f.router, f.router.catchupReplay
			f.net.selectLedgerPeers = ledgerPeers(7)
			h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
			if requested {
				require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(h.Hash)))
			}

			announced := h.LedgerIndex + 60
			r.handleMessage(statusChangeMessageWithParent(t, 7, announced, h.Hash, h.ParentHash, true))
			c.armCatchupTowardTarget()
			il := c.registry.Find(h.Hash)
			require.NotNil(t, il)
			assert.Zero(t, il.Seq())
			require.Equal(t, syncAcquiringPivot, c.replay.phase)
			require.Equal(t, h.Hash, c.replay.pivotHash)

			r.handleMessage(reply)
			require.Same(t, il, c.registry.Find(h.Hash))
			assert.Equal(t, h.LedgerIndex, il.Seq())
			assert.True(t, il.Snapshot().HaveHeader)
			assert.Equal(t, syncAcquiringPivot, c.replay.phase)
			assert.Equal(t, h.LedgerIndex, c.replay.pivotSeq)
			assert.Equal(t, h.LedgerIndex, c.replay.targetSeq)

			c.armCatchupTowardTarget()
			assert.Equal(t, h.LedgerIndex, c.replay.targetSeq)

			_, _, nodes := buildSelfHealSourceState(t)
			require.True(t, r.handleInboundLedgerData(il, &message.LedgerData{
				LedgerHash: h.Hash[:], LedgerSeq: h.LedgerIndex, InfoType: message.LedgerInfoAsNode, Nodes: nodes,
			}, 7))
			held, ok := f.svc.GetCachedLedgerByHash(h.Hash)
			require.True(t, ok)
			assert.Equal(t, h.LedgerIndex, held.Sequence())
			assert.False(t, c.replay.phase.isActive())
			assert.Nil(t, c.registry.Find(h.Hash))
		})
	}
}

func TestPeerTargetBehindClosedLedgerIsRequestedOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		validated bool
		repeated  bool
		requests  int
	}{
		{name: "status", requests: 1},
		{name: "repeated status", repeated: true, requests: 1},
		{name: "validated ledger", validated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, c := f.router, f.router.catchupReplay
			f.net.selectLedgerPeers = ledgerPeers(7)
			closed := f.svc.GetClosedLedgerIndex()
			h, reply := networkLedgerBase(t, 7, closed-1)
			if tc.validated {
				c.recordValidationSeqHash(h.LedgerIndex, h.Hash)
			}
			status := statusChangeMessageWithParent(t, 7, closed+60, h.Hash, h.ParentHash, true)
			r.handleMessage(status)
			for range 3 {
				c.armCatchupTowardTarget()
				r.maintenanceTick()
				r.handleMessage(reply)
				if tc.repeated {
					r.handleMessage(status)
				}
			}
			assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), tc.requests)
			assert.Nil(t, c.registry.Find(h.Hash))
			assert.False(t, c.replay.phase.isActive())

			next := [32]byte{0xA2}
			r.handleMessage(statusChangeMessageWithParent(t, 7, closed+5, next, [32]byte{0xB1}, true))
			c.armCatchupTowardTarget()
			assert.NotNil(t, c.registry.Find(next))
		})
	}
}

func TestPeerTargetsShareOnePivot(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, c := f.router, f.router.catchupReplay
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
	second := [32]byte{0xA2}

	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex, h.Hash, h.ParentHash, true))
	c.armCatchupTowardTarget()
	require.NotNil(t, c.registry.Find(h.Hash))

	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex+1, second, h.Hash, true))
	c.armCatchupTowardTarget()
	assert.Nil(t, c.registry.Find(second))
	assert.Equal(t, 1, c.registry.protectedCatchupInFlight())
	assert.Equal(t, h.Hash, c.replay.pivotHash)

	r.handleMessage(reply)
	child := c.registry.Find(second)
	require.NotNil(t, child)
	assert.True(t, child.TransactionOnly())
	assert.Equal(t, 1, c.registry.protectedCatchupInFlight())
	assert.Equal(t, h.Hash, c.replay.pivotHash)
	assert.Equal(t, second, c.replay.targetHash)
}

func TestPeerTargetJoinsRequestAtItsHeaderSequence(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, c := f.router, f.router.catchupReplay
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(h.Hash)))
	r.handleMessage(reply)

	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex+60, h.Hash, h.ParentHash, true))
	c.armCatchupTowardTarget()
	assert.Equal(t, h.Hash, c.replay.pivotHash)
	assert.Equal(t, h.LedgerIndex, c.replay.pivotSeq)
	assert.Equal(t, h.LedgerIndex, c.replay.targetSeq)
}

func TestPivotHeaderReplacesPeerTargetAtItsSequence(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, c := f.router, f.router.catchupReplay
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+6)
	second := [32]byte{0xA2}
	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex-1, h.Hash, h.ParentHash, true))
	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex, second, h.Hash, true))
	c.armCatchupTowardTarget()
	require.Equal(t, h.Hash, c.replay.pivotHash)
	require.Equal(t, second, c.replay.targetHash)

	r.handleMessage(reply)
	require.Equal(t, h.Hash, c.replay.pivotHash)
	assert.Equal(t, h.LedgerIndex, c.replay.pivotSeq)
	assert.Equal(t, h.Hash, c.replay.targetHash)
}

func TestRequestedLedgerDoesNotBecomeAnotherTargetsPivot(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, c := f.router, f.router.catchupReplay
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
	r.handleMessage(statusChangeMessage(t, 7, h.LedgerIndex+20, h.Hash))
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(h.Hash)))
	target := [32]byte{0xA1}
	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex+40, target, [32]byte{0xB1}, true))
	c.armCatchupTowardTarget()

	r.handleMessage(reply)
	assert.True(t, c.registry.Find(h.Hash).Snapshot().HaveHeader)
	assert.NotEqual(t, h.Hash, c.replay.pivotHash)
}

func TestRearmedPeerTargetTakesSequenceFromHeader(t *testing.T) {
	for _, distance := range []uint32{60, 300} {
		t.Run(fmt.Sprintf("distance=%d", distance), func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			r, c := f.router, f.router.catchupReplay
			f.net.selectLedgerPeers = ledgerPeers(7)
			h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
			announced, successor := h.LedgerIndex+distance, [32]byte{0xA2}
			for _, peerID := range []peermanagement.PeerID{7, 8} {
				r.handleMessage(statusChangeMessageWithParent(t, peerID, announced, h.Hash, h.ParentHash, true))
			}
			c.armCatchupTowardTarget()
			first := c.registry.Find(h.Hash)
			require.NotNil(t, first)

			for _, peerID := range []peermanagement.PeerID{7, 8} {
				r.handleMessage(statusChangeMessageWithParent(t, peerID, announced+1, successor, h.Hash, true))
			}
			require.True(t, c.registry.DiscardExpected(first))
			c.armCatchupTowardTarget()
			assert.Empty(t, c.replay.entries)

			require.True(t, c.recovery.rebootstrapFrozenPivotIfStalled(time.Now()))
			il := c.registry.Find(h.Hash)
			require.NotNil(t, il)
			require.NotSame(t, first, il)
			assert.Zero(t, il.Seq())
			r.handleMessage(reply)
			assert.True(t, il.Snapshot().HaveHeader)
			assert.Equal(t, h.LedgerIndex, c.replay.pivotSeq)
		})
	}
}

func TestPeerLinkTakesSequenceFromHeader(t *testing.T) {
	for _, source := range []string{"link", "running child", "consensus request", "availability retry", "replacement"} {
		t.Run(source, func(t *testing.T) {
			f := newRouterFixture(t)
			r, c, closed := f.router, f.router.catchupReplay, f.svc.GetClosedLedger()
			f.net.selectLedgerPeers = ledgerPeers(7)
			h, reply := networkLedgerBase(t, 7, closed.Sequence()+5)
			seq, tip := closed.Sequence()+1, [32]byte{0xA2}

			r.handleMessage(statusChangeMessage(t, 7, closed.Sequence(), closed.Hash()))
			if source == "running child" {
				r.handleMessage(statusChangeMessage(t, 7, seq, h.Hash))
				r.handleMessage(statusChangeMessage(t, 7, seq+1, tip))
				c.armCatchupTowardTarget()
				require.NotNil(t, c.registry.Find(h.Hash))
			}
			r.handleMessage(statusChangeMessageWithParent(t, 7, seq, h.Hash, closed.Hash(), true))
			r.handleMessage(statusChangeMessageWithParent(t, 7, seq+1, tip, h.Hash, true))
			c.armCatchupTowardTarget()
			require.NotNil(t, c.replay.entries[seq])
			il := c.registry.Find(h.Hash)
			require.NotNil(t, il)

			switch source {
			case "consensus request":
				require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(h.Hash)))
				require.Same(t, il, c.registry.Find(h.Hash))
			case "availability retry":
				c.failInboundAcquisitionWithSnapshot(il, il.Snapshot(), errors.New("no peer"), standardReplayFailureAvailability)
				now := time.Now()
				require.Equal(t, standardReplayAvailabilityRetryWaiting, c.recovery.retryAvailability(now))
				require.Equal(t, standardReplayAvailabilityRetryStarted, c.recovery.retryAvailability(now.Add(2*time.Second)))
			case "replacement":
				require.True(t, c.recovery.reserveReplacement(c.replay.generation, seq, h.Hash, 7, time.Now()))
				require.Same(t, c.registry.Find(h.Hash), c.replay.replacement.acquisition)
			}
			il = c.registry.Find(h.Hash)
			require.NotNil(t, il)
			assert.Zero(t, il.Seq())

			r.handleMessage(reply)
			assert.Equal(t, h.LedgerIndex, il.Seq())
			assert.True(t, il.Snapshot().HaveHeader)
			assert.False(t, c.replay.phase.isActive())
			current := c.registry.Find(h.Hash)
			require.NotNil(t, current)
			assert.Equal(t, h.LedgerIndex, current.Seq())
			assert.False(t, current.TransactionOnly())

			r.handleMessage(statusChangeMessageWithParent(t, 7, seq, h.Hash, closed.Hash(), true))
			c.armCatchupTowardTarget()
			assert.NotContains(t, c.replay.entries, seq)
			assert.Same(t, current, c.registry.Find(h.Hash))
		})
	}
}

func TestPeerChildTakesSequenceFromHeader(t *testing.T) {
	for _, source := range []string{"catch-up", "consensus request", "replay fallback"} {
		t.Run(source, func(t *testing.T) {
			f := newRouterFixture(t)
			r, c, closed := f.router, f.router.catchupReplay, f.svc.GetClosedLedger()
			f.net.selectLedgerPeers = ledgerPeers(7)
			h, reply := networkLedgerBase(t, 7, closed.Sequence()+5)
			tip := [32]byte{0xA2}

			r.handleMessage(statusChangeMessage(t, 7, closed.Sequence(), closed.Hash()))
			r.handleMessage(statusChangeMessage(t, 7, closed.Sequence()+1, h.Hash))
			switch source {
			case "catch-up":
				r.handleMessage(statusChangeMessage(t, 7, closed.Sequence()+2, tip))
				c.armCatchupTowardTarget()
			case "consensus request":
				c.recordValidationSeqHash(closed.Sequence()+2, tip)
				require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(tip)))
			case "replay fallback":
				c.recovery.fallbackReplayAvailability(closed.Sequence()+1, h.Hash, 7, closed, []uint64{7})
			}
			il := c.registry.Find(h.Hash)
			require.NotNil(t, il)
			require.True(t, il.TransactionOnly())
			assert.Zero(t, il.Seq())

			r.handleMessage(reply)
			assert.Equal(t, h.LedgerIndex, il.Seq())
			assert.True(t, il.Snapshot().HaveHeader)
		})
	}
}

func TestValidationMovesRearmedPivot(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, c := f.router, f.router.catchupReplay
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, f.svc.GetClosedLedgerIndex()+5)
	r.handleMessage(statusChangeMessageWithParent(t, 7, h.LedgerIndex+60, h.Hash, h.ParentHash, true))
	c.armCatchupTowardTarget()
	require.True(t, c.registry.DiscardExpected(c.registry.Find(h.Hash)))
	c.recordValidationSeqHash(h.LedgerIndex, h.Hash)

	require.True(t, c.recovery.rebootstrapFrozenPivotIfStalled(time.Now()))
	il := c.registry.Find(h.Hash)
	require.NotNil(t, il)
	assert.Equal(t, h.LedgerIndex, il.Seq())
	assert.Equal(t, h.LedgerIndex, c.replay.pivotSeq)
	r.handleMessage(reply)
	assert.True(t, il.Snapshot().HaveHeader)
}

func TestValidationCancelsReplacementAtAnotherSequence(t *testing.T) {
	f := newRouterFixture(t)
	r, c, closed := f.router, f.router.catchupReplay, f.svc.GetClosedLedger()
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, closed.Sequence()+5)
	seq := closed.Sequence() + 1
	r.handleMessage(statusChangeMessage(t, 7, closed.Sequence(), closed.Hash()))
	r.handleMessage(statusChangeMessageWithParent(t, 7, seq, h.Hash, closed.Hash(), true))
	r.handleMessage(statusChangeMessageWithParent(t, 7, seq+1, [32]byte{0xA2}, h.Hash, true))
	c.armCatchupTowardTarget()
	require.NotNil(t, c.replay.entries[seq])
	c.recordValidationSeqHash(h.LedgerIndex, h.Hash)

	require.True(t, c.recovery.reserveReplacement(c.replay.generation, seq, h.Hash, 7, time.Now()))
	il := c.registry.Find(h.Hash)
	require.NotNil(t, il)
	assert.False(t, il.TransactionOnly())
	assert.Equal(t, h.LedgerIndex, il.Seq())
	assert.False(t, c.replay.phase.isActive())
	r.handleMessage(reply)
	assert.True(t, il.Snapshot().HaveHeader)
}

func TestPeerLinkRefusesHeaderOfAnotherSequence(t *testing.T) {
	f := newRouterFixture(t)
	r, c, closed := f.router, f.router.catchupReplay, f.svc.GetClosedLedger()
	f.net.selectLedgerPeers = ledgerPeers(7)
	h, reply := networkLedgerBase(t, 7, closed.Sequence()+5, [32]byte{0x71})
	seq, tip := closed.Sequence()+1, [32]byte{0xA2}
	r.handleMessage(statusChangeMessage(t, 7, closed.Sequence(), closed.Hash()))
	r.handleMessage(statusChangeMessage(t, 7, seq, h.Hash))
	r.handleMessage(statusChangeMessage(t, 7, seq+1, tip))
	c.armCatchupTowardTarget()
	r.handleMessage(reply)
	il := c.registry.Find(h.Hash)
	require.NotNil(t, il)
	require.True(t, il.TransactionOnly())
	require.Equal(t, h.LedgerIndex, il.Seq())

	r.handleMessage(statusChangeMessageWithParent(t, 7, seq, h.Hash, closed.Hash(), true))
	r.handleMessage(statusChangeMessageWithParent(t, 7, seq+1, tip, h.Hash, true))
	c.armCatchupTowardTarget()
	assert.Empty(t, c.replay.entries)
	assert.Same(t, il, c.registry.Find(h.Hash))

	c.recordAcquiredSeqHash(h.LedgerIndex, h.Hash, h.ParentHash)
	require.True(t, c.registry.DiscardExpected(il))
	r.handleMessage(statusChangeMessageWithParent(t, 7, seq, h.Hash, closed.Hash(), true))
	r.handleMessage(statusChangeMessageWithParent(t, 7, seq+1, tip, h.Hash, true))
	c.armCatchupTowardTarget()
	assert.Empty(t, c.replay.entries)
}

func TestPeerLinkWaitsForRunningConsensusRequest(t *testing.T) {
	for _, distance := range []uint32{1, 5} {
		t.Run(fmt.Sprintf("distance=%d", distance), func(t *testing.T) {
			f := newRouterFixture(t)
			r, c, closed := f.router, f.router.catchupReplay, f.svc.GetClosedLedger()
			f.net.selectLedgerPeers = ledgerPeers(7)
			h, reply := networkLedgerBase(t, 7, closed.Sequence()+distance)
			require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(h.Hash)))
			il := c.registry.Find(h.Hash)
			require.NotNil(t, il)

			r.handleMessage(statusChangeMessageWithParent(t, 7, closed.Sequence()+1, h.Hash, closed.Hash(), true))
			r.handleMessage(statusChangeMessageWithParent(t, 7, closed.Sequence()+2, [32]byte{0xA2}, h.Hash, true))
			c.armCatchupTowardTarget()
			require.Same(t, il, c.registry.Find(h.Hash))
			assert.Zero(t, il.Seq())

			r.handleMessage(reply)
			assert.Equal(t, h.LedgerIndex, il.Seq())
			assert.True(t, il.Snapshot().HaveHeader)

			c.armCatchupTowardTarget()
			assert.Equal(t, distance == 1, c.registry.Find(h.Hash).TransactionOnly())
		})
	}
}

func TestHeldConsensusTargetRequiresEngineAcceptance(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	r.engine = engine
	r.catchupReplay.engine = r.engine
	target := svc.GetClosedLedger().Hash()
	r.catchupReplay.recovery.consensus.targetHash = target

	require.True(t, r.catchupReplay.armPendingConsensusLedger())
	assert.Equal(t, []consensus.LedgerID{consensus.LedgerID(target)}, engine.getLedgers())
	assert.Equal(t, consensusRecovery{
		anchorHash: target,
		anchorSeq:  svc.GetClosedLedgerIndex(),
	}, r.catchupReplay.recovery.consensus)
}

func TestAdaptorRequestLedgerStartsExactTargetAlongsideActiveTraversal(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	oldHash := [32]byte{0xB1}
	exactHash := [32]byte{0xB2}
	targetSeq := svc.GetClosedLedgerIndex() + 100
	trackCatchupPeer(r, 7, targetSeq)
	active := inbound.New(oldHash, targetSeq-1, 7, serveTestLogger())
	r.catchupReplay.registry.Track(active)

	require.NoError(t, a.RequestLedger(consensus.LedgerID(exactHash)))

	require.NotNil(t, r.catchupReplay.registry.Find(oldHash))
	assert.NotNil(t, r.catchupReplay.registry.Find(exactHash))
	assert.Equal(t, exactHash, r.catchupReplay.recovery.consensus.targetHash)
	assert.Equal(t, 2, r.catchupReplay.catchupInFlight())
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
	assert.Equal(t, exactHash, f.net.calls("RequestLedgerBaseFromPeer")[0].hash)
}

func TestConcurrentSpeculativeAdmissionHardCap(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, svc := f.router, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 100
	trackCatchupPeer(r, 7, targetSeq)

	const contenders = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			hash := [32]byte{byte(i + 1), 0xA5}
			r.catchupReplay.startLedgerAcquisition(targetSeq, hash, 7)
		}(i)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, maxConcurrentSpeculativeCatchup, r.catchupReplay.catchupInFlight())
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), maxConcurrentSpeculativeCatchup)
}

func TestExactConsensusAdmissionUsesReservedSlot(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 100
	trackCatchupPeer(r, 7, targetSeq)

	for i := 0; i < maxConcurrentSpeculativeCatchup; i++ {
		hash := [32]byte{byte(0xC0 + i)}
		require.True(t, r.catchupReplay.startLedgerAcquisition(targetSeq, hash, 7))
	}
	exactHash := [32]byte{0xCF}
	require.NoError(t, a.RequestLedger(consensus.LedgerID(exactHash)))

	assert.Equal(t, maxConcurrentCatchup, r.catchupReplay.catchupInFlight())
	assert.NotNil(t, r.catchupReplay.registry.Find(exactHash))
	assert.Equal(t, exactHash, r.catchupReplay.recovery.consensus.stepHash)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), maxConcurrentCatchup)

	extraHash := [32]byte{0xD0}
	assert.False(t, r.catchupReplay.startLedgerAcquisition(targetSeq, extraHash, 7))
	assert.Nil(t, r.catchupReplay.registry.Find(extraHash))
	assert.Equal(t, maxConcurrentCatchup, r.catchupReplay.catchupInFlight())
}

func TestAdaptorRequestLedgerKeepsActiveStepAndQueuesLatestTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	firstHash := [32]byte{0xB3}
	intermediateHash := [32]byte{0xB8}
	latestHash := [32]byte{0xB4}
	queuedHash := [32]byte{0xB9}
	targetSeq := svc.GetClosedLedgerIndex() + 100
	trackCatchupPeer(r, 7, targetSeq)

	require.NoError(t, a.RequestLedger(consensus.LedgerID(firstHash)))
	require.NoError(t, a.RequestLedger(consensus.LedgerID(intermediateHash)))
	require.NoError(t, a.RequestLedger(consensus.LedgerID(latestHash)))
	require.NoError(t, a.RequestLedger(consensus.LedgerID(queuedHash)))
	r.catchupReplay.armConsensusCatchup()

	require.NotNil(t, r.catchupReplay.registry.Find(firstHash))
	assert.Nil(t, r.catchupReplay.registry.Find(intermediateHash))
	assert.Nil(t, r.catchupReplay.registry.Find(latestHash))
	assert.Nil(t, r.catchupReplay.registry.Find(queuedHash))
	assert.Equal(t, firstHash, r.catchupReplay.recovery.consensus.stepHash)
	assert.Equal(t, queuedHash, r.catchupReplay.recovery.consensus.targetHash)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
	assert.Equal(t, firstHash, f.net.calls("RequestLedgerBaseFromPeer")[0].hash)

	first := r.catchupReplay.registry.Find(firstHash)
	require.True(t, r.catchupReplay.registry.DiscardExpected(first))
	notify, rearm := r.catchupReplay.finishConsensusRecoveryStep(targetSeq-3, firstHash)
	assert.False(t, notify)
	require.True(t, rearm)
	r.catchupReplay.armConsensusCatchup()

	require.NotNil(t, r.catchupReplay.registry.Find(queuedHash))
	assert.Equal(t, queuedHash, r.catchupReplay.recovery.consensus.stepHash)
	assert.Equal(t, queuedHash, r.catchupReplay.recovery.consensus.targetHash)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 2)
	assert.Equal(t, queuedHash, f.net.calls("RequestLedgerBaseFromPeer")[1].hash)
}

func TestConsensusRecoveryHonorsConsecutiveTimeoutBudgetAcrossIntermittentStalls(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a := f.router, f.adaptor
	source := newWideWorkSource(t, 4)
	ledger, baseNodes := newWantBaseWorkLedger(t, source, []uint64{7})
	require.NoError(t, ledger.GotBase(baseNodes))

	wire, err := source.WalkWireNodes()
	require.NoError(t, err)
	var ancestors, replies []message.LedgerNode
	for _, node := range wire {
		depth := node.NodeID[32]
		ledgerNode := message.LedgerNode{NodeID: node.NodeID, NodeData: node.Data}
		if depth == 1 || depth == 2 {
			ancestors = append(ancestors, ledgerNode)
		} else if depth == 3 && len(replies) < 7 {
			replies = append(replies, ledgerNode)
		}
	}
	added, err := ledger.GotStateNodesUseful(ancestors)
	require.NoError(t, err)
	require.Equal(t, len(ancestors), added)
	require.Len(t, replies, 7)

	activeHash := ledger.Hash()
	latestHash := [32]byte{0xBA}
	r.catchupReplay.registry.Track(ledger)
	r.catchupReplay.recovery.consensus = consensusRecovery{
		targetHash: activeHash,
		stepHash:   activeHash,
	}
	require.NoError(t, a.RequestLedger(consensus.LedgerID(latestHash)))
	require.Equal(t, latestHash, r.catchupReplay.recovery.consensus.targetHash)

	now := time.Unix(1_700_000_000, 0)
	ledger.RearmTimer(now)
	require.Equal(t, inbound.TimerRefresh, ledger.OnTimer(now.Add(time.Minute)))
	now = now.Add(time.Minute)

	const quietIntervals = 6 // rippled's kLedgerTimeoutRetriesMax
	for i, reply := range replies[:quietIntervals] {
		now = now.Add(time.Minute)
		require.Equal(t, inbound.TimerEscalate, ledger.OnTimer(now), "stall %d", i+1)
		ledger.RearmTimer(now)

		added, err := ledger.GotStateNodesUseful([]message.LedgerNode{reply})
		require.NoError(t, err)
		require.Equal(t, 1, added)

		now = now.Add(time.Minute)
		require.Equal(t, inbound.TimerRefresh, ledger.OnTimer(now), "progress %d", i+1)
		r.catchupReplay.armConsensusCatchup()
		require.Same(t, ledger, r.catchupReplay.registry.Find(activeHash))
		assert.Nil(t, r.catchupReplay.registry.Find(latestHash))
		assert.Equal(t, activeHash, r.catchupReplay.recovery.consensus.stepHash)
	}

	now = now.Add(time.Minute)
	require.Equal(t, inbound.TimerEscalate, ledger.OnTimer(now), "first quiet interval after useful progress")
	assert.Equal(t, quietIntervals+1, ledger.Timeouts())
	assert.Equal(t, 1, ledger.ConsecutiveTimeouts())
	assert.Equal(t, inbound.StateWantState, ledger.State())

	for timeout := 2; timeout <= quietIntervals+1; timeout++ {
		now = now.Add(time.Minute)
		action := ledger.OnTimer(now)
		if timeout == quietIntervals+1 {
			require.Equal(t, inbound.TimerFailed, action, "consecutive stall %d", timeout)
		} else {
			require.Equal(t, inbound.TimerEscalate, action, "consecutive stall %d", timeout)
		}
	}
	assert.Equal(t, quietIntervals+1+quietIntervals, ledger.Timeouts())
	assert.Equal(t, inbound.StateFailed, ledger.State())
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestSpeculativeAcquisitionDefersDuringConsensusRecovery(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	targetSeq := svc.GetClosedLedgerIndex() + 100
	trackCatchupPeer(r, 7, targetSeq)

	exactHash := [32]byte{0xD4}
	require.NoError(t, a.RequestLedger(consensus.LedgerID(exactHash)))
	require.NotNil(t, r.catchupReplay.registry.Find(exactHash))

	speculativeHash := [32]byte{0xD5}
	assert.False(t, r.catchupReplay.startLedgerAcquisition(targetSeq+1, speculativeHash, 7))
	assert.Nil(t, r.catchupReplay.registry.Find(speculativeHash))
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)

	r.catchupReplay.recordCatchupTarget(targetSeq+1, speculativeHash, 7)
	target := r.catchupReplay.view.Target()
	seq, hash, peer := target.seq, target.hash, target.peerID
	assert.Equal(t, targetSeq+1, seq)
	assert.Equal(t, speculativeHash, hash)
	assert.Equal(t, uint64(7), peer)
}

func TestSupersededReplayFailureDoesNotRestartStaleTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	trackCatchupPeer(r, 7, parent.Sequence()+10)

	oldStep := [32]byte{0xD1}
	oldTarget := [32]byte{0xD2}
	newTarget := [32]byte{0xD3}
	require.NoError(t, r.catchupReplay.admission.startReplayDeltaAcquisition(parent.Sequence()+1, oldStep, 7, parent))
	r.catchupReplay.recovery.consensus = consensusRecovery{targetHash: oldTarget, stepHash: oldStep}
	require.NoError(t, a.RequestLedger(consensus.LedgerID(newTarget)))

	r.catchupReplay.registry.deltas.Abandon(oldStep)
	r.catchupReplay.recovery.fallbackReplayAcquisition(parent.Sequence()+1, oldStep, 7)

	legacy := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, legacy, 1)
	assert.Equal(t, newTarget, legacy[0].hash)
	assert.Nil(t, r.catchupReplay.registry.Find(oldStep))
	assert.Equal(t, newTarget, r.catchupReplay.recovery.consensus.stepHash)
}

func TestConsensusRecoveryAnchorRequiresCurrentTargetAncestry(t *testing.T) {
	r := newRouterFixture(t, withReplaySupport()).router
	canonical := [32]byte{0xE1}
	child := [32]byte{0xE2}
	target := [32]byte{0xE3}
	fork := [32]byte{0xEF}
	r.catchupReplay.recordSeqHash(10, canonical, [32]byte{0xE0}, true)
	r.catchupReplay.recordSeqHash(11, child, canonical, true)
	r.catchupReplay.recordSeqHash(12, target, child, true)
	r.catchupReplay.recovery.consensus.targetHash = target

	notify, rearm := r.catchupReplay.finishConsensusRecoveryStep(11, fork)
	assert.False(t, notify)
	assert.True(t, rearm)
	assert.Equal(t, [32]byte{}, r.catchupReplay.recovery.consensus.anchorHash)

	notify, rearm = r.catchupReplay.finishConsensusRecoveryStep(10, canonical)
	assert.False(t, notify)
	assert.True(t, rearm)
	assert.Equal(t, canonical, r.catchupReplay.recovery.consensus.anchorHash)
	assert.Equal(t, uint32(10), r.catchupReplay.recovery.consensus.anchorSeq)
}

func TestConsensusRecoveryExactTargetReplacesHigherAnchor(t *testing.T) {
	r := newRouterFixture(t, withReplaySupport()).router
	higher := [32]byte{0xF1}
	target := [32]byte{0xF2}
	r.catchupReplay.recovery.consensus = consensusRecovery{
		targetHash: target,
		stepHash:   target,
		anchorHash: higher,
		anchorSeq:  200,
	}

	notify, rearm := r.catchupReplay.finishConsensusRecoveryStep(100, target)
	assert.True(t, notify)
	assert.False(t, rearm)
	assert.Equal(t, consensusRecovery{anchorHash: target, anchorSeq: 100}, r.catchupReplay.recovery.consensus)
}

func TestRouterStopAcquisitionsDrainsBothPaths(t *testing.T) {
	f, parent := newReplayParent(t)
	r := f.router
	legacyHash := [32]byte{0xF3}
	replayHash := [32]byte{0xF4}
	require.True(t, r.catchupReplay.startLedgerAcquisition(parent.Sequence()+10, legacyHash, 7))
	require.NoError(t, r.catchupReplay.admission.startReplayDeltaAcquisition(parent.Sequence()+1, replayHash, 8, parent))

	legacy, replay := r.StopAcquisitions()
	assert.Equal(t, 1, legacy)
	assert.Equal(t, 1, replay)
	assert.Nil(t, r.catchupReplay.registry.Find(legacyHash))
	assert.Zero(t, r.catchupReplay.registry.deltas.Count())
	assert.False(t, r.catchupReplay.startLedgerAcquisition(parent.Sequence()+11, [32]byte{0xF5}, 7))
	_, err := r.catchupReplay.registry.deltas.Acquire([32]byte{0xF6}, 8, parent)
	assert.ErrorIs(t, err, inbound.ErrAcquisitionStopped)
	legacy, replay = r.StopAcquisitions()
	assert.Zero(t, legacy)
	assert.Zero(t, replay)
}

func TestPendingConsensusTargetPrecedesRecordedCatchupTarget(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	activeHash := [32]byte{0xB5}
	pendingHash := [32]byte{0xB6}
	recordedHash := [32]byte{0xB7}
	trackCatchupPeer(r, 7, svc.GetClosedLedgerIndex()+100)

	require.NoError(t, a.RequestLedger(consensus.LedgerID(activeHash)))
	require.NoError(t, a.RequestLedger(consensus.LedgerID(pendingHash)))
	r.catchupReplay.recordCatchupTarget(svc.GetClosedLedgerIndex()+100, recordedHash, 7)
	active := r.catchupReplay.registry.Find(activeHash)
	require.True(t, r.catchupReplay.registry.DiscardExpected(active))

	r.catchupReplay.armConsensusCatchup()

	require.NotNil(t, r.catchupReplay.registry.Find(pendingHash))
	assert.Nil(t, r.catchupReplay.registry.Find(recordedHash))
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 2)
	assert.Equal(t, pendingHash, f.net.calls("RequestLedgerBaseFromPeer")[1].hash)
}

func TestHistoryBackfillWaitsForConsensusCatchup(t *testing.T) {
	r, sender, svc, historySeq, historyHash := newRouterWithHistoryGap(t)
	closed := svc.GetClosedLedgerIndex()
	catchupHash := [32]byte{0xC2}
	trackCatchupPeer(r, 7, closed+10)
	r.catchupReplay.historyBackfill.Start(historySeq, historyHash, 7, 0)
	r.catchupReplay.recordCatchupTarget(closed+10, catchupHash, 7)

	r.catchupReplay.armHistoryBackfill()
	assert.Nil(t, r.catchupReplay.registry.Find(historyHash))
	assert.Empty(t, sender.calls("RequestLedgerBaseFromPeer"))

	r.catchupReplay.view.setTarget(catchupTarget{})
	r.catchupReplay.armHistoryBackfill()
	require.NotNil(t, r.catchupReplay.registry.Find(historyHash))
	assert.Len(t, sender.calls("RequestLedgerBaseFromPeer"), 1)
}

func TestSupersededHistoryCompletionDoesNotOverwriteNewWalk(t *testing.T) {
	r := newRouterFixture(t, withReplaySupport()).router
	oldHash := [32]byte{0xC3}
	newHash := [32]byte{0xC4}
	r.catchupReplay.historyBackfill.Start(90, oldHash, 7, 10)
	r.catchupReplay.historyBackfill.Start(190, newHash, 8, 20)

	r.catchupReplay.historyBackfill.Complete(90, oldHash, [32]byte{0xC2}, 7)

	assert.Equal(t, historyCursor{target: catchupTarget{seq: 190, hash: newHash, peerID: 8}, floor: 20}, r.catchupReplay.historyBackfill.Next())
}

func TestBehindPeerCannotPromoteWhileNetworkTargetIsAhead(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	a.SetOperatingMode(consensus.OpModeTracking)
	closed := svc.GetClosedLedgerIndex()
	targetHash := [32]byte{0xC2}
	r.catchupReplay.recordValidationCatchupTarget(closed+10, targetHash, 7, catchupSourceQuorum)

	lowHash := [32]byte{0xC3}
	r.catchupReplay.checkBehind(1, lowHash, 8)

	assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Nil(t, r.catchupReplay.registry.Find(lowHash))
	target := r.catchupReplay.view.Target()
	seq, hash, peerID := target.seq, target.hash, target.peerID
	assert.Equal(t, closed+10, seq)
	assert.Equal(t, targetHash, hash)
	assert.Equal(t, uint64(7), peerID)
}

func TestOutlierPeerSequenceCannotBlockPromotion(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r, a, svc := f.router, f.adaptor, f.svc
	a.SetOperatingMode(consensus.OpModeTracking)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)

	r.catchupReplay.view.setPeer(7, peerLedgerState{LedgerSeq: closed.Sequence(), LedgerHash: closed.Hash()})
	r.catchupReplay.view.setPeer(9, peerLedgerState{LedgerSeq: 106_000_000, LedgerHash: [32]byte{0xee}})

	r.catchupReplay.checkBehind(closed.Sequence(), closed.Hash(), 7)

	assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
}

func TestAheadByMoreThanDoesNotWrap(t *testing.T) {
	assert.False(t, aheadByMoreThan(1, 19_263_641, 1))
	assert.False(t, aheadByMoreThan(19_263_641, 19_263_641, 1))
	assert.False(t, aheadByMoreThan(19_263_642, 19_263_641, 1))
	assert.True(t, aheadByMoreThan(19_263_643, 19_263_641, 1))
	assert.False(t, aheadByMoreThan(0, ^uint32(0), 1))
}

func TestAdaptorRequestLedgerFallsBackWithoutRouter(t *testing.T) {
	net := &fakeNetwork{}
	a := New(Config{LedgerService: newTestService(t), Sender: net})
	target := consensus.LedgerID{0xD1}

	require.NoError(t, a.RequestLedger(target))
	require.NoError(t, a.RequestLedger(target))

	assert.Equal(t, []netCall{{method: "RequestLedger", hash: target}}, net.calls("RequestLedger"))
}
