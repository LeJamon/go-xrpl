package peermanagement

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func fillSquelchTable(p *Peer) {
	p.squelchMu.Lock()
	defer p.squelchMu.Unlock()
	for i := range maxSquelchesPerPeer {
		p.squelchMap[fmt.Sprintf("active-key-%04d", i)] = time.Now().Add(time.Hour)
	}
}

func TestPeerAddSquelch_FullTableIsNotCharged(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	peer := NewPeer(PeerID(31), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	fillSquelchTable(peer)

	validator := make([]byte, 33)
	validator[0] = 0x02
	require.False(t, peer.AddSquelch(validator, MinUnsquelchExpire))
	require.Zero(t, peer.BadDataCount())
}

func TestPeerAddSquelch_ReclaimsExpiredSlot(t *testing.T) {
	peer := newServeTestPeer(t, 3)
	fillSquelchTable(peer)
	peer.squelchMap["active-key-0000"] = time.Now().Add(-time.Second)
	require.True(t, peer.AddSquelch([]byte("next"), MinUnsquelchExpire))
	require.NotContains(t, peer.squelchMap, "active-key-0000")
	require.Len(t, peer.squelchMap, maxSquelchesPerPeer)
}

func TestOverlay_InboundSquelch_FullTableIsNotCharged(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	o := &Overlay{peers: make(map[PeerID]*Peer), events: make(chan Event, 8)}
	peer := NewPeer(PeerID(32), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	o.peers[peer.ID()] = peer
	fillSquelchTable(peer)

	validator := make([]byte, 33)
	validator[0] = 0x02
	validator[32] = 1
	payload, err := message.Encode(&message.Squelch{
		Squelch:         true,
		ValidatorPubKey: validator,
		SquelchDuration: uint32(MinUnsquelchExpire / time.Second),
	})
	require.NoError(t, err)
	o.onMessageReceived(Event{PeerID: peer.ID(), MessageType: message.TypeSquelch, Payload: payload})

	require.True(t, peer.ExpireSquelch(validator))
	require.Zero(t, peer.BadDataCount())
}
