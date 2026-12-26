package adaptor

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingOpenLedgerTxLookup struct {
	adaptorLedgers
	err error
}

func (f failingOpenLedgerTxLookup) OpenLedgerHasTx([32]byte) (bool, error) {
	return false, f.err
}

// TestRouter_TxSetAcquire_LearnsTransaction pins the gotNode-equivalent
// added for issue #724: when a tx-set acquisition pulls in a leaf for a
// transaction the node had never seen, that transaction is submitted into
// the open-ledger pool, mirroring rippled ConsensusTransSetSF::gotNode →
// submitTransaction (ConsensusTransSetSF.cpp:51-78). Without it a
// partially/transiently acquired set leaves its novel txs un-relayed and
// un-sourceable, prolonging the network-wide stall this issue tracks.
func TestRouter_TxSetAcquire_LearnsTransaction(t *testing.T) {
	engine := &mockEngine{}
	a, svc := newTestAdaptorWithService(t)
	inbox := make(chan *peermanagement.InboundMessage, 10)

	router := newTestRouter(engine, a, inbox, withService(svc))
	ctx := t.Context()
	go router.Run(ctx)

	// A real signed payment — the tx carried by the acquired set. The
	// open-ledger Submit path rejects un-parseable blobs, so a synthetic
	// blob would silently fail to land and mask a regression.
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	alice := jtx.NewAccount("alice")
	txn := payment.Pay(master, alice, 100_000_000).Sequence(1).Build()
	env.SignWith(txn, master)
	txMap, err := txn.Flatten()
	require.NoError(t, err)
	hexStr, err := binarycodec.Encode(txMap)
	require.NoError(t, err)
	blob, err := hex.DecodeString(hexStr)
	require.NoError(t, err)
	txHash, err := tx.ComputeTransactionHash(txn)
	require.NoError(t, err)
	_, _ = router.txSeen.claim(txHash, 6)

	require.False(t, adaptorHasTx(t, a, consensus.TxID(txHash)),
		"precondition: the tx must be unknown before acquisition")

	// Build a complete tx-set SHAMap carrying the tx, keyed by its real
	// ID, then serialize it to wire nodes the way a peer reply would.
	sm := shamap.New(shamap.TypeTransaction)
	require.NoError(t, sm.PutWithNodeType(txHash, blob, shamap.NodeTypeTransactionNoMeta))
	setID, err := sm.Hash()
	require.NoError(t, err)
	wireNodes, err := sm.WalkWireNodes()
	require.NoError(t, err)
	require.NotEmpty(t, wireNodes, "expected at least root + leaf")

	ldNodes := make([]message.LedgerNode, 0, len(wireNodes))
	for _, n := range wireNodes {
		ldNodes = append(ldNodes, message.LedgerNode{NodeID: n.NodeID, NodeData: n.Data})
	}
	resp := &message.LedgerData{
		LedgerHash: setID[:],
		InfoType:   message.LedgerInfoTsCandidate,
		Nodes:      ldNodes,
	}
	router.txSetAcquirer.StillNeeded(consensus.TxSetID(setID))
	inbox <- &peermanagement.InboundMessage{
		PeerID:  5,
		Type:    message.TypeLedgerData,
		Payload: encodePayload(t, resp),
	}

	require.Eventually(t, func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.txSets) == 1 && engine.txSets[0] == consensus.TxSetID(setID)
	}, progressTimeout, 10*time.Millisecond,
		"tx-set acquisition must deliver the complete set to consensus")
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		exists, err := a.HasTx(consensus.TxID(txHash))
		require.NoError(collect, err)
		require.True(collect, exists)
	}, progressTimeout, 10*time.Millisecond,
		"tx-set acquisition must learn the carried transaction into the open ledger")
	require.Eventually(t, func() bool {
		router.txSeen.mu.Lock()
		defer router.txSeen.mu.Unlock()
		entry := router.txSeen.entries[txHash]
		return entry != nil && len(entry.peers) == 0
	}, progressTimeout, 10*time.Millisecond,
		"acquired relay must consume peers already known to hold the transaction")
}

func TestRouterLearnTxFromLeafUsesCanonicalIdentity(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	overlay := &transactionRelayRecorder{}
	f.router.overlay = overlay
	_, id, blob := txSetLearningTestData(t)
	require.Contains(t, []byte{0x22, 0x24}, blob[3])
	reordered := append([]byte(nil), blob[3:8]...)
	reordered = append(reordered, blob[:3]...)
	reordered = append(reordered, blob[8:]...)

	f.router.txSeen.claim(id, 6)
	f.router.txSetAcquirer.learnTxFromLeaf(5, txLeafWire(reordered))
	require.True(t, adaptorHasTx(t, f.adaptor, id))
	got, included, deferred, ok := f.svc.TransactionForRelay(id)
	require.True(t, ok)
	require.True(t, included)
	require.False(t, deferred)
	require.Equal(t, blob, got)
	f.router.RelayRecoveredTransaction(id, blob)
	require.Len(t, overlay.relays, 1)
	require.Equal(t, map[peermanagement.PeerID]struct{}{6: {}}, overlay.relays[0].toSkip)
	_, decoded := decodeFrame(t, overlay.relays[0].frame)
	require.Equal(t, blob, decoded.(*message.Transaction).RawTransaction)
}

func TestRouterLearnTxFromLeafStopsOnMembershipError(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}), withAdaptorConfig(func(cfg *Config) {
		cfg.LedgerService = failingOpenLedgerTxLookup{
			adaptorLedgers: cfg.LedgerService,
			err:            errors.New("injected transaction membership failure"),
		}
	}))

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	alice := jtx.NewAccount("alice")
	txn := payment.Pay(master, alice, 100_000_000).Sequence(1).Build()
	env.SignWith(txn, master)
	txMap, err := txn.Flatten()
	require.NoError(t, err)
	hexStr, err := binarycodec.Encode(txMap)
	require.NoError(t, err)
	blob, err := hex.DecodeString(hexStr)
	require.NoError(t, err)
	txHash, err := tx.ComputeTransactionHash(txn)
	require.NoError(t, err)

	sm := shamap.New(shamap.TypeTransaction)
	require.NoError(t, sm.PutWithNodeType(txHash, blob, shamap.NodeTypeTransactionNoMeta))
	wireNodes, err := sm.WalkWireNodes()
	require.NoError(t, err)
	for _, node := range wireNodes {
		f.router.txSetAcquirer.learnTxFromLeaf(5, node.Data)
	}

	exists, err := f.svc.OpenLedgerHasTx(txHash)
	require.NoError(t, err)
	require.False(t, exists, "membership lookup failure must stop before resubmission")
}
