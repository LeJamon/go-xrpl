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
	shares := make(map[[32]byte][]byte)
	adaptor.share = func(hash [32]byte, blob []byte) {
		require.True(t, engine.mu.TryRLock(), "relay ran with the engine locked")
		engine.mu.RUnlock()
		require.NotContains(t, shares, hash)
		shares[hash] = blob
	}

	peerSet := [][]byte{theirs[:], common[:], nil}
	for range 2 {
		require.NoError(t, engine.OnTxSet(consensus.TxSetID{3}, peerSet))
	}
	require.Equal(t, map[[32]byte][]byte{ours: ours[:], theirs: theirs[:]}, shares)
	ours[0]++
	theirs[0]++
	for hash, blob := range shares {
		require.Equal(t, hash[:], blob, "transaction must outlive the source set")
	}
}
