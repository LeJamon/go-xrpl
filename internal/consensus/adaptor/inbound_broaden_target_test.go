package adaptor

import (
	"context"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPeerTargetRouter serves a fixed SelectLedgerPeers answer, so the broaden
// (issue #985 M2) and reply-targeting (M3) paths can be pinned.
func newPeerTargetRouter(t *testing.T, selected ...uint64) *routerFixture {
	t.Helper()
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	f.net.selectLedgerPeers = func([32]byte, uint32, []uint64, int) []uint64 {
		return slices.Clone(selected)
	}
	return f
}

func lastPeerSelection(t *testing.T, net *fakeNetwork) netCall {
	t.Helper()
	calls := net.calls("SelectLedgerPeers")
	require.NotEmpty(t, calls)
	return calls[len(calls)-1]
}

func stateNodePeers(net *fakeNetwork) []uint64 {
	calls := net.calls("RequestStateNodes")
	peers := make([]uint64, 0, len(calls))
	for _, c := range calls {
		peers = append(peers, c.peer)
	}
	return peers
}

// TestBroadenAcquisitionPeers_AddsMultiple pins issue #985 M2: a no-progress
// broaden adds every fresh peer SelectLedgerPeers returns (mirroring rippled's
// peerCountAdd), excluding the acquisition's current set, instead of one.
func TestBroadenAcquisitionPeers_AddsMultiple(t *testing.T) {
	f := newPeerTargetRouter(t, 8, 9, 10)
	router := f.router

	il := inbound.New([32]byte{0xAB}, 42, 7, serveTestLogger())
	router.catchupReplay.broadenAcquisitionPeers(il)

	assert.ElementsMatch(t, []uint64{7, 8, 9, 10}, il.Peers(),
		"broaden must add all peers SelectLedgerPeers returned")
	selection := lastPeerSelection(t, f.net)
	assert.Equal(t, []uint64{7}, selection.peers,
		"the current source set must be excluded from selection")
	assert.Equal(t, acquisitionPeerBroaden, selection.max)
}

func TestBroadenAcquisitionPeers_SeedsFiveWhenPeerless(t *testing.T) {
	f := newPeerTargetRouter(t, 8, 9, 10, 11, 12)
	router := f.router
	il := inbound.New([32]byte{0xAC}, 42, 0, serveTestLogger())

	router.catchupReplay.broadenAcquisitionPeers(il)

	assert.ElementsMatch(t, []uint64{8, 9, 10, 11, 12}, il.Peers())
	selection := lastPeerSelection(t, f.net)
	assert.Empty(t, selection.peers)
	assert.Equal(t, acquisitionPeerStart, selection.max)
}

// TestRequestMissingAcquisitionNodes_ReplyTargetsReplier pins issue #985 M3: on
// a reply the re-request goes to just the replying peer (rippled trigger(peer)),
// while the no-progress timeout path (target 0) fans out to the whole set.
func TestRequestMissingAcquisitionNodes_ReplyTargetsReplier(t *testing.T) {
	f := newPeerTargetRouter(t)
	router, svc := f.router, f.svc

	l := svc.GetClosedLedger()
	require.NotNil(t, l)
	il := inbound.New(l.Hash(), l.Sequence(), 7, serveTestLogger())
	require.NoError(t, il.GotBase(router.buildLedgerBaseNodes(context.Background(), l)))
	require.NotEmpty(t, il.NeedsMissingNodeIDs(), "acquisition must have outstanding state nodes")
	il.AddPeer(8)
	il.AddPeer(9)

	// Reply path: target the replier only.
	router.catchupReplay.requestMissingAcquisitionNodes(il, 9)
	assert.Equal(t, []uint64{9}, stateNodePeers(f.net),
		"a reply must re-request from only the peer that answered")

	// Timeout path: fan out to the whole broadened set.
	f.net.reset()
	router.catchupReplay.requestMissingAcquisitionNodes(il, 0)
	assert.ElementsMatch(t, []uint64{7, 8, 9}, stateNodePeers(f.net),
		"the no-progress path must fan out to every source peer")
}
