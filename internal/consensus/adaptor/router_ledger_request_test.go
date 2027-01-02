package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRouter_RequestLedger_TriggersGenericAcquisition covers the ledger_request
// coordinator: with a connected peer, a request for a missing ledger selects
// that peer, issues a base fetch, registers a ReasonGeneric acquisition, and
// reports the in-flight snapshot. A repeat request joins the same acquisition.
func TestRouter_RequestLedger_TriggersGenericAcquisition(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	closed := f.svc.GetClosedLedger()
	require.NotNil(t, closed)

	// Register a peer reporting our own tip — matching hash means no catch-up
	// acquisition fires on its own, so any later base request is ours.
	r.handleMessage(statusChangeMessage(t, peermanagement.PeerID(7), closed.Sequence(), closed.Hash()))
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))

	var target [32]byte
	target[0] = 0x42

	snap, started, reference := r.RequestLedger(target, 0)
	require.True(t, started)
	require.False(t, reference, "a by-hash request acquires the target itself, not a reference ledger")
	require.NotNil(t, snap)
	assert.Equal(t, false, snap["have_header"])

	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 1, "exactly one base fetch must be issued")
	assert.Equal(t, target, calls[0].hash)
	assert.Equal(t, uint64(7), calls[0].peer)

	il := r.catchupReplay.registry.Find(target)
	require.NotNil(t, il, "the acquisition must be registered")
	assert.Equal(t, inbound.ReasonGeneric, il.Reason())

	// A later sequence-addressed request joins the hash-only acquisition; it
	// updates the sequence without issuing a duplicate fetch.
	_, started2, _ := r.RequestLedger(target, 42)
	assert.True(t, started2)
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1, "repeat request must not re-issue the fetch")
	il = r.catchupReplay.registry.Find(target)
	require.NotNil(t, il)
	assert.Equal(t, uint32(42), il.Seq())
	assert.Contains(t, r.catchupReplay.FetchInfo(), "42")
}

func TestRouter_RequestLedgerInitialPeers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		peers []uint64
		want  int
	}{
		{"two peers", []uint64{7, 8}, 2},
		{"six peers", []uint64{7, 8, 9, 10, 11, 12}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport())
			f.net.selectLedgerPeers = ledgerPeers(tc.peers...)
			hash := [32]byte{0x45}
			initial, ok, _ := f.router.RequestLedger(hash, 0)
			require.True(t, ok)
			require.Equal(t, tc.want, initial["peers"])
			joined, ok, _ := f.router.RequestLedger(hash, 42)
			require.True(t, ok)
			require.Equal(t, initial, joined)

			calls := f.net.calls("RequestLedgerBaseFromPeer")
			require.Len(t, calls, tc.want)
			for i, call := range calls {
				require.Equal(t, tc.peers[i], call.peer)
				require.Equal(t, hash, call.hash)
				require.Zero(t, call.seq)
			}
		})
	}
}

func TestRouter_RequestLedgerZeroHash(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	f.net.selectLedgerPeers = ledgerPeers(7)
	var zero [32]byte
	progress, ok, reference := f.router.RequestLedger(zero, 0)
	require.True(t, ok)
	require.False(t, reference)
	require.Equal(t, protocol.Hash256Hex(zero), progress["hash"])
	require.Equal(t, progress, f.router.FetchInfo()[protocol.Hash256Hex(zero)])

	tip := f.svc.GetValidatedLedger()
	require.NotNil(t, tip)
	resolved, ok, reference := f.router.RequestLedger(zero, tip.Sequence())
	require.True(t, ok)
	require.False(t, reference)
	require.Equal(t, protocol.Hash256Hex(tip.Hash()), resolved["hash"])
	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 2)
	require.Equal(t, zero, calls[0].hash)
	require.Equal(t, tip.Hash(), calls[1].hash)
}

func TestRouter_RequestLedgerExplicitRequestsBelowOnlineFloor(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withFloor(stubFloor(100)))
	rootHash, rootData, _ := buildSelfHealSourceState(t)
	for _, tc := range []struct {
		seq    uint32
		byHash bool
	}{{50, true}, {51, false}} {
		hdr := header.LedgerHeader{CloseTimeResolution: 10, LedgerIndex: tc.seq, AccountHash: rootHash}
		data := header.AddRaw(hdr, false)
		hash := sha512half.Sum(protocol.HashPrefixLedgerMaster().Bytes(), data)
		if tc.byHash {
			_, ok, _ := f.router.RequestLedger(hash, 0)
			require.True(t, ok)
		} else {
			_, progress, err := f.router.AcquireLedger(hash, tc.seq, func(*inbound.Ledger) (*ledger.Ledger, error) { return nil, nil })
			require.NoError(t, err)
			require.NotNil(t, progress)
		}
		il := f.router.catchupReplay.registry.Find(hash)
		require.NotNil(t, il)
		require.NoError(t, il.GotBase([]message.LedgerNode{{NodeData: data}, {NodeData: rootData}}))
		require.Equal(t, tc.seq, il.Seq())
	}
}

func TestRouter_RequestLedgerRetryUsesJoinedSequenceOnWire(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	closed := f.svc.GetClosedLedger()
	require.NotNil(t, closed)
	r.handleMessage(statusChangeMessage(t, peermanagement.PeerID(7), closed.Sequence(), closed.Hash()))

	var target [32]byte
	target[0] = 0x43
	_, started, _ := r.RequestLedger(target, 0)
	require.True(t, started)
	il := r.catchupReplay.registry.Find(target)
	require.NotNil(t, il)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1, "initial hash-only request must be sent once")

	_, joined, _ := r.RequestLedger(target, 42)
	require.True(t, joined)
	require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1, "joining with a sequence must not issue a duplicate initial fetch")
	assert.Equal(t, uint32(42), il.Seq())

	r.catchupReplay.requestAcquisitionBase(il)
	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 2, "retry must issue one base request")
	assert.Equal(t, target, calls[1].hash)
	assert.Equal(t, uint32(42), calls[1].seq)
}

func TestStartGenericAcquisitionStoppedTrackerReturnsNoSnapshot(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router
	closed := f.svc.GetClosedLedger()
	require.NotNil(t, closed)
	r.handleMessage(statusChangeMessage(t, peermanagement.PeerID(7), closed.Sequence(), closed.Hash()))
	r.catchupReplay.registry.Stop()

	var target [32]byte
	target[0] = 0x44
	snapshot, ok := r.catchupReplay.admission.startGenericAcquisition(target, closed.Sequence())
	assert.False(t, ok)
	assert.Nil(t, snapshot)
}

func TestRouter_RequestLedger_PeerlessAcquisitionRetriesWhenPeerConnects(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	r := f.router

	var target [32]byte
	target[0] = 0x99

	snap, started, _ := r.RequestLedger(target, 0)
	require.True(t, started)
	require.Equal(t, map[string]any{
		"hash": protocol.Hash256Hex(target), "have_header": false, "peers": 0, "timeouts": 0,
	}, snap)
	require.Equal(t, snap, r.FetchInfo()[protocol.Hash256Hex(target)])
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	il := r.catchupReplay.registry.Find(target)
	require.NotNil(t, il)

	trackCatchupPeer(r, 7, 1)
	r.catchupReplay.escalateAcquisition(il)
	snap, started, reference := r.RequestLedger(target, 0)
	require.True(t, started)
	require.False(t, reference)
	require.Equal(t, 1, snap["peers"])

	calls := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, calls, 1)
	assert.Equal(t, uint64(7), calls[0].peer)
	require.Same(t, il, r.catchupReplay.registry.Find(target))
	assert.Equal(t, []uint64{7}, il.Peers())
}

func TestGenericAcquisitionJoinedByConsensusNotifiesExactTarget(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withReplaySupport(), withEngine(engine))
	r, svc := f.router, f.svc
	rootHash, rootData, wire := buildSelfHealSourceState(t)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	hdr := header.LedgerHeader{
		CloseTimeResolution: 10,
		LedgerIndex:         closed.Sequence() + 10,
		ParentHash:          closed.Hash(),
		AccountHash:         rootHash,
	}
	headerData := header.AddRaw(hdr, false)
	target := sha512half.Sum(protocol.HashPrefixLedgerMaster().Bytes(), headerData)
	acquired := inbound.NewGeneric(target, hdr.LedgerIndex, 7, serveTestLogger())
	require.NoError(t, acquired.GotBase([]message.LedgerNode{
		{NodeData: headerData},
		{NodeData: rootData},
	}))
	require.NoError(t, acquired.GotStateNodes(wire))
	acquired.CollectMissingRequest(false)
	require.True(t, acquired.IsComplete())
	r.catchupReplay.registry.Track(acquired)
	r.catchupReplay.recovery.consensus = consensusRecovery{targetHash: target, stepHash: target}

	r.catchupReplay.completeInboundLedger(acquired)

	require.Equal(t, []consensus.LedgerID{consensus.LedgerID(target)}, engine.getLedgers())
	require.Equal(t, consensusRecovery{anchorHash: target, anchorSeq: hdr.LedgerIndex}, r.catchupReplay.recovery.consensus)
}
