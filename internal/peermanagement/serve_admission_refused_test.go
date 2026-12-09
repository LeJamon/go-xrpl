package peermanagement

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func TestSubmitServe_RefusedJobIsNotCharged(t *testing.T) {
	o := &Overlay{peers: make(map[PeerID]*Peer), events: make(chan Event, 8)}
	o.lifecycleState = overlayLifecycleStopping
	peer := newServeTestPeer(t, PeerID(402))
	charges := recordPeerCharges(peer)
	o.peers[peer.ID()] = peer

	ran := false
	accepted := o.submitServeForPeerOwned(peer.ID(), resource.FeeModerateBurdenPeer(),
		func(context.Context) { ran = true }, nil)

	require.False(t, accepted)
	require.False(t, ran)
	require.Equal(t, "[]", charges.String())
}
