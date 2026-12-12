package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRouter_HandleMessage_RecoversHandlerPanic proves the dispatch boundary
// swallows a panic reachable from a peer frame instead of taking down the
// process, and charges the sender for bad data. Without the recover, a single
// malformed frame would be a network-wide crash vector.
func TestRouter_HandleMessage_RecoversHandlerPanic(t *testing.T) {
	engine := &mockEngine{onProposal: func(*consensus.Proposal, uint64) error {
		panic("simulated handler panic from a crafted frame")
	}}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport(), withUNL())

	proposeSet := &message.ProposeSet{
		ProposeSeq:     1,
		CurrentTxHash:  make([]byte, 32),
		NodePubKey:     make([]byte, 33),
		CloseTime:      timeToXrplEpoch(time.Unix(1_700_000_000, 0)),
		Signature:      make([]byte, signatureMinLen),
		PreviousLedger: make([]byte, 32),
	}
	proposeSet.NodePubKey[0] = 0x02 // valid compressed key prefix

	require.NotPanics(t, func() {
		f.router.handleMessage(&peermanagement.InboundMessage{
			PeerID:  9,
			Type:    message.TypeProposeLedger,
			Payload: encodePayload(t, proposeSet),
		})
	}, "a panic from a frame handler must be recovered at the dispatch boundary")

	calls := f.net.calls("IncPeerBadData")
	require.Len(t, calls, 1, "a recovered frame panic must charge the sender exactly once")
	assert.Equal(t, uint64(9), calls[0].peer)
	assert.Equal(t, "panic-dispatch", calls[0].reason)
}

// TestRouter_RecoverFrame_ChargesStageLabel pins the per-stage reason labels so
// the worker-pool boundaries (transaction / get_ledger), which run their
// handlers on separate goroutines, are attributed distinctly from the Run-loop
// dispatch boundary.
func TestRouter_RecoverFrame_ChargesStageLabel(t *testing.T) {
	for _, stage := range []string{"dispatch", "transaction", "get_ledger"} {
		t.Run(stage, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			msg := &peermanagement.InboundMessage{PeerID: 3, Type: message.TypeTransaction}

			require.NotPanics(t, func() {
				defer f.router.recoverFrame(msg, stage)
				panic("boom")
			})

			calls := f.net.calls("IncPeerBadData")
			require.Len(t, calls, 1)
			assert.Equal(t, uint64(3), calls[0].peer)
			assert.Equal(t, "panic-"+stage, calls[0].reason)
		})
	}
}
