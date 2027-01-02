package peermanagement

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/cluster"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeFetchPackProvider struct {
	objects []message.IndexedObject
	err     error
	gotHave [32]byte
	calls   int
}

func (f *fakeFetchPackProvider) GetReplayDeltaContext(_ context.Context, _ []byte) ([]byte, [][]byte, error) {
	return nil, nil, nil
}
func (f *fakeFetchPackProvider) GetProofPathContext(_ context.Context, _ []byte, _ []byte, _ message.LedgerMapType) ([]byte, [][]byte, error) {
	return nil, nil, nil
}
func (f *fakeFetchPackProvider) MakeFetchPackContext(_ context.Context, have [32]byte, _ int) ([]message.IndexedObject, error) {
	f.calls++
	f.gotHave = have
	return f.objects, f.err
}

func newFetchPackTestOverlay(t *testing.T, prov LedgerProvider) (*Overlay, *Peer) {
	t.Helper()
	id, err := NewIdentity()
	require.NoError(t, err)
	events := make(chan Event, 8)
	peer := NewPeer(PeerID(7), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	o := &Overlay{
		cfg:        Config{},
		peers:      map[PeerID]*Peer{peer.ID(): peer},
		events:     events,
		messages:   make(chan *InboundMessage, 8),
		ledgerData: make(chan *InboundMessage, 8),
		cluster:    cluster.New(),
		ledgerSync: newLedgerSyncHandler(events, prov, ledgerSyncHooks{chargePeer: func(_ PeerID, fee resource.Charge, reason string) {
			peer.Charge(fee, reason)
		}}),
	}
	return o, peer
}

// TestServeFetchPack_RepliesWithPack pins the serve path: an otFETCH_PACK
// request invokes the provider and ships a query=false reply carrying the pack.
func TestServeFetchPack_RepliesWithPack(t *testing.T) {
	prov := &fakeFetchPackProvider{objects: []message.IndexedObject{
		{Hash: bytes.Repeat([]byte{0xAB}, 32), Data: []byte{1, 2, 3}, LedgerSeq: 42},
		{Hash: bytes.Repeat([]byte{0xCD}, 32), Data: []byte{4, 5, 6}, LedgerSeq: 42},
	}}
	o, peer := newFetchPackTestOverlay(t, prov)

	haveHash := bytes.Repeat([]byte{0x11}, 32)
	payload, err := message.Encode(&message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: haveHash,
	})
	require.NoError(t, err)

	o.onMessageReceived(Event{
		PeerID:      peer.ID(),
		MessageType: message.TypeGetObjects,
		Payload:     payload,
	})

	require.Equal(t, 1, prov.calls, "MakeFetchPack must be invoked once")
	require.Equal(t, haveHash, prov.gotHave[:], "the have-hash must be forwarded to the provider")

	if frame, ok := takeOutboundFrame(peer); ok {
		require.GreaterOrEqual(t, len(frame), message.HeaderSizeUncompressed)
		msgType := (uint16(frame[4]) << 8) | uint16(frame[5])
		require.Equal(t, uint16(message.TypeGetObjects), msgType)
		decoded, err := message.Decode(message.TypeGetObjects, frame[message.HeaderSizeUncompressed:])
		require.NoError(t, err)
		gob, ok := decoded.(*message.GetObjectByHash)
		require.True(t, ok)
		assert.False(t, gob.Query, "reply must be query=false")
		assert.Equal(t, message.ObjectTypeFetchPack, gob.ObjType)
		assert.Equal(t, haveHash, gob.LedgerHash)
		assert.Len(t, gob.Objects, 2)
	} else {
		t.Fatal("no fetch-pack reply was sent to the peer")
	}
}

// TestServeFetchPack_EmptyPackNoReply: an empty pack (unknown ledger) yields no
// reply, but the valid request still incurs the heavy-burden and no-reply
// charges after the provider reports that it is unavailable.
func TestServeFetchPack_EmptyPackNoReply(t *testing.T) {
	prov := &fakeFetchPackProvider{objects: nil}
	o, peer := newFetchPackTestOverlay(t, prov)
	var charges []resource.Charge
	o.ledgerSync.chargePeer = func(_ PeerID, fee resource.Charge, _ string) {
		charges = append(charges, fee)
	}

	payload, err := message.Encode(&message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: bytes.Repeat([]byte{0x22}, 32),
	})
	require.NoError(t, err)

	o.onMessageReceived(Event{
		PeerID:      peer.ID(),
		MessageType: message.TypeGetObjects,
		Payload:     payload,
	})

	require.Equal(t, 1, prov.calls)
	if _, ok := takeOutboundFrame(peer); ok {
		t.Fatal("an empty pack must not produce a reply")
	}
	assert.Equal(t, []resource.Charge{resource.FeeHeavyBurdenPeer(), resource.FeeRequestNoReply()}, charges,
		"an unavailable valid request must receive heavy and no-reply charges")
}

func TestServeFetchPack_TooEarlyAddsMalformedCharge(t *testing.T) {
	prov := &fakeFetchPackProvider{err: errors.Join(ErrFetchPackTooEarly)}
	o, peer := newFetchPackTestOverlay(t, prov)
	var charges []resource.Charge
	o.ledgerSync.chargePeer = func(_ PeerID, fee resource.Charge, _ string) {
		charges = append(charges, fee)
	}

	o.serveFetchPackContext(context.Background(), peer.ID(), &message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: bytes.Repeat([]byte{0x33}, 32),
	})

	require.Equal(t, 1, prov.calls)
	assert.Equal(t, []resource.Charge{resource.FeeHeavyBurdenPeer(), resource.FeeMalformedRequest()}, charges)
	if _, ok := takeOutboundFrame(peer); ok {
		t.Fatal("a too-early fetch pack must not produce a reply")
	}
}

func TestServeFetchPack_BusyProviderIsNotCharged(t *testing.T) {
	prov := &fakeFetchPackProvider{err: ErrFetchPackBusy}
	o, peer := newFetchPackTestOverlay(t, prov)
	var charges []resource.Charge
	o.ledgerSync.chargePeer = func(_ PeerID, fee resource.Charge, _ string) {
		charges = append(charges, fee)
	}

	o.serveFetchPackContext(context.Background(), peer.ID(), &message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: bytes.Repeat([]byte{0x44}, 32),
	})

	require.Equal(t, 1, prov.calls)
	assert.Empty(t, charges, "a busy fetch-pack provider must not incur heavy or no-reply charges")
	if _, ok := takeOutboundFrame(peer); ok {
		t.Fatal("a busy fetch pack must not produce a reply")
	}
}

// TestServeFetchPack_BadHashCharged: a malformed (non-32-byte) ledger hash is
// charged as bad data and never reaches the provider.
func TestServeFetchPack_BadHashCharged(t *testing.T) {
	prov := &fakeFetchPackProvider{}
	o, peer := newFetchPackTestOverlay(t, prov)

	payload, err := message.Encode(&message.GetObjectByHash{
		ObjType:    message.ObjectTypeFetchPack,
		Query:      true,
		LedgerHash: []byte{0x01, 0x02, 0x03},
	})
	require.NoError(t, err)

	o.onMessageReceived(Event{
		PeerID:      peer.ID(),
		MessageType: message.TypeGetObjects,
		Payload:     payload,
	})

	assert.Zero(t, prov.calls, "a malformed hash must not reach the provider")
	assert.NotZero(t, peer.BadDataCount(), "a malformed fetch-pack hash must be charged")
}

func TestHandleGetObjects_ExplicitEmptyGenericLedgerHashCharged(t *testing.T) {
	o, peer := newFetchPackTestOverlay(t, &fakeFetchPackProvider{})
	payload, err := message.Encode(&message.GetObjectByHash{
		ObjType:    message.ObjectTypeLedger,
		Query:      true,
		LedgerHash: []byte{},
	})
	require.NoError(t, err)

	o.onMessageReceived(Event{
		PeerID:      peer.ID(),
		MessageType: message.TypeGetObjects,
		Payload:     payload,
	})

	assert.NotZero(t, peer.BadDataCount())
}

// TestHandleGetObjects_FetchPackReplyForwardedToRouter: a query=false
// fetch-pack reply is forwarded to the overlay→router channel for consumption.
func TestHandleGetObjects_FetchPackReplyForwardedToRouter(t *testing.T) {
	o, peer := newFetchPackTestOverlay(t, &fakeFetchPackProvider{})

	payload, err := message.Encode(&message.GetObjectByHash{
		ObjType: message.ObjectTypeFetchPack,
		Query:   false,
		Objects: []message.IndexedObject{{Hash: bytes.Repeat([]byte{0x01}, 32), Data: []byte{0x09}}},
	})
	require.NoError(t, err)

	o.onMessageReceived(Event{
		PeerID:      peer.ID(),
		MessageType: message.TypeGetObjects,
		Payload:     payload,
	})

	select {
	case got := <-o.ledgerData:
		assert.Equal(t, message.TypeGetObjects, got.Type)
		assert.Equal(t, peer.ID(), got.PeerID)
	default:
		t.Fatal("fetch-pack reply was not forwarded to the router channel")
	}
}

func TestHandleGetObjects_OtherReplyIsCharged(t *testing.T) {
	o, peer := newFetchPackTestOverlay(t, &fakeFetchPackProvider{})
	charges := recordPeerCharges(peer)
	payload, err := message.Encode(&message.GetObjectByHash{
		ObjType: message.ObjectTypeTransactions,
		Query:   false,
		Objects: []message.IndexedObject{{Hash: bytes.Repeat([]byte{0x02}, 32), Data: []byte{0x09}}},
	})
	require.NoError(t, err)

	o.onMessageReceived(Event{
		PeerID:      peer.ID(),
		MessageType: message.TypeGetObjects,
		Payload:     payload,
	})

	assert.Contains(t, charges.String(), "useless data ($150)")
}
