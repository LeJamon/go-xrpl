package peermanagement

import (
	"bytes"
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func TestSubmitServe_RefusedJobIsNotCharged(t *testing.T) {
	for _, state := range []overlayLifecycleState{overlayLifecycleStopping, overlayLifecycleRunning} {
		o := &Overlay{peers: make(map[PeerID]*Peer), lifecycleState: state}
		o.serveScheduler = NewServeScheduler(t.Context(), ServeSchedulerConfig{})
		t.Cleanup(o.serveScheduler.Close)
		if state == overlayLifecycleRunning {
			o.serveScheduler.Close()
		}
		peer := newServeTestPeer(t, PeerID(402))
		charges := recordPeerCharges(peer)
		o.peers[peer.ID()] = peer

		ran := false
		accepted := o.submitServeForPeerOwned(Event{PeerID: peer.ID()}, resource.FeeModerateBurdenPeer(),
			func(context.Context) { ran = true }, nil)
		require.False(t, accepted)
		require.False(t, ran)
		require.Equal(t, "[]", charges.String())
	}
}

func TestReplayRequestFeeOnShutdown(t *testing.T) {
	provider := &countingLedgerProvider{}
	o, peer := newFetchPackTestOverlay(t, provider)
	o.lifecycleState = overlayLifecycleStopping
	peer.capabilities = NewPeerCapabilities()
	peer.capabilities.Features.Enable(FeatureLedgerReplay)
	hash := bytes.Repeat([]byte{1}, 32)
	proof, err := message.Encode(&message.ProofPathRequest{LedgerHash: hash, Key: hash, MapType: message.LedgerMapAccountState})
	require.NoError(t, err)
	delta, err := message.Encode(&message.ReplayDeltaRequest{LedgerHash: hash})
	require.NoError(t, err)
	for _, tc := range []struct {
		kind    message.MessageType
		payload []byte
		reason  string
	}{
		{message.TypeProofPathReq, proof, "proof path request"},
		{message.TypeReplayDeltaReq, delta, "replay delta request"},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			charges := recordPeerCharges(peer)
			o.onMessageReceived(Event{PeerID: peer.ID(), MessageType: tc.kind, Payload: tc.payload})
			require.Equal(t, "["+resource.FeeModerateBurdenPeer().String()+"("+tc.kind.String()+" "+tc.reason+")]", charges.String())
		})
	}
	require.Zero(t, provider.proofPaths)
	require.Zero(t, provider.replayDeltas)
}
