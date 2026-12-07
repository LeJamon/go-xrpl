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
	*relayRecorder
	charges       []resource.Charge
	reasons       []string
	servedRelayed []resource.Charge
}

func (s *ledgerReplyChargeRecorder) ChargePeer(_ uint64, fee resource.Charge, reason string) {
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
	r, recorder := makeRouterWithRelayRecorder(t)
	charged := &ledgerReplyChargeRecorder{relayRecorder: recorder}
	r.serve = charged

	resp := &message.LedgerData{
		LedgerHash: bytes.Repeat([]byte{0xAB}, 32),
		InfoType:   message.LedgerInfoBase,
		Nodes: []message.LedgerNode{{
			NodeData: bytes.Repeat([]byte{0xCD}, (1<<20)+4096),
		}},
	}

	require.True(t, r.sendLedgerResponse(t.Context(), testLedgerServeWorkspace(), 7, resp))
	frames := charged.sentFrames()
	require.Len(t, frames, 1)
	require.Len(t, charged.charges, 1)
	require.Equal(t, resource.ReplyBytesFee(len(frames[0].frame)).Cost(), charged.charges[0].Cost())
	require.Equal(t, "TMGetLedger: reply size", charged.reasons[0])
}

func TestRouter_SendLedgerResponseRecordsRelayedReplyBalance(t *testing.T) {
	r, recorder := makeRouterWithRelayRecorder(t)
	charged := &ledgerReplyChargeRecorder{relayRecorder: recorder}
	r.serve = charged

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
	frames := charged.sentFrames()
	require.Len(t, frames, 1)
	require.Len(t, charged.charges, 1)
	require.Len(t, charged.servedRelayed, 1)
	require.Equal(t, charged.charges[0].Cost(), charged.servedRelayed[0].Cost())
	require.Equal(t, "TMGetLedger: relayed reply size", charged.reasons[0])
}

func TestRouter_RelayedLedgerDataChargesForwardedReply(t *testing.T) {
	r, recorder := makeRouterWithRelayRecorder(t)
	charged := &relayAccountingChargeRecorder{
		ledgerReplyChargeRecorder: &ledgerReplyChargeRecorder{relayRecorder: recorder},
	}
	r.serve = charged
	data := &message.LedgerData{
		LedgerHash:       bytes.Repeat([]byte{0xAB}, 32),
		InfoType:         message.LedgerInfoBase,
		RequestCookie:    11,
		RequestCookieSet: true,
		Nodes:            []message.LedgerNode{{NodeData: []byte{1, 2, 3}}},
	}
	owner := &peermanagement.InboundMessage{Payload: bytes.Repeat([]byte{0xCD}, 64)}

	r.routeRelayedLedgerData(data, 7, owner)
	require.Len(t, charged.sentFrames(), 1)
	require.Len(t, charged.charges, 1)
	require.Equal(t, "TMLedgerData: relayed reply", charged.reasons[0])
}
