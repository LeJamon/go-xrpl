package rcl

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

type disputeSharingAdaptor struct {
	*mockAdaptor
	share func([32]byte, []byte)
}

func (a *disputeSharingAdaptor) ShareDisputedTransaction(hash [32]byte, blob []byte) {
	a.share(hash, blob)
}

func TestOnTxSetSharesNewDisputesAfterUnlock(t *testing.T) {
	adaptor := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
	engine := NewEngine(adaptor, DefaultConfig())
	engine.phase = consensus.PhaseEstablish
	ours, theirs, common := makeTxID(1), makeTxID(2), makeTxID(3)
	ourSet, err := adaptor.BuildTxSet([][]byte{ours[:], common[:]})
	require.NoError(t, err)
	engine.ourTxSet = ourSet
	engine.acquiredTxSets[ourSet.ID()] = ourSet
	shares := make(map[[32]byte][]byte)
	adaptor.share = func(hash [32]byte, blob []byte) {
		require.True(t, engine.mu.TryRLock(), "relay ran with the engine locked")
		engine.mu.RUnlock()
		require.NotContains(t, shares, hash)
		shares[hash] = blob
	}

	first, second := consensus.NodeID{2}, consensus.NodeID{3}
	adaptor.setTrusted([]consensus.NodeID{first, second})
	id := consensus.TxSetID{3}
	engine.proposalTracker.store(&consensus.Proposal{NodeID: first, TxSet: id})
	engine.proposalTracker.store(&consensus.Proposal{NodeID: second, TxSet: id})
	engine.proposalTracker.store(&consensus.Proposal{NodeID: first, Position: 1, TxSet: ourSet.ID()})
	peerSet := [][]byte{theirs[:], common[:], nil}
	for range 2 {
		require.NoError(t, engine.OnTxSet(id, peerSet))
	}
	require.Equal(t, map[consensus.NodeID]bool{first: false, second: true}, engine.disputeTracker.dispute(theirs).Votes)
	require.Equal(t, map[[32]byte][]byte{ours: ours[:], theirs: theirs[:]}, shares)
	ours[0]++
	theirs[0]++
	for hash, blob := range shares {
		require.Equal(t, hash[:], blob, "transaction must outlive the source set")
	}
}

func TestOnTxSetWaitsForTrustedProposalBeforeSharing(t *testing.T) {
	a := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
	trusted := consensus.NodeID{2}
	a.setTrusted([]consensus.NodeID{trusted})
	e := startClosedRound(t, a, a.mockAdaptor, a.Now)
	id, tx := makeTxSetID(1), makeTxID('Y')
	e.proposalTracker.store(&consensus.Proposal{NodeID: consensus.NodeID{3}, TxSet: id})
	var shared [][32]byte
	a.share = func(hash [32]byte, _ []byte) { shared = append(shared, hash) }
	require.NoError(t, e.OnTxSet(id, [][]byte{tx[:]}))
	require.Contains(t, e.acquiredTxSets, id)
	require.NotContains(t, e.comparesTxSets, id)
	require.Empty(t, shared)
	require.Zero(t, e.disputeTracker.count())

	require.NoError(t, e.OnProposal(&consensus.Proposal{
		NodeID: trusted, Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
		TxSet: id, CloseTime: a.now, Timestamp: a.now,
	}, 2))
	require.Equal(t, [][32]byte{tx}, shared)
	require.Equal(t, map[consensus.NodeID]bool{trusted: true}, e.disputeTracker.dispute(tx).Votes)
	require.Empty(t, a.txSetsRequested)
}
