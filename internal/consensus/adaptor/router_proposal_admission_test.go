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

func TestQueuedProposalKeepsReceiptTime(t *testing.T) {
	engine := &mockEngine{}
	f := newRouterFixture(t, withEngine(engine))
	received := time.Unix(1_750_000_000, 800_000_000)
	position := makeValidProposeSet()
	position.NodePubKey = make([]byte, 33)
	position.NodePubKey[0] = 0x02
	f.adaptor.closeOffsetNs.Store(int64(time.Second))
	f.router.handleProposal(&peermanagement.InboundMessage{
		PeerID: 12, Type: message.TypeProposeLedger, ReceivedAt: received,
		ProposalTime: received.Add(-2 * time.Second),
		Payload:      encodePayload(t, position),
	})
	proposals := engine.getProposals()
	require.Len(t, proposals, 1)
	require.Equal(t, received.Truncate(time.Second).Add(-2*time.Second), proposals[0].Timestamp)
}

func TestRouterProposalReceiptTime(t *testing.T) {
	engine := &mockEngine{}
	f := newRouterFixture(t, withEngine(engine))
	f.adaptor.closeOffsetNs.Store(int64(3 * time.Second))
	received := time.Unix(1_750_000_000, 800_000_000)
	position := makeValidProposeSet()
	position.NodePubKey = make([]byte, 33)
	position.NodePubKey[0] = 0x02
	f.router.handleProposal(&peermanagement.InboundMessage{
		PeerID: 12, Type: message.TypeProposeLedger, ReceivedAt: received,
		Payload: encodePayload(t, position),
	})
	proposals := engine.getProposals()
	require.Len(t, proposals, 1)
	require.Equal(t, received.Truncate(time.Second).Add(3*time.Second), proposals[0].Timestamp)
}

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
			key := make([]byte, 33)
			key[0] = 0x02
			f := newRouterFixture(t, withEngine(engine), withPeerSessions(&validationPeerSessions{peers: []peermanagement.PeerInfo{{
				ID:             12,
				PublicKeyBytes: key,
				Tracking:       tc.tracking,
			}}}))
			router, adaptor := f.router, f.adaptor
			if tc.cluster {
				overlay, err := peermanagement.New(peermanagement.WithDataDir(t.TempDir()))
				require.NoError(t, err)
				router.overlay = overlay
				require.True(t, overlay.Cluster().Update(key, "", 0, time.Now()))
			}
			if tc.loaded {
				adaptor.ledgerService.FeeTrack().RaiseLocalFee()
				adaptor.ledgerService.FeeTrack().RaiseLocalFee()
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
	router := newRouterFixture(t, withEngine(engine), withPeerSessions(&validationPeerSessions{peers: []peermanagement.PeerInfo{{
		ID:       12,
		Tracking: peermanagement.PeerTrackingDiverged,
	}}})).router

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
