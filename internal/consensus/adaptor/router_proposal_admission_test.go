package adaptor

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouterProposalAdmissionDropsTrackingAndLoadTrafficBeforeEngine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tracking peermanagement.PeerTracking
		loaded   bool
		cluster  bool
		wantCall bool
	}{
		{name: "diverged peer", tracking: peermanagement.PeerTrackingDiverged},
		{name: "local load", loaded: true},
		{name: "loaded cluster peer", loaded: true, cluster: true, wantCall: true},
		{name: "diverged cluster peer", tracking: peermanagement.PeerTrackingDiverged, cluster: true},
		{name: "ordinary admission", tracking: peermanagement.PeerTrackingConverged, wantCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &mockEngine{}
			f := newRouterFixture(t, withEngine(engine))
			router, adaptor := f.router, f.adaptor
			key := make([]byte, 33)
			key[0] = 0x02
			if tc.cluster {
				overlay, err := peermanagement.New(peermanagement.WithDataDir(t.TempDir()))
				require.NoError(t, err)
				router.overlay = overlay
				require.True(t, overlay.Cluster().Update(key, "", 0, time.Now()))
			}
			router.setPeerSessionView(&validationPeerSessions{peers: []peermanagement.PeerInfo{{
				ID:             12,
				PublicKeyBytes: key,
				Tracking:       tc.tracking,
			}}})
			if tc.loaded {
				adaptor.LedgerService().FeeTrack().RaiseLocalFee()
				adaptor.LedgerService().FeeTrack().RaiseLocalFee()
			}

			proposeSet := makeValidProposeSet()
			proposeSet.NodePubKey = make([]byte, 33)
			proposeSet.NodePubKey[0] = 0x02
			router.handleProposal(&peermanagement.InboundMessage{
				PeerID:  12,
				Type:    message.TypeProposeLedger,
				Payload: encodePayload(t, proposeSet),
			})

			proposals := engine.getProposals()
			if tc.wantCall {
				require.Len(t, proposals, 1)
				return
			}
			assert.Empty(t, proposals, "tracking/load-shed proposal must not reach the engine")
		})
	}
}

func TestRouterProposalAdmissionSuppressesBeforeDrop(t *testing.T) {
	engine := &mockEngine{}
	router := newRouterFixture(t, withEngine(engine)).router
	router.setPeerSessionView(&validationPeerSessions{peers: []peermanagement.PeerInfo{{
		ID:       12,
		Tracking: peermanagement.PeerTrackingDiverged,
	}}})

	proposeSet := makeValidProposeSet()
	proposeSet.NodePubKey = make([]byte, 33)
	proposeSet.NodePubKey[0] = 0x02
	hash := hashProposalSuppression(proposalFromMessage(proposeSet))
	inbound := &peermanagement.InboundMessage{
		PeerID:  12,
		Type:    message.TypeProposeLedger,
		Payload: encodePayload(t, proposeSet),
	}
	router.handleProposal(inbound)

	assert.Empty(t, engine.getProposals())
	assert.True(t, router.messageSeen.seenRecently(hash),
		"a proposal shed after suppression must remain suppressed")

	router.handleProposal(inbound)
	assert.Empty(t, engine.getProposals(), "a suppressed proposal must not be retried")
}

func TestRouterProposalSignatureFailureChargesPeer(t *testing.T) {
	engine := &mockEngine{onProposal: func(*consensus.Proposal, uint64) error {
		return fmt.Errorf("%w: test verifier", consensus.ErrInvalidProposalSignature)
	}}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport(), withUNL())

	proposeSet := makeValidProposeSet()
	proposeSet.NodePubKey = make([]byte, 33)
	proposeSet.NodePubKey[0] = 0x02
	f.router.handleProposal(&peermanagement.InboundMessage{
		PeerID:  12,
		Type:    message.TypeProposeLedger,
		Payload: encodePayload(t, proposeSet),
	})

	calls := f.net.calls("IncPeerBadData")
	require.Len(t, calls, 1)
	assert.Equal(t, uint64(12), calls[0].peer)
	assert.Equal(t, "proposal-invalid-signature", calls[0].reason)
}
