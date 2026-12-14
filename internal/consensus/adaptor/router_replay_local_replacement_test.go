package adaptor

import (
	"context"
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplayReplacementRejectsIncompleteOrInvalidLocalCandidate(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	_, err := f.svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, f.router, f.svc.GetClosedLedger(), 1)
	stateMap, err := links[0].ledger.StateMapSnapshot()
	require.NoError(t, err)
	for i := byte(0); i < 32; i++ {
		var key [32]byte
		key[0] = 0xf0
		key[31] = i + 1
		value := make([]byte, 12)
		value[0] = i
		require.NoError(t, stateMap.Put(key, value))
	}
	wireNodes, err := stateMap.WalkWireNodes()
	require.NoError(t, err)
	require.Greater(t, len(wireNodes), 1)
	var mu sync.Mutex
	nodes := make(map[[32]byte][]byte, len(wireNodes))
	fetches := make(map[[32]byte]int, len(wireNodes))
	family := &hookFamily{
		fetch: func(_ context.Context, hash [32]byte) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			fetches[hash]++
			return append([]byte(nil), nodes[hash]...), nil
		},
		storeBatch: func(_ context.Context, entries []shamap.FlushEntry) error {
			mu.Lock()
			defer mu.Unlock()
			for _, entry := range entries {
				nodes[entry.Hash] = append([]byte(nil), entry.Data...)
			}
			return nil
		},
	}
	hashes := make([][32]byte, 0, len(wireNodes))
	for _, node := range wireNodes {
		entry, convertErr := shamap.FlushEntryFromWire(node.Data, links[0].seq, shamap.TypeState)
		require.NoError(t, convertErr)
		nodes[entry.Hash] = append([]byte(nil), entry.Data...)
		hashes = append(hashes, entry.Hash)
	}
	rootHash, err := stateMap.Hash()
	require.NoError(t, err)
	incompleteState, err := shamap.NewFromRootHash(shamap.TypeState, rootHash, family)
	require.NoError(t, err)
	txMap, err := links[0].ledger.TxMapSnapshot()
	require.NoError(t, err)
	h := links[0].ledger.Header()
	h.AccountHash = rootHash
	h.Hash = header.CalculateHash(h)
	require.NoError(t, f.svc.StoreLedgerWithState(t.Context(), &h, incompleteState, txMap))
	mu.Lock()
	clear(fetches)
	mu.Unlock()
	c := f.router.catchupReplay
	_, _, _, err = c.recovery.localReplayReplacementCandidate(h.LedgerIndex, h.Hash)
	require.NoError(t, err)
	mu.Lock()
	var missingHash [32]byte
	for _, hash := range hashes {
		if hash != rootHash && fetches[hash] > 0 {
			missingHash = hash
			break
		}
	}
	delete(nodes, missingHash)
	mu.Unlock()
	require.NotEqual(t, [32]byte{}, missingHash)
	held, err := f.svc.GetLedgerByHash(h.Hash)
	require.NoError(t, err)
	require.NotNil(t, held)
	require.False(t, f.svc.HasCompleteLedgerHash(h.LedgerIndex, h.Hash))

	_, _, _, err = c.recovery.localReplayReplacementCandidate(h.LedgerIndex, h.Hash)
	assert.Error(t, err)
	assert.False(t, c.recovery.locallySatisfiesLedger(h.LedgerIndex, h.Hash))
	_, _, _, err = c.recovery.localReplayReplacementCandidate(h.LedgerIndex+1, h.Hash)
	assert.Error(t, err)
	wrongHash := h.Hash
	wrongHash[0]++
	_, _, _, err = c.recovery.localReplayReplacementCandidate(h.LedgerIndex, wrongHash)
	assert.Error(t, err)
}
