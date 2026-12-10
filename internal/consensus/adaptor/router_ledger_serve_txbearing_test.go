package adaptor

import (
	"context"
	"encoding/hex"
	"testing"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

// closedLedgerWithPayment builds a standalone service, applies one signed
// Payment, and closes a ledger so GetClosedLedger() returns a ledger with a
// non-empty transaction tree.
func closedLedgerWithPayment(t *testing.T) *service.Service {
	t.Helper()
	svc := newTestService(t)

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	alice := jtx.NewAccount("alice")

	txn := payment.Pay(master, alice, 100_000_000).Sequence(1).Build()
	env.SignWith(txn, master)
	flat, err := txn.Flatten()
	require.NoError(t, err)
	hexStr, err := binarycodec.Encode(flat)
	require.NoError(t, err)
	blob, err := hex.DecodeString(hexStr)
	require.NoError(t, err)

	// SubmitTransaction feeds the standalone pending pool that AcceptLedger
	// commits (SubmitOpenLedgerTx only touches the open view, not pendingTxs).
	parsed, err := tx.ParseFromBinary(blob)
	require.NoError(t, err)
	res, err := svc.SubmitTransaction(parsed, blob, false)
	require.NoError(t, err)
	require.True(t, res.Applied, "payment must apply so it lands in the closed ledger")

	_, err = svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	return svc
}

// TestServeLedger_TxBearing_RoundTrip is the end-to-end proof for the
// transaction-tree work: a go-xrpl node serves a ledger that actually has
// transactions (liBASE carries node[2]=tx root, plus liTX_NODE replies) and a
// fresh acquisition reconstructs both the state and transaction trees from
// those replies alone. Mirrors rippled PeerImp::sendLedgerBase +
// processLedgerRequest (PeerImp.cpp:3119-3411) feeding InboundLedger.
//
// The acquired tx map hash equals header.TxHash, the value the catch-up path
// persists with the acquired ledger.
func TestServeLedger_TxBearing_RoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		workspace *ledgerServeWorkspace
		nodeDepth bool
	}{
		{name: "full workspace", workspace: testLedgerServeWorkspace()},
		{name: "bounded legacy", workspace: &ledgerServeWorkspace{wire: 2048, nodes: 2}},
		{name: "bounded node_depth", workspace: &ledgerServeWorkspace{wire: 2048, nodes: 2}, nodeDepth: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testServeLedgerTxBearingRoundTrip(t, tc.workspace, tc.nodeDepth)
		})
	}
}

func testServeLedgerTxBearingRoundTrip(t *testing.T, workspace *ledgerServeWorkspace, nodeDepth bool) {
	t.Helper()
	svc := closedLedgerWithPayment(t)
	router := newRouterFixture(t, withService(svc), withEngine(&mockEngine{})).router

	l := svc.GetClosedLedger()
	require.NotNil(t, l)
	hash := l.Hash()
	seq := l.Sequence()

	wantTxHash, err := l.TxMapHash()
	require.NoError(t, err)
	require.NotEqual(t, [32]byte{}, wantTxHash, "fixture must have a non-empty tx tree")
	wantStateHash, err := l.StateMapHash()
	require.NoError(t, err)

	// liBASE must now carry the tx root (node[2]) alongside header + state root.
	baseNodes := router.buildLedgerBaseNodes(context.Background(), l)
	require.Len(t, baseNodes, 3, "tx-bearing base must carry header + state root + tx root")
	require.NotEmpty(t, baseNodes[2].NodeData, "node[2] (tx root) must be non-empty")

	// Acquire from the served replies alone.
	il := inbound.New(hash, seq, 7, serveTestLogger())
	require.NoError(t, il.GotBase(baseNodes))
	require.False(t, il.IsComplete(), "must still need state + tx nodes after base")

	encodeNodes := func(nodes []message.LedgerNode, kind message.LedgerInfoType) []message.LedgerNode {
		if nodeDepth {
			require.NoError(t, useLedgerNodeDepth(t.Context(), nodes))
		}
		frame, err := message.EncodeLedgerDataFrame(&message.LedgerData{
			LedgerHash: hash[:], LedgerSeq: seq, InfoType: kind, Nodes: nodes,
		}, workspace.wire)
		require.NoError(t, err)
		require.LessOrEqual(t, len(frame), workspace.wire)
		_, decoded := decodeFrame(t, frame)
		return decoded.(*message.LedgerData).Nodes
	}
	asReq := func(ids [][]byte) *message.GetLedger {
		return &message.GetLedger{LedgerHash: hash[:], LedgerSeq: seq, NodeIDs: ids}
	}
	for i := 0; i < 500 && !il.IsComplete(); i++ {
		progressed := false
		stateIDs, txIDs := il.CollectMissingRequest(false)
		if il.IsComplete() {
			break
		}
		if len(stateIDs) == 0 && len(txIDs) == 0 {
			stateIDs, txIDs = il.CollectMissingRequest(false)
			if il.IsComplete() {
				break
			}
		}
		if len(stateIDs) > 0 {
			nodes := router.serveLedgerMapNodes(t.Context(), workspace, l.StateMapSnapshotContext, asReq(stateIDs), 7, "state")
			require.NotEmpty(t, nodes, "serve must answer requested state nodes")
			require.NoError(t, il.GotStateNodes(encodeNodes(nodes, message.LedgerInfoAsNode)))
			progressed = true
		}
		if len(txIDs) > 0 {
			nodes := router.serveLedgerMapNodes(t.Context(), workspace, l.TxMapSnapshotContext, asReq(txIDs), 7, "tx")
			require.NotEmpty(t, nodes, "serve must answer requested tx nodes")
			require.NoError(t, il.GotTransactionNodes(encodeNodes(nodes, message.LedgerInfoTxNode)))
			progressed = true
		}
		require.True(t, progressed, "acquisition stalled with neither tree complete")
	}

	require.True(t, il.IsComplete(), "tx-bearing ledger must fully acquire go-xrpl→go-xrpl")

	gotHdr, gotState, gotTx, err := il.Result()
	require.NoError(t, err)
	require.Equal(t, hash, gotHdr.Hash)
	require.NotNil(t, gotTx, "tx-bearing ledger must yield a non-nil tx map")

	gotTxHash, err := gotTx.Hash()
	require.NoError(t, err)
	require.Equal(t, wantTxHash, gotTxHash,
		"acquired tx map must match the header transaction hash")
	require.Equal(t, wantTxHash, gotHdr.TxHash, "acquired header must carry the tx root hash")

	gotStateHash, err := gotState.Hash()
	require.NoError(t, err)
	require.Equal(t, wantStateHash, gotStateHash, "acquired state map must match the served ledger")
}
