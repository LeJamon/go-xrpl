package rcl

import (
	"errors"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

type disputeSharingAdaptor struct {
	*mockAdaptor
	share func([32]byte, []byte)
}

func (a *disputeSharingAdaptor) GetTxSet(id consensus.TxSetID) (consensus.TxSet, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.txSets[id], nil
}

func (a *disputeSharingAdaptor) ShareDisputedTransaction(hash [32]byte, blob []byte) {
	a.share(hash, blob)
}

type limitedComparisonSet struct {
	consensus.TxSet
	retained consensus.TxID
	calls    int
}

func (s *limitedComparisonSet) VisitDifferences(other consensus.TxSet, visit func(consensus.TxID, []byte, bool)) error {
	s.calls++
	if !other.Contains(s.retained) {
		return errors.New("retained difference absent")
	}
	visit(s.retained, s.retained[:], false)
	return nil
}

func TestAcquiredSetSharesOnlyRetainedDifferences(t *testing.T) {
	a := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
	first, second := consensus.NodeID{2}, consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{first, second})
	e := NewEngine(a, DefaultConfig())
	e.phase = consensus.PhaseEstablish
	retained, omitted := makeTxID('A'), makeTxID('B')
	local := &limitedComparisonSet{TxSet: buildMockTxSet(makeTxSetID(1)), retained: retained}
	e.ourTxSet = local
	id := makeTxSetID(2)
	for _, peer := range []consensus.NodeID{first, second} {
		e.proposalTracker.store(&consensus.Proposal{NodeID: peer, TxSet: id})
	}
	var shared [][32]byte
	a.share = func(hash [32]byte, _ []byte) { shared = append(shared, hash) }
	require.NoError(t, e.OnTxSet(id, [][]byte{retained[:], omitted[:]}))
	require.Equal(t, 1, local.calls)
	require.Equal(t, [][32]byte{retained}, shared)
	require.False(t, e.disputeTracker.has(omitted))
	require.Equal(t, map[consensus.NodeID]bool{first: true, second: true}, e.disputeTracker.dispute(retained).Votes)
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
	third := consensus.NodeID{4}
	adaptor.setTrusted([]consensus.NodeID{first, second, third})
	id := consensus.TxSetID{3}
	engine.proposalTracker.store(&consensus.Proposal{NodeID: first, TxSet: id})
	engine.proposalTracker.store(&consensus.Proposal{NodeID: second, TxSet: id})
	engine.proposalTracker.store(&consensus.Proposal{NodeID: third, TxSet: id})
	existing := makeTxID(4)
	d := engine.disputeTracker.createDispute(existing, existing[:], false)
	engine.disputeTracker.setVote(existing, second, true)
	engine.disputeTracker.setVote(existing, third, true)
	engine.proposalTracker.store(&consensus.Proposal{NodeID: first, Position: 1, TxSet: ourSet.ID()})
	peerSet := [][]byte{theirs[:], common[:], nil}
	for range 2 {
		require.NoError(t, engine.OnTxSet(id, peerSet))
	}
	require.Equal(t, map[consensus.NodeID]bool{first: false, second: true, third: true}, engine.disputeTracker.dispute(theirs).Votes)
	require.Equal(t, map[consensus.NodeID]bool{second: false, third: false}, d.Votes)
	require.Equal(t, map[[32]byte][]byte{ours: ours[:], theirs: theirs[:]}, shares)
	ours[0]++
	theirs[0]++
	for hash, blob := range shares {
		require.Equal(t, hash[:], blob, "transaction must outlive the source set")
	}
}

func TestCachedPeerSetUpdatesAllCurrentVotesBeforeRelay(t *testing.T) {
	a := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
	first, second := consensus.NodeID{2}, consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{first, second})
	e := startClosedRound(t, a, a.mockAdaptor, a.Now)
	id, tx := makeTxSetID(1), makeTxID('Y')
	propose := func(node consensus.NodeID) {
		t.Helper()
		require.NoError(t, e.OnProposal(&consensus.Proposal{
			NodeID: node, Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
			TxSet: id, CloseTime: a.now, Timestamp: a.now,
		}, 1))
	}
	propose(first)
	require.Equal(t, []consensus.TxSetID{id}, a.txSetsRequested)
	old := makeTxID('X')
	d := e.disputeTracker.createDispute(old, old[:], false)
	e.disputeTracker.setVote(old, first, true)
	a.txSets[id] = buildMockTxSet(id, tx)
	var shared [][32]byte
	a.share = func(hash [32]byte, _ []byte) {
		require.Len(t, a.proposalsRelayed, 1)
		shared = append(shared, hash)
	}
	propose(second)
	require.Equal(t, map[consensus.NodeID]bool{first: false, second: false}, d.Votes)
	require.Equal(t, [][32]byte{tx}, shared)
	require.Len(t, a.proposalsRelayed, 2)
	require.Equal(t, []consensus.TxSetID{id}, a.txSetsRequested)
}

func TestDisputeVotesDuringTrustReplacement(t *testing.T) {
	for _, delivery := range []string{"round cache", "adaptor cache", "network"} {
		t.Run(delivery, func(t *testing.T) {
			a := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
			removed, added := consensus.NodeID{2}, consensus.NodeID{3}
			a.setTrusted([]consensus.NodeID{removed})
			e := startClosedRound(t, a, a.mockAdaptor, a.Now)
			var shared [][32]byte
			a.share = func(hash [32]byte, _ []byte) { shared = append(shared, hash) }
			propose := func(node consensus.NodeID, id consensus.TxSetID) {
				t.Helper()
				require.NoError(t, e.OnProposal(&consensus.Proposal{
					NodeID: node, Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
					TxSet: id, CloseTime: a.now, Timestamp: a.now,
				}, 1))
			}
			propose(removed, e.ourTxSet.ID())
			id, tx := makeTxSetID(1), makeTxID('Y')
			switch delivery {
			case "round cache":
				require.NoError(t, e.OnTxSet(id, [][]byte{tx[:]}))
			case "adaptor cache":
				a.txSets[id] = buildMockTxSet(id, tx)
			}
			existing := makeTxID('X')
			d := e.disputeTracker.createDispute(existing, existing[:], false)

			// Pause publication between installing the live list and notifying the engine.
			a.setTrusted([]consensus.NodeID{added})
			propose(added, id)
			if delivery == "network" {
				require.Equal(t, []consensus.TxSetID{id}, a.txSetsRequested)
				require.NoError(t, e.OnTxSet(id, [][]byte{tx[:]}))
			}
			require.Equal(t, [][32]byte{tx}, shared)
			require.Equal(t, map[consensus.NodeID]bool{added: true}, e.disputeTracker.dispute(tx).Votes)
			require.Equal(t, map[consensus.NodeID]bool{added: false}, d.Votes)
			a.notifyTrustChanged()
			e.TimerEntry()
			require.NotContains(t, e.proposalTracker.all(), removed)
			require.Contains(t, e.proposalTracker.all(), added)
		})
	}
}

func TestReplayedCachedSetsSeedAllDisputeVotes(t *testing.T) {
	a := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
	first, second := consensus.NodeID{2}, consensus.NodeID{3}
	a.setTrusted([]consensus.NodeID{first})
	a.now = a.now.Add(20 * time.Second)
	config := DefaultConfig()
	config.ManualTick = true
	config.Clock = a.Now
	e := NewEngine(a, config)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	round := consensus.RoundID{Seq: a.lastLCL.Seq() + 1, ParentHash: a.lastLCL.ID()}
	a.setTrusted([]consensus.NodeID{first, second})
	x, y := makeTxID('X'), makeTxID('Y')
	var shared [][32]byte
	a.share = func(hash [32]byte, _ []byte) { shared = append(shared, hash) }
	for node, tx := range map[consensus.NodeID]consensus.TxID{first: x, second: y} {
		id := makeTxSetID(tx[0])
		a.txSets[id] = buildMockTxSet(id, tx)
		require.NoError(t, e.OnProposal(&consensus.Proposal{
			NodeID: node, Round: round, PreviousLedger: round.ParentHash,
			TxSet: id, CloseTime: a.now, Timestamp: a.now,
		}, 1))
	}
	require.Empty(t, e.acquiredTxSets)
	require.NoError(t, e.StartRound(round, false))
	e.TimerEntry()
	require.Equal(t, consensus.PhaseEstablish, e.Phase())
	require.Equal(t, 2, e.state.CloseTimes.Peers[a.now])
	a.notifyTrustChanged()
	require.Empty(t, a.txSetsRequested)
	require.ElementsMatch(t, [][32]byte{x, y}, shared)
	require.Equal(t, map[consensus.NodeID]bool{first: true, second: false}, e.disputeTracker.dispute(x).Votes)
	require.Equal(t, map[consensus.NodeID]bool{first: false, second: true}, e.disputeTracker.dispute(y).Votes)
}

func TestLateSetDoesNotReviveProposalAfterTrustChange(t *testing.T) {
	a := &disputeSharingAdaptor{mockAdaptor: newMockAdaptor()}
	peer := consensus.NodeID{2}
	a.setTrusted([]consensus.NodeID{peer})
	e := startClosedRound(t, a, a.mockAdaptor, a.Now)
	id, tx := makeTxSetID(1), makeTxID('Y')
	p := &consensus.Proposal{
		NodeID: peer, Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
		TxSet: id, CloseTime: a.now, Timestamp: a.now,
	}
	var shared [][32]byte
	a.share = func(hash [32]byte, _ []byte) { shared = append(shared, hash) }
	require.NoError(t, e.OnProposal(p, 1))
	require.Equal(t, []consensus.TxSetID{id}, a.txSetsRequested)
	a.setTrusted(nil)
	a.notifyTrustChanged()
	a.setTrusted([]consensus.NodeID{peer})
	a.notifyTrustChanged()
	require.False(t, e.trustedPredicate()(peer))
	require.NoError(t, e.OnTxSet(id, [][]byte{tx[:]}))
	require.Zero(t, e.disputeTracker.count())
	require.Empty(t, shared)
	require.True(t, e.trustedPredicate()(peer))
	require.NoError(t, e.OnProposal(p, 1))
	require.Equal(t, [][32]byte{tx}, shared)
	require.Equal(t, []consensus.TxSetID{id}, a.txSetsRequested)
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
	delete(a.txSets, id)

	require.NoError(t, e.OnProposal(&consensus.Proposal{
		NodeID: trusted, Round: e.state.Round, PreviousLedger: e.prevLedger.ID(),
		TxSet: id, CloseTime: a.now, Timestamp: a.now,
	}, 2))
	require.Equal(t, [][32]byte{tx}, shared)
	require.Equal(t, map[consensus.NodeID]bool{trusted: true}, e.disputeTracker.dispute(tx).Votes)
	require.Empty(t, a.txSetsRequested)
}
