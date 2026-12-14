package peermanagement

import (
	"bytes"
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

type countingLedgerProvider struct {
	fakeFetchPackProvider
	replayDeltas, proofPaths int
}

func (p *countingLedgerProvider) GetReplayDeltaContext(_ context.Context, _ []byte) ([]byte, [][]byte, error) {
	p.replayDeltas++
	return nil, nil, nil
}

func (p *countingLedgerProvider) GetProofPathContext(_ context.Context, _ []byte, _ []byte, _ message.LedgerMapType) ([]byte, [][]byte, error) {
	p.proofPaths++
	return nil, nil, nil
}

func fillSendQueueBytes(peer *Peer) {
	peer.outbound.mu.Lock()
	peer.outbound.logicalBytes = int64(relayedSendQueueByteThreshold)
	peer.outbound.mu.Unlock()
}

func TestSendQueueOverBytesHoldsBackServing(t *testing.T) {
	proofPath, err := message.Encode(&message.ProofPathRequest{
		Key:        bytes.Repeat([]byte{0x02}, 32),
		LedgerHash: bytes.Repeat([]byte{0x03}, 32),
		MapType:    message.LedgerMapAccountState,
	})
	require.NoError(t, err)
	replayDelta, err := message.Encode(&message.ReplayDeltaRequest{LedgerHash: bytes.Repeat([]byte{0x01}, 32)})
	require.NoError(t, err)
	fetchPack, err := message.Encode(&message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: bytes.Repeat([]byte{0x11}, 32),
	})
	require.NoError(t, err)

	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "over bytes"}[busy], func(t *testing.T) {
			provider := &countingLedgerProvider{}
			o, peer := newFetchPackTestOverlay(t, provider)
			charges := recordPeerCharges(peer)
			if busy {
				fillSendQueueBytes(peer)
			}
			require.Equal(t, busy, o.ShouldShedLedgerRequest(peer.ID(), false))

			o.dispatchProofPathRequest(Event{PeerID: peer.ID(), MessageType: message.TypeProofPathReq, Payload: proofPath})
			o.dispatchReplayDeltaRequest(Event{PeerID: peer.ID(), MessageType: message.TypeReplayDeltaReq, Payload: replayDelta})
			o.onMessageReceived(Event{PeerID: peer.ID(), MessageType: message.TypeGetObjects, Payload: fetchPack})

			if busy {
				require.Zero(t, provider.proofPaths)
				require.Zero(t, provider.replayDeltas)
				require.Zero(t, provider.calls)
				require.Contains(t, charges.String(), "proof path request")
				require.Contains(t, charges.String(), "replay delta request")
			} else {
				require.Equal(t, 1, provider.proofPaths)
				require.Equal(t, 1, provider.replayDeltas)
				require.Equal(t, 1, provider.calls)
			}
		})
	}
}

func TestServeJobRechecksSendQueueBytes(t *testing.T) {
	provider := &countingLedgerProvider{}
	o, peer := newFetchPackTestOverlay(t, provider)
	fillSendQueueBytes(peer)
	o.serveFetchPackContext(t.Context(), peer.ID(), &message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: bytes.Repeat([]byte{0x11}, 32),
	})
	require.Zero(t, provider.calls)
}

func TestTransactionJobChargesTooManyHashesBeforeBusyCheck(t *testing.T) {
	o, peer := newFetchPackTestOverlay(t, &countingLedgerProvider{})
	charges := recordPeerCharges(peer)
	fillSendQueueBytes(peer)
	o.serveDoTransactionsContext(t.Context(), peer.ID(), &message.GetObjectByHash{
		ObjType: message.ObjectTypeTransactions,
		Query:   true,
		Objects: make([]message.IndexedObject, peerTxQueueMax+1),
	})
	require.Contains(t, charges.String(), "get-objects-txn-too-big")
}
