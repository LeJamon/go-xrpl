package adaptor

import (
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// headerWalk is a bare headerDiscovery over a synthetic chain whose first
// header is the replay base. It is its own host and offers peers 7 then 8.
type headerWalk struct {
	*headerDiscovery
	net   *fakeNetwork
	chain []header.LedgerHeader
}

func newHeaderWalk(successors int) *headerWalk {
	w := &headerWalk{net: &fakeNetwork{}, chain: []header.LedgerHeader{{LedgerIndex: 100, Hash: [32]byte{1}}}}
	for i := range successors {
		h := header.LedgerHeader{LedgerIndex: 101 + uint32(i), ParentHash: w.chain[i].Hash}
		h.Hash = header.CalculateHash(h)
		w.chain = append(w.chain, h)
	}
	w.headerDiscovery = &headerDiscovery{view: newNetworkView(), network: headerNetwork{w.net}, host: w,
		findAcquisition: w.findAcquisition, choosePeer: w.chooseAcquisitionPeer,
		stopped: new(atomic.Bool), logger: slog.New(slog.DiscardHandler)}
	return w
}

// start records chain[i] as the quorum target and walks to it from the base.
func (w *headerWalk) start(i int, peer uint64) bool {
	target := catchupTarget{seq: w.chain[i].LedgerIndex, hash: w.chain[i].Hash, source: catchupSourceQuorum}
	w.view.RecordTarget(target.seq, target.hash, peer, target.source)
	return w.Start(w.chain[0].LedgerIndex, w.chain[0].Hash, target, peer)
}

func (w *headerWalk) reply(peer uint64, seq uint32, h header.LedgerHeader) bool {
	return w.HandleReply(&message.LedgerData{
		LedgerHash: h.Hash[:], LedgerSeq: seq, InfoType: message.LedgerInfoBase,
		Nodes: []message.LedgerNode{{NodeData: header.AddRaw(h, false)}},
	}, peer)
}

func (w *headerWalk) replyLink(peer uint64, i int) bool {
	return w.reply(peer, w.chain[i].LedgerIndex, w.chain[i])
}

func (w *headerWalk) published(i int) bool {
	_, ok := w.view.SeqHash(w.chain[i].LedgerIndex)
	return ok
}

func (w *headerWalk) requests() []netCall { return w.net.calls("RequestLedgerHeaderFromPeer") }

func (w *headerWalk) findAcquisition([32]byte) *inbound.Ledger { return nil }

func (w *headerWalk) chooseAcquisitionPeer(_ uint32, _ [32]byte, preferred uint64, excluded map[uint64]struct{}, _ bool) (uint64, bool) {
	for _, id := range []uint64{preferred, 7, 8} {
		if _, skip := excluded[id]; id != 0 && !skip {
			return id, true
		}
	}
	return 0, false
}

func (w *headerWalk) heldReplayBase(uint32, [32]byte) error                                  { return nil }
func (w *headerWalk) localSeqHashAnchor() uint32                                             { return w.chain[0].LedgerIndex }
func (w *headerWalk) armCatchupTowardTargetWithPeer(uint64)                                  {}
func (w *headerWalk) cancelFrozenPivotForHeaderDiscovery(uint32, [32]byte, uint32, [32]byte) {}
func (w *headerWalk) headerChainCommitted(uint32, [32]byte, uint32, [32]byte, []header.LedgerHeader, uint64) {
}

func TestHeaderDiscoveryRequiresTrustedCurrentTarget(t *testing.T) {
	w := newHeaderWalk(1)
	target := catchupTarget{seq: w.chain[1].LedgerIndex, hash: w.chain[1].Hash, source: catchupSourcePeer}
	require.False(t, w.Start(w.chain[0].LedgerIndex, w.chain[0].Hash, target, 7))
	w.view.RecordTarget(target.seq, target.hash, 7, catchupSourcePeer)
	target.source = catchupSourceQuorum
	require.False(t, w.Start(w.chain[0].LedgerIndex, w.chain[0].Hash, target, 7))
	require.Empty(t, w.requests())

	require.True(t, w.start(1, 7))
	require.Len(t, w.requests(), 1)
	require.Equal(t, uint64(7), w.requests()[0].peer)
	require.Equal(t, target.hash, w.requests()[0].hash)
}

func TestHeaderDiscoveryFreezesTrustedTarget(t *testing.T) {
	w := newHeaderWalk(2)
	require.True(t, w.start(1, 7))
	require.True(t, w.start(2, 7))
	require.Equal(t, w.chain[1].Hash, w.session.targetHash)
	require.Equal(t, w.chain[1].Hash, w.session.nextHash)
	require.Len(t, w.requests(), 1, "a moving trusted target must wait for the frozen walk")
}

func TestHeaderDiscoveryRetriesTransientSendError(t *testing.T) {
	w := newHeaderWalk(1)
	w.net.requestLedgerHeaderFromPeer = func(peer uint64, _ [32]byte, _ uint32, _ bool) error {
		if peer == 7 {
			return errors.New("temporary overlay failure")
		}
		return nil
	}
	require.True(t, w.start(1, 7))
	require.Len(t, w.requests(), 2)
	require.Equal(t, uint64(7), w.requests()[0].peer)
	require.Equal(t, uint64(8), w.requests()[1].peer)
	require.True(t, w.session.pending)
	require.Equal(t, uint64(8), w.session.peerID)
}

func TestHeaderDiscoveryTickRotatesPeerAndHonorsDeadline(t *testing.T) {
	for _, tc := range []struct {
		after    time.Duration
		requests int
		terminal bool
	}{
		{after: headerDiscoveryRetryInterval, requests: 2},
		{after: headerDiscoveryDeadline, requests: 1, terminal: true},
	} {
		w := newHeaderWalk(1)
		require.True(t, w.start(1, 7))
		w.Tick(time.Now().Add(tc.after))
		require.Len(t, w.requests(), tc.requests, tc.after)
		require.Equal(t, tc.terminal, w.session.terminal, tc.after)
		if !tc.terminal {
			require.Equal(t, uint64(8), w.requests()[1].peer)
			require.Contains(t, w.session.excludedPeers, uint64(7))
		}
	}
}

func TestHeaderDiscoveryRejectsReplyAfterDeadline(t *testing.T) {
	w := newHeaderWalk(1)
	require.True(t, w.start(1, 7))
	w.session.deadline = time.Now().Add(-time.Second)
	require.True(t, w.replyLink(7, 1))
	require.False(t, w.published(1), "a reply arriving after the session deadline must not publish")
	require.True(t, w.session.terminal)
}

func TestHeaderDiscoveryWrongEmbeddedSequenceIsConflict(t *testing.T) {
	w := newHeaderWalk(1)
	wrong := w.chain[1]
	wrong.LedgerIndex--
	wrong.Hash = header.CalculateHash(wrong)
	w.chain[1].Hash = wrong.Hash
	require.True(t, w.start(1, 7))
	require.True(t, w.reply(7, w.chain[1].LedgerIndex, wrong))
	require.Empty(t, w.net.calls("IncPeerBadData"), "authentic wrong-sequence ancestry is a branch conflict")
	require.Len(t, w.requests(), 1)
	require.True(t, w.session.terminal)
	require.False(t, w.published(1))
}

func TestHeaderDiscoveryPublishesNoPrefixAfterLateConflict(t *testing.T) {
	w := newHeaderWalk(2)
	require.True(t, w.start(2, 7))
	require.True(t, w.replyLink(7, 2))
	buffered := w.session.headers[w.chain[2].LedgerIndex]
	buffered.ParentHash = [32]byte{0x99}
	w.session.headers[w.chain[2].LedgerIndex] = buffered

	// The final reply completes the walk, but the buffered successor now
	// describes a conflicting branch, so nothing may be published.
	require.True(t, w.replyLink(7, 1))
	require.False(t, w.published(1))
	require.False(t, w.published(2))
	require.True(t, w.session.terminal)
}

func TestHeaderDiscoveryDropsOutOfOrderPeerReply(t *testing.T) {
	w := newHeaderWalk(1)
	require.True(t, w.start(1, 7))
	// The request is bound to peer 7; a valid header from peer 8 must not
	// advance or retry the walk.
	w.replyLink(8, 1)
	require.Len(t, w.requests(), 1)
	require.False(t, w.published(1))
	require.True(t, w.replyLink(7, 1))
	require.True(t, w.published(1))
}

func TestHeaderDiscoveryIgnoresDuplicatePriorReply(t *testing.T) {
	w := newHeaderWalk(2)
	require.True(t, w.start(2, 7))
	require.True(t, w.replyLink(7, 2))
	require.Len(t, w.requests(), 2)
	// Header replies carry no request ID; a delayed duplicate of the previous
	// step must not poison the peer or restart the current request.
	require.True(t, w.replyLink(7, 2))
	require.Len(t, w.requests(), 2)
	require.Empty(t, w.net.calls("IncPeerBadData"))
	require.True(t, w.replyLink(7, 1))
	entry, known := w.view.SeqHash(w.chain[1].LedgerIndex)
	require.True(t, known)
	require.Equal(t, w.chain[1].Hash, entry.hash)
}

func TestHeaderDiscoveryCancellationDoesNotPublishStaleReply(t *testing.T) {
	w := newHeaderWalk(1)
	require.True(t, w.start(1, 7))
	w.Cancel()
	require.True(t, w.replyLink(7, 1))
	require.False(t, w.published(1), "canceled generation must not commit a stale header")
}

func TestHeaderDiscoveryRepairBudgetCannotBeResetByMovingTarget(t *testing.T) {
	w := newHeaderWalk(2)
	require.True(t, w.start(1, 7))
	for round := 0; round <= headerDiscoveryMaxRepairs; round++ {
		w.session.deadline = time.Now().Add(-time.Second)
		w.Tick(time.Now())
		require.True(t, w.session.terminal)
		if round == headerDiscoveryMaxRepairs {
			require.True(t, w.session.repairAfter.IsZero())
			require.False(t, w.start(2, 8))
			require.False(t, w.RepairPending(time.Now()))
			break
		}
		w.session.repairAfter = time.Now().Add(-time.Second)
		require.True(t, w.start(2, 8))
		require.Equal(t, w.chain[1].Hash, w.session.targetHash)
	}
	require.Len(t, w.requests(), 1+headerDiscoveryMaxRepairs)
}

func TestHeaderDiscoveryConflictDoesNotReceiveRepairBudget(t *testing.T) {
	w := newHeaderWalk(1)
	require.True(t, w.start(1, 7))
	w.fail(w.session.generation, errHeaderDiscoveryConflict, 7, errHeaderDiscoveryConflict)
	require.True(t, w.session.repairAfter.IsZero())
	require.False(t, w.start(1, 7))
	require.False(t, w.RepairPending(time.Now()))
}
