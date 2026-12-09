package adaptor

import (
	"bytes"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

type ledgerReplyChargeRecorder struct {
	*fakeNetwork
	charges       []resource.Charge
	chargedPeers  []uint64
	reasons       []string
	servedRelayed []resource.Charge
}

func (s *ledgerReplyChargeRecorder) ChargePeer(peer uint64, fee resource.Charge, reason string) {
	s.chargedPeers = append(s.chargedPeers, peer)
	s.charges = append(s.charges, fee)
	s.reasons = append(s.reasons, reason)
}

func (s *ledgerReplyChargeRecorder) RecordServedRelayedReply(_ uint64, fee resource.Charge) {
	s.servedRelayed = append(s.servedRelayed, fee)
}

type relayAccountingChargeRecorder struct {
	*ledgerReplyChargeRecorder
}

func (s *relayAccountingChargeRecorder) PeerWithLedgerForRelay([32]byte, uint32, uint64, uint64) (uint64, bool) {
	return 0, false
}

func (s *relayAccountingChargeRecorder) PeerWithTxSetForRelay([32]byte, uint64, uint64) (uint64, bool) {
	return 0, false
}

func (s *relayAccountingChargeRecorder) AddRelayedRequest(uint64, uint64, [32]byte, message.LedgerInfoType, resource.Charge) bool {
	return true
}

func (s *relayAccountingChargeRecorder) CancelRelayedRequest(uint64, uint64, [32]byte, message.LedgerInfoType) {
}

func (s *relayAccountingChargeRecorder) TakeRelayedRequest(uint64, uint64, [32]byte, message.LedgerInfoType, int) peermanagement.RelayedRequestAnswer {
	return peermanagement.RelayedRequestAwaited
}

func (s *relayAccountingChargeRecorder) AdmitRelayedRequest(uint64, resource.Charge) bool {
	return true
}

func (s *relayAccountingChargeRecorder) HasRelayedAllowance(uint64) bool { return true }

func TestRouter_SendLedgerResponseChargesSerializedReply(t *testing.T) {
	charged := &ledgerReplyChargeRecorder{}
	f := newRouterFixture(t, withUNL(), withNetwork(func(n *routerNetworkConfig) { n.serve = charged }))
	charged.fakeNetwork = f.net
	r := f.router

	resp := &message.LedgerData{
		LedgerHash: bytes.Repeat([]byte{0xAB}, 32),
		InfoType:   message.LedgerInfoBase,
		Nodes: []message.LedgerNode{{
			NodeData: bytes.Repeat([]byte{0xCD}, (1<<20)+4096),
		}},
	}

	require.True(t, r.sendLedgerResponse(t.Context(), testLedgerServeWorkspace(), 7, resp))
	frames := f.net.calls("SendToPeer")
	require.Len(t, frames, 1)
	require.Len(t, charged.charges, 1)
	require.Equal(t, resource.ReplyBytesFee(len(frames[0].frame)).Cost(), charged.charges[0].Cost())
	require.Equal(t, "TMGetLedger: reply size", charged.reasons[0])
}

func TestRouter_SendLedgerResponseRecordsRelayedReplyBalance(t *testing.T) {
	charged := &ledgerReplyChargeRecorder{}
	f := newRouterFixture(t, withUNL(), withNetwork(func(n *routerNetworkConfig) { n.serve = charged }))
	charged.fakeNetwork = f.net
	r := f.router

	resp := &message.LedgerData{
		LedgerHash:       bytes.Repeat([]byte{0xAB}, 32),
		InfoType:         message.LedgerInfoBase,
		RequestCookie:    11,
		RequestCookieSet: true,
		Nodes: []message.LedgerNode{{
			NodeData: bytes.Repeat([]byte{0xCD}, (1<<20)+4096),
		}},
	}

	require.True(t, r.sendLedgerResponse(t.Context(), testLedgerServeWorkspace(), 7, resp))
	frames := f.net.calls("SendToPeer")
	require.Len(t, frames, 1)
	require.Len(t, charged.charges, 1)
	require.Len(t, charged.servedRelayed, 1)
	require.Equal(t, charged.charges[0].Cost(), charged.servedRelayed[0].Cost())
	require.Equal(t, "TMGetLedger: relayed reply size", charged.reasons[0])
}

func TestRouter_RelayedLedgerDataChargesForwardedReply(t *testing.T) {
	charged := &relayAccountingChargeRecorder{ledgerReplyChargeRecorder: &ledgerReplyChargeRecorder{}}
	f := newRouterFixture(t, withUNL(), withNetwork(func(n *routerNetworkConfig) { n.serve = charged }))
	charged.fakeNetwork = f.net
	r := f.router
	data := &message.LedgerData{
		LedgerHash:       bytes.Repeat([]byte{0xAB}, 32),
		InfoType:         message.LedgerInfoBase,
		RequestCookie:    11,
		RequestCookieSet: true,
		Nodes:            []message.LedgerNode{{NodeData: make([]byte, 1<<20)}},
	}
	// Input can contain fields discarded by the decoder.
	owner := &peermanagement.InboundMessage{Payload: make([]byte, maxRelayedLedgerReplyBytes+1)}

	r.routeRelayedLedgerData(data, 7, owner)
	frames := f.net.calls("SendToPeer")
	require.Len(t, frames, 1)
	require.Equal(t, []uint64{11}, charged.chargedPeers)
	require.Equal(t, resource.ReplyBytesFee(len(frames[0].frame)).Cost(), charged.charges[0].Cost())
	require.Equal(t, "TMLedgerData: relayed reply", charged.reasons[0])

	data.Nodes[0].NodeData = owner.Payload
	r.routeRelayedLedgerData(data, 7, owner)
	require.Len(t, f.net.calls("SendToPeer"), 1)
	require.Equal(t, []uint64{11, 11}, charged.chargedPeers)
	require.Equal(t, resource.ReplyBytesFee(ledgerServeReplyBytes).Cost(), charged.charges[1].Cost())
	require.Equal(t, "TMLedgerData: oversized relayed reply", charged.reasons[1])
}
