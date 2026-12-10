package adaptor

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRouter_GetLedger_QueryTypeValidation pins proto2 closed-enum behavior:
// unknown wire values become unknown fields, so rippled observes query_type as
// absent. The tx-set path is exempt from load-shedding, keeping the cases
// deterministic.
func TestRouter_GetLedger_QueryTypeValidation(t *testing.T) {
	blobs := [][]byte{
		bytes.Repeat([]byte{0x11}, 16),
		bytes.Repeat([]byte{0x55}, 16),
	}

	t.Run("unknown query_type is treated as absent", func(t *testing.T) {
		f := newRouterFixture(t, withReplaySupport(), withUNL())
		ts, err := f.router.adaptor.BuildTxSet(blobs)
		require.NoError(t, err)
		id := ts.ID()

		req := &message.GetLedger{
			InfoType:   message.LedgerInfoTsCandidate,
			LedgerHash: id[:],
			NodeIDs:    [][]byte{rootNodeID()},
		}
		payload := encodePayload(t, req)
		payload = append(payload, 0x38, 0x07)
		f.router.handleMessage(&peermanagement.InboundMessage{
			PeerID:  42,
			Type:    message.TypeGetLedger,
			Payload: payload,
		})

		assert.Empty(t, f.net.calls("IncPeerBadData"))
		sent := f.net.calls("SendToPeer")
		require.Len(t, sent, 1)
		assert.Equal(t, uint64(42), sent[0].peer)
	})

	t.Run("qtINDIRECT serves normally", func(t *testing.T) {
		f := newRouterFixture(t, withReplaySupport(), withUNL())
		ts, err := f.router.adaptor.BuildTxSet(blobs)
		require.NoError(t, err)
		id := ts.ID()

		valid := message.QueryTypeIndirect
		req := &message.GetLedger{
			InfoType:   message.LedgerInfoTsCandidate,
			LedgerHash: id[:],
			NodeIDs:    [][]byte{rootNodeID()},
			QueryType:  &valid,
		}
		f.router.handleMessage(&peermanagement.InboundMessage{
			PeerID:  7,
			Type:    message.TypeGetLedger,
			Payload: encodePayload(t, req),
		})

		assert.Empty(t, f.net.calls("IncPeerBadData"), "qtINDIRECT must not charge bad data")
		sent := f.net.calls("SendToPeer")
		require.Len(t, sent, 1, "qtINDIRECT must serve the cached tx-set")
		assert.Equal(t, uint64(7), sent[0].peer)
	})

	t.Run("absent query_type serves normally", func(t *testing.T) {
		f := newRouterFixture(t, withReplaySupport(), withUNL())
		ts, err := f.router.adaptor.BuildTxSet(blobs)
		require.NoError(t, err)
		id := ts.ID()

		req := &message.GetLedger{
			InfoType:   message.LedgerInfoTsCandidate,
			LedgerHash: id[:],
			NodeIDs:    [][]byte{rootNodeID()},
		}
		f.router.handleMessage(&peermanagement.InboundMessage{
			PeerID:  9,
			Type:    message.TypeGetLedger,
			Payload: encodePayload(t, req),
		})

		assert.Empty(t, f.net.calls("IncPeerBadData"), "absent query_type must not charge bad data")
		sent := f.net.calls("SendToPeer")
		require.Len(t, sent, 1, "absent query_type must serve the cached tx-set")
		assert.Equal(t, uint64(9), sent[0].peer)
	})
}

func TestRouter_GetLedger_QueryDepthValidation(t *testing.T) {
	serve := func(t *testing.T, req *message.GetLedger) (badData, sent []netCall) {
		t.Helper()
		f := newRouterFixture(t, withReplaySupport(), withUNL())
		if req.InfoType == message.LedgerInfoTsCandidate {
			txSet, err := f.router.adaptor.BuildTxSet([][]byte{bytes.Repeat([]byte{0x33}, 16)})
			require.NoError(t, err)
			id := txSet.ID()
			req.LedgerHash = id[:]
			if len(req.NodeIDs) == 0 {
				req.NodeIDs = [][]byte{rootNodeID()}
			}
		}
		f.router.handleMessage(&peermanagement.InboundMessage{
			PeerID:  42,
			Type:    message.TypeGetLedger,
			Payload: encodePayload(t, req),
		})
		return f.net.calls("IncPeerBadData"), f.net.calls("SendToPeer")
	}

	t.Run("base rejects explicit zero", func(t *testing.T) {
		badData, sent := serve(t, &message.GetLedger{
			InfoType:      message.LedgerInfoBase,
			LType:         message.LedgerTypeClosed,
			QueryDepthSet: true,
		})
		require.Len(t, badData, 1)
		assert.Equal(t, "get-ledger-bad-querydepth", badData[0].reason)
		assert.Empty(t, sent)
	})

	t.Run("base accepts absent depth", func(t *testing.T) {
		badData, sent := serve(t, &message.GetLedger{
			InfoType: message.LedgerInfoBase,
			LType:    message.LedgerTypeClosed,
		})
		assert.Empty(t, badData)
		assert.NotEmpty(t, sent)
	})

	t.Run("map depth above maximum is rejected", func(t *testing.T) {
		badData, sent := serve(t, &message.GetLedger{
			InfoType:   message.LedgerInfoTsCandidate,
			QueryDepth: maxQueryDepth + 1,
		})
		require.Len(t, badData, 1)
		assert.Equal(t, "get-ledger-bad-querydepth", badData[0].reason)
		assert.Empty(t, sent)
	})

	for depth := uint32(0); depth <= maxQueryDepth; depth++ {
		t.Run(fmt.Sprintf("candidate accepts depth %d", depth), func(t *testing.T) {
			badData, sent := serve(t, &message.GetLedger{
				InfoType:      message.LedgerInfoTsCandidate,
				QueryDepth:    depth,
				QueryDepthSet: true,
			})
			assert.Empty(t, badData)
			assert.NotEmpty(t, sent)
		})
	}
}
