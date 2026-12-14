package adaptor

import (
	"context"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func storeRecoveryLedger(t *testing.T, svc *service.Service, l *ledger.Ledger) {
	t.Helper()
	stateMap, err := l.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := l.TxMapSnapshot()
	require.NoError(t, err)
	h := l.Header()
	require.NoError(t, svc.StoreLedgerWithState(t.Context(), &h, stateMap, txMap))
}

func TestConsensusRecoveryLegacyFallbackPipelinesProvenSuccessors(t *testing.T) {
	f := newRouterFixture(t, withHeaderRequests())
	_, err := f.svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	closed := f.svc.GetClosedLedger()
	require.NotNil(t, closed)
	links := buildStandardReplayTestChain(t, f.router, closed, 4)
	r := f.router
	anchor, child1, child2, target := links[0], links[1], links[2], links[3]
	storeRecoveryLedger(t, f.svc, anchor.ledger)
	trackCatchupPeer(r, 7, target.seq)

	r.catchupReplay.recovery.consensus = consensusRecovery{targetHash: target.hash, stepHash: anchor.hash}
	r.catchupReplay.completeStoredConsensusRecovery(anchor.seq, anchor.hash, closed.Hash(), false)

	require.Equal(t, consensusRecovery{
		targetHash: target.hash,
		stepHash:   child1.hash,
		anchorHash: anchor.hash,
		anchorSeq:  anchor.seq,
	}, r.catchupReplay.recovery.consensus)
	require.Equal(t, []netCall{
		{method: "RequestLedgerBaseFromPeer", peer: 7, hash: child1.hash, seq: child1.seq},
		{method: "RequestLedgerBaseFromPeer", peer: 7, hash: child2.hash, seq: child2.seq},
		{method: "RequestLedgerBaseFromPeer", peer: 7, hash: target.hash, seq: target.seq},
	}, f.net.calls("RequestLedgerBaseFromPeer"))
	require.Empty(t, f.net.calls("RequestReplayDelta"))
	for _, hash := range [][32]byte{child1.hash, child2.hash, target.hash} {
		acquisition := r.catchupReplay.registry.Find(hash)
		require.NotNil(t, acquisition)
		require.True(t, acquisition.TransactionOnly())
	}
}

func TestConsensusRecoveryReplayIssueFailureFallsBackToNextChild(t *testing.T) {
	f, links := newReplayChain(t, 3)
	r := f.router
	anchor, child, target := links[0], links[1], links[2]
	storeRecoveryLedger(t, f.svc, anchor.ledger)
	trackCatchupPeer(r, 7, target.seq)
	f.net.requestReplayDelta = func(uint64, [32]byte) error { return errors.New("replay request failed") }
	r.catchupReplay.recovery.consensus = consensusRecovery{
		targetHash: target.hash,
		anchorHash: anchor.hash,
		anchorSeq:  anchor.seq,
	}

	require.True(t, r.catchupReplay.armPendingConsensusLedger())
	require.Equal(t, []netCall{{method: "RequestReplayDelta", peer: 7, hash: child.hash}}, f.net.calls("RequestReplayDelta"))
	require.Equal(t, []netCall{{method: "RequestLedgerBaseFromPeer", peer: 7, hash: child.hash, seq: child.seq}}, f.net.calls("RequestLedgerBaseFromPeer"))
	require.Equal(t, child.hash, r.catchupReplay.recovery.consensus.stepHash)
	require.Zero(t, r.catchupReplay.registry.deltas.Count())
	require.NotNil(t, r.catchupReplay.registry.Find(child.hash))
	require.True(t, r.catchupReplay.registry.Find(child.hash).TransactionOnly())
	require.Nil(t, r.catchupReplay.registry.Find(target.hash))
}

func TestConsensusRecoveryReplayFailureKeepsChildOfMovingTarget(t *testing.T) {
	f, links := newReplayChain(t, 4)
	r := f.router
	anchor, child, oldTarget, newTarget := links[0], links[1], links[2], links[3]
	storeRecoveryLedger(t, f.svc, anchor.ledger)
	trackCatchupPeer(r, 7, newTarget.seq)
	r.catchupReplay.recovery.consensus = consensusRecovery{
		targetHash: oldTarget.hash,
		anchorHash: anchor.hash,
		anchorSeq:  anchor.seq,
	}
	require.True(t, r.catchupReplay.armPendingConsensusLedger())
	require.Equal(t, child.hash, r.catchupReplay.recovery.consensus.stepHash)
	require.NoError(t, f.adaptor.RequestLedger(consensus.LedgerID(newTarget.hash)))

	bad := &message.ReplayDeltaResponse{LedgerHash: child.hash[:], Error: message.ReplyErrorNoLedger}
	deliverReplayDelta(t, r, 7, bad)

	require.Equal(t, []netCall{{method: "RequestLedgerBaseFromPeer", peer: 7, hash: child.hash, seq: child.seq}}, f.net.calls("RequestLedgerBaseFromPeer"))
	require.Equal(t, consensusRecovery{
		targetHash: newTarget.hash,
		stepHash:   child.hash,
		anchorHash: anchor.hash,
		anchorSeq:  anchor.seq,
	}, r.catchupReplay.recovery.consensus)
	require.Nil(t, r.catchupReplay.registry.Find(newTarget.hash))
}

func TestConsensusRecoveryLegacyFallbackRequiresCompleteAncestry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		recordTarget bool
		parentHash   [32]byte
	}{
		{name: "missing ancestry"},
		{name: "broken linkage", recordTarget: true, parentHash: [32]byte{0xFF}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withHeaderRequests())
			r, svc := f.router, f.svc
			_, err := svc.AcceptLedger(context.Background())
			require.NoError(t, err)
			closed := svc.GetClosedLedger()
			require.NotNil(t, closed)

			_, anchor, anchorHash, anchorSeq := buildSuccessorAgainstParent(t, closed)
			_, child, childHash, childSeq := buildSuccessorAgainstParent(t, anchor)
			_, _, targetHash, targetSeq := buildSuccessorAgainstParent(t, child)
			r.catchupReplay.recordSeqHash(anchorSeq, anchorHash, closed.Hash(), true)
			r.catchupReplay.recordSeqHash(childSeq, childHash, tc.parentHash, true)
			if tc.recordTarget {
				r.catchupReplay.recordSeqHash(targetSeq, targetHash, childHash, true)
			}
			storeRecoveryLedger(t, svc, anchor)
			trackCatchupPeer(r, 7, targetSeq)
			r.catchupReplay.recovery.consensus = consensusRecovery{
				targetHash: targetHash,
				anchorHash: anchorHash,
				anchorSeq:  anchorSeq,
			}

			require.True(t, r.catchupReplay.armPendingConsensusLedger())
			expectedSeq := uint32(0)
			expectedRecovery := consensusRecovery{
				targetHash: targetHash,
				stepHash:   targetHash,
				anchorHash: anchorHash,
				anchorSeq:  anchorSeq,
			}
			if tc.recordTarget {
				expectedSeq = targetSeq
				expectedRecovery.anchorHash = [32]byte{}
				expectedRecovery.anchorSeq = 0
			}
			require.Equal(t, []netCall{{method: "RequestLedgerBaseFromPeer", peer: 7, hash: targetHash, seq: expectedSeq}}, f.net.calls("RequestLedgerBaseFromPeer"))
			require.Equal(t, expectedRecovery, r.catchupReplay.recovery.consensus)
			require.Nil(t, r.catchupReplay.registry.Find(childHash))
		})
	}
}
