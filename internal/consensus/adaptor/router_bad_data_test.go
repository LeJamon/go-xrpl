package adaptor

import (
	"strconv"
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound/inboundtest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// badDataCall captures one IncPeerBadData invocation from the router.
type badDataCall struct {
	peerID uint64
	reason string
}

// badDataRecordingSender extends recordingSender to observe
// IncPeerBadData calls. Using the same recording shape as the other
// router tests so the seam for assertions is consistent: router is the
// unit under test, the sender is the only surface we inspect.
type badDataRecordingSender struct {
	recordingSender
	badDataMu    sync.Mutex
	badDataCalls []badDataCall
}

func (s *badDataRecordingSender) IncPeerBadData(peerID uint64, reason string) {
	s.badDataMu.Lock()
	defer s.badDataMu.Unlock()
	s.badDataCalls = append(s.badDataCalls, badDataCall{peerID: peerID, reason: reason})
}

func (s *badDataRecordingSender) getBadDataCalls() []badDataCall {
	s.badDataMu.Lock()
	defer s.badDataMu.Unlock()
	out := make([]badDataCall, len(s.badDataCalls))
	copy(out, s.badDataCalls)
	return out
}

// makeRouterWithBadDataRecorder wires a router whose network sender both
// records replay/legacy calls (inherited from recordingSender) AND
// captures IncPeerBadData calls — the only surface the router touches
// to charge a peer for misbehavior.
func makeRouterWithBadDataRecorder(t *testing.T, opts ...fixtureOption) (*Router, *badDataRecordingSender) {
	t.Helper()
	svc := newTestLedgerService(t)
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	rs := &badDataRecordingSender{
		recordingSender: recordingSender{peerSupportsReplay: true},
	}
	a := New(Config{
		LedgerService: svc,
		Sender:        rs,
		Identity:      identity,
	})
	inbox := make(chan *peermanagement.InboundMessage, 8)
	r := newTestRouter(nil, a, inbox, opts...)
	return r, rs
}

// TestRouter_HandleReplayDeltaResponse_DecodeFailure_ChargesPeer
// verifies the router increments bad-data against the peer when an
// inbound mtREPLAY_DELTA_RESPONSE frame is undecodable. This covers
// the "garbage on the wire" case — a peer that ships random bytes
// should accumulate bad-data credit toward eviction.
func TestRouter_HandleReplayDeltaResponse_DecodeFailure_ChargesPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	r := f.router

	// A payload that is not a valid protobuf ReplayDeltaResponse.
	garbage := []byte{0xFF, 0xFE, 0xFD, 0xFC}

	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  42,
		Type:    message.TypeReplayDeltaResponse,
		Payload: garbage,
	})

	calls := f.net.calls("IncPeerBadData")
	require.Len(t, calls, 1,
		"malformed replay-delta response must trigger exactly one IncPeerBadData call")
	assert.Equal(t, uint64(42), calls[0].peer,
		"bad-data must be attributed to the peer that sent the garbage")
	assert.Equal(t, "replay-delta-malformed", calls[0].reason,
		"reason label must identify the failure class for diagnostics")
}

// TestRouter_HandleReplayDeltaResponse_VerifyFailure_ChargesPeer
// verifies that a bad-request reply is charged once despite also failing
// acquisition verification.
func TestRouter_HandleReplayDeltaResponse_VerifyFailure_ChargesPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	r := f.router

	// Arm an acquisition so the verifier runs on the response.
	target := [32]byte{0xAB}
	svc := r.adaptor.LedgerService()
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(parent.Sequence()+1, target, 7, parent))

	bad := &message.ReplayDeltaResponse{
		LedgerHash: target[:],
		Error:      message.ReplyErrorBadRequest,
	}
	payload, err := message.Encode(bad)
	require.NoError(t, err)

	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  7,
		Type:    message.TypeReplayDeltaResponse,
		Payload: payload,
	})

	calls := f.net.calls("IncPeerBadData")
	require.Len(t, calls, 1,
		"verification failure must trigger exactly one IncPeerBadData call")
	assert.Equal(t, uint64(7), calls[0].peer)
	assert.Equal(t, "replay-delta-verify", calls[0].reason)
}

func TestRouter_HandleReplayDeltaResponse_ChargesErrorsBeforeRouting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply message.ReplyError
	}{
		{name: "no ledger", reply: message.ReplyErrorNoLedger},
		{name: "no node", reply: message.ReplyErrorNoNode},
		{name: "bad request", reply: message.ReplyErrorBadRequest},
	} {
		for _, route := range []string{"stale", "unexpected peer", "missing hash"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				f := newRouterFixture(t, withReplaySupport(), withUNL())
				r := f.router
				parent := r.adaptor.LedgerService().GetClosedLedger()
				require.NotNil(t, parent)
				target := [32]byte{0xAC}
				require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(parent.Sequence()+1, target, 7, parent))
				peerID := uint64(7)
				resp := &message.ReplayDeltaResponse{
					LedgerHash: target[:],
					Error:      tc.reply,
				}
				switch route {
				case "stale":
					r.catchupReplay.replayer.Abandon(target)
				case "unexpected peer":
					peerID = 8
				case "missing hash":
					resp.LedgerHash = nil
				}
				r.handleMessage(&peermanagement.InboundMessage{
					PeerID:  peermanagement.PeerID(peerID),
					Type:    message.TypeReplayDeltaResponse,
					Payload: encodePayload(t, resp),
				})

				assert.Equal(t, []netCall{{method: "IncPeerBadData", peer: peerID, reason: "replay-delta-verify"}}, f.net.calls("IncPeerBadData"))
				assert.Equal(t, route != "stale", r.catchupReplay.replayer.Has(target))
				assert.Equal(t, []netCall{{method: "RequestReplayDelta", peer: 7, hash: target}}, f.net.calls("RequestReplayDelta"))
				assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
			})
		}
	}
}

func TestRouter_HandleReplayDeltaResponse_RouteMismatchDoesNotChargePeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	r := f.router
	svc := r.adaptor.LedgerService()
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	wrongParent, err := svc.GetLedgerBySequence(parent.Sequence() - 1)
	require.NoError(t, err)

	resp, _, target, seq := buildSuccessorAgainstParent(t, parent)
	require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, wrongParent))
	payload, err := message.Encode(resp)
	require.NoError(t, err)
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID: 7, Type: message.TypeReplayDeltaResponse, Payload: payload,
	})

	assert.Empty(t, f.net.calls("IncPeerBadData"))
	legacy := f.net.calls("RequestLedgerBaseFromPeer")
	require.Len(t, legacy, 1)
	assert.Equal(t, target, legacy[0].hash)
}

func TestRouter_HandleReplayDeltaResponse_ChargesOnlyMalformedResponses(t *testing.T) {
	leaf, _ := txWithMetaBlob(t, inboundtest.AccountSetBytes(t, 1), 0)
	cases := []struct {
		name      string
		change    func(*message.ReplayDeltaResponse)
		malformed bool
	}{
		{name: "valid"},
		{name: "header with suffix", change: func(r *message.ReplayDeltaResponse) {
			r.LedgerHeader = append(r.LedgerHeader, 0)
		}},
		{name: "header hash mismatch", malformed: true, change: func(r *message.ReplayDeltaResponse) {
			r.LedgerHeader[len(r.LedgerHeader)-1] ^= 0xFF
		}},
		{name: "short header", malformed: true, change: func(r *message.ReplayDeltaResponse) {
			r.LedgerHeader = r.LedgerHeader[:1]
		}},
		{name: "incomplete transaction leaf", malformed: true, change: func(r *message.ReplayDeltaResponse) {
			// Truncated, but long enough to pass the 48-byte wire minimum.
			r.Transactions = [][]byte{leaf[:48]}
		}},
		{name: "transaction root mismatch", malformed: true, change: func(r *message.ReplayDeltaResponse) {
			r.Transactions = [][]byte{leaf}
		}},
	}
	for _, route := range []string{"matched", "unexpected peer", "no acquisition"} {
		for _, tc := range cases {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				f := newRouterFixture(t, withReplaySupport(), withUNL())
				r := f.router
				parent := r.adaptor.LedgerService().GetClosedLedger()
				require.NotNil(t, parent)
				resp, _, target, seq := buildSuccessorAgainstParent(t, parent)
				if route != "no acquisition" {
					require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
				}
				if tc.change != nil {
					tc.change(resp)
				}
				peerID := uint64(7)
				if route == "unexpected peer" {
					peerID = 8
				}
				r.handleMessage(&peermanagement.InboundMessage{
					PeerID:  peermanagement.PeerID(peerID),
					Type:    message.TypeReplayDeltaResponse,
					Payload: encodePayload(t, resp),
				})

				if tc.malformed {
					assert.Equal(t, []netCall{{method: "IncPeerBadData", peer: peerID, reason: "replay-delta-malformed"}}, f.net.calls("IncPeerBadData"))
				} else {
					assert.Empty(t, f.net.calls("IncPeerBadData"))
				}
				if route == "matched" && tc.malformed {
					assert.False(t, r.catchupReplay.replayer.Has(target))
					assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
				}
			})
		}
	}
}

func TestReplayResponseFeeFollowsEachPacketAfterAcquisitionFinishes(t *testing.T) {
	for _, initial := range []string{"ready", "failed"} {
		t.Run(initial, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			r := f.router
			svc := r.adaptor.LedgerService()
			valid, target, _ := buildEmptyClosedSuccessorResponse(t, svc)
			invalid := *valid
			invalid.LedgerHeader = valid.LedgerHeader[:1]
			rep := r.catchupReplay.replayer
			rd, err := rep.Acquire(target, 7, svc.GetClosedLedger())
			require.NoError(t, err)
			t.Cleanup(func() { rep.Abandon(target) })
			if initial == "ready" {
				require.NoError(t, rd.GotResponse(valid))
			} else {
				require.Error(t, rd.GotResponse(&invalid))
			}
			terminal := rd.State()
			for _, response := range []*message.ReplayDeltaResponse{valid, &invalid, valid} {
				r.handleInboundMessage(&peermanagement.InboundMessage{
					PeerID: 7, Type: message.TypeReplayDeltaResponse, Payload: encodePayload(t, response),
				})
			}
			require.Equal(t, []netCall{{method: "IncPeerBadData", peer: 7, reason: "replay-delta-malformed"}}, f.net.calls("IncPeerBadData"))
			require.Same(t, rd, rep.Find(target))
			require.Equal(t, terminal, rd.State())
			require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
		})
	}
}

func TestRouter_ReplayDeltaResponseChargesInvalidHashLength(t *testing.T) {
	for _, size := range []int{0, 31, 33} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			r := f.router
			resp, _, _ := buildEmptyClosedSuccessorResponse(t, r.adaptor.LedgerService())
			resp.LedgerHash = make([]byte, size)
			r.handleMessage(&peermanagement.InboundMessage{
				PeerID: 7, Type: message.TypeReplayDeltaResponse, Payload: encodePayload(t, resp),
			})
			assert.Equal(t, []netCall{{method: "IncPeerBadData", peer: 7, reason: "replay-delta-malformed"}}, f.net.calls("IncPeerBadData"))
		})
	}
}

func TestRouter_HandleReplayDeltaResponse_LocalCheckFailureDoesNotChargePeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	r := f.router
	parent := r.adaptor.LedgerService().GetClosedLedger()
	require.NotNil(t, parent)
	resp, _, _, seq := buildSuccessorAgainstParent(t, parent)

	hdr, err := header.DeserializeHeader(resp.LedgerHeader, false)
	require.NoError(t, err)
	hdr.CloseTimeResolution++
	resp.LedgerHeader = header.AddRaw(*hdr, false)
	target := sha512half.Sum(protocol.HashPrefixLedgerMaster().Bytes(), resp.LedgerHeader)
	resp.LedgerHash = target[:]

	require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, target, 7, parent))
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  7,
		Type:    message.TypeReplayDeltaResponse,
		Payload: encodePayload(t, resp),
	})

	assert.Empty(t, f.net.calls("IncPeerBadData"))
	assert.False(t, r.catchupReplay.replayer.Has(target))
	assert.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
}

// TestRouter_HandleLedgerData_DecodeFailure_ChargesPeer verifies the
// same pattern for mtLEDGER_DATA — a peer that ships malformed
// ledger-data accrues bad-data credit.
func TestRouter_HandleLedgerData_DecodeFailure_ChargesPeer(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withUNL())
	r := f.router

	garbage := []byte{0xFF, 0xFE, 0xFD}

	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  99,
		Type:    message.TypeLedgerData,
		Payload: garbage,
	})

	calls := f.net.calls("IncPeerBadData")
	require.Len(t, calls, 1)
	assert.Equal(t, uint64(99), calls[0].peer)
	assert.Equal(t, "ledger-data-decode", calls[0].reason)
}
