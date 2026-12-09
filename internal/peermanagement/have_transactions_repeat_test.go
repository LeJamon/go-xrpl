package peermanagement

import (
	"bytes"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func TestHandleHaveTransactions_RequestsRepeatedHashOnce(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	o := &Overlay{peers: make(map[PeerID]*Peer), events: make(chan Event, 8)}
	o.txRecordProvider = func([32]byte) (TxRecord, bool) { return TxRecord{}, false }
	peer := NewPeer(PeerID(23), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	o.peers[peer.ID()] = peer

	a := bytes.Repeat([]byte{0xA1}, 32)
	b := bytes.Repeat([]byte{0xB2}, 32)
	payload, err := message.Encode(&message.HaveTransactions{Hashes: [][]byte{a, b, a, a}})
	require.NoError(t, err)
	o.handleHaveTransactionsMessage(Event{PeerID: peer.ID(), MessageType: message.TypeHaveTransactions, Payload: payload})

	header, body, err := readTestFrame(bytes.NewReader(requireOutboundFrame(t, peer)))
	require.NoError(t, err)
	require.Equal(t, message.TypeGetObjects, header.MessageType)
	decoded, err := message.Decode(message.TypeGetObjects, body)
	require.NoError(t, err)
	req, ok := decoded.(*message.GetObjectByHash)
	require.True(t, ok)
	require.Len(t, req.Objects, 2)
	require.Equal(t, a, req.Objects[0].Hash)
	require.Equal(t, b, req.Objects[1].Hash)
}
