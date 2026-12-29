package shamap

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestReplaceMinimalAmendments(t *testing.T) {
	key := keylet.Amendments().Key
	sibling := key
	sibling[1] ^= 1
	minimal := []byte{0x11, 0, 0x66, 0x22, 0, 0, 0, 0}
	original := append([]byte{0x11, 0, 0x66, 0x22, 0, 0, 0, 0, 0x03, 0x13, 32}, make([]byte, 32)...)
	mixed := New(TypeState)
	require.NoError(t, mixed.PutWithNodeType(key, original, NodeTypeTransactionWithMeta))
	require.ErrorIs(t, mixed.Put(key, minimal), errInvalidType)
	require.ErrorIs(t, mixed.Put(key, original), errInvalidType)

	family := newMemoryFamily()
	sm, err := NewBacked(TypeState, family)
	require.NoError(t, err)
	require.ErrorIs(t, sm.Put(key, minimal), errItemTooSmall)
	_, err = newAccountStateLeafFromWire(encodeWireLeaf(leafAccountState, key, minimal))
	require.ErrorIs(t, err, errItemTooSmall)
	require.NoError(t, sm.Put(key, original))
	require.NoError(t, sm.Put(sibling, original))
	before, err := sm.Hash()
	require.NoError(t, err)
	snapshot, err := sm.SnapshotImmutable()
	require.NoError(t, err)

	require.ErrorIs(t, sm.PutWithNodeType(key, minimal, NodeTypeTransactionNoMeta), errItemTooSmall)
	require.ErrorIs(t, sm.Put(key, make([]byte, 8)), errItemTooSmall)
	require.ErrorIs(t, sm.PutItemsAtomically(NewItem(key, minimal), NewItem(sibling, minimal)), errItemTooSmall)
	after, err := sm.Hash()
	require.NoError(t, err)
	require.Equal(t, before, after)

	require.NoError(t, sm.Put(key, minimal))
	require.True(t, sm.HasResidentOnlyLeaves())
	splitRoot, err := sm.Hash()
	require.NoError(t, err)
	store := func(entries []FlushEntry) error { return family.StoreBatch(t.Context(), entries) }
	token := sm.PrepareCleanResidencyRelease()
	require.NotNil(t, token)
	require.NoError(t, sm.StoreDirty(store))
	resident, source := sm.ResidentStateRoot()
	require.Same(t, family, source)
	parent := resident
	for depth := 0; depth < 3; depth++ {
		parent = parent.Child(getBranchAtDepth(key, depth))
	}
	path := parent.Child(getBranchAtDepth(key, 3))
	prefix := append(protocol.HashPrefixLeafNode().Bytes(), minimal...)
	prefix = append(prefix, key[:]...)
	leaf := path.MatchLeaf(prefix)
	require.NotNil(t, leaf)
	require.Equal(t, key, leaf.Item().Key())
	require.Nil(t, parent.Child(getBranchAtDepth(sibling, 3)).MatchLeaf(prefix))
	prefix[4] ^= 1
	require.Nil(t, path.MatchLeaf(prefix))
	replacements := []Family{nil, newMemoryFamily()}
	snapshots := make([]*SHAMap, 0, len(replacements))
	for _, replacement := range replacements {
		fork, err := sm.SnapshotMutable()
		require.NoError(t, err)
		fork.SetFamily(replacement)
		snapshots = append(snapshots, fork)
	}
	require.True(t, sm.AcknowledgeCleanResidencyRelease(token))
	for _, snapshot := range snapshots {
		assertResidencyValues(t, snapshot, map[[32]byte][]byte{key: minimal, sibling: original})
	}
	assertResidencyValues(t, sm, map[[32]byte][]byte{key: minimal, sibling: original})
	backed, err := sm.DetachedMutable()
	require.NoError(t, err)
	require.NoError(t, backed.Put(sibling, original))
	require.NoError(t, backed.StoreDirtyAndRelease(store))
	assertResidencyValues(t, backed, map[[32]byte][]byte{key: minimal, sibling: original})
	require.NoError(t, sm.Delete(sibling))
	require.NoError(t, sm.StoreDirtyAndRelease(store))
	collapsed, err := sm.Hash()
	require.NoError(t, err)
	cold, err := NewFromRootHash(TypeState, collapsed, family)
	require.NoError(t, err)
	_, _, err = cold.Get(key)
	require.ErrorIs(t, err, ErrInvalidNodeData)
	reopened, err := resident.ReopenState(t.Context(), collapsed, family, key)
	require.NoError(t, err)
	require.True(t, reopened.HasResidentOnlyLeaves())
	assertResidencyValues(t, reopened, map[[32]byte][]byte{key: minimal})
	shortPath, _ := sm.ResidentStateRoot()
	reopened, err = shortPath.ReopenState(t.Context(), splitRoot, family, key)
	require.NoError(t, err)
	require.True(t, reopened.HasResidentOnlyLeaves())
	assertResidencyValues(t, reopened, map[[32]byte][]byte{key: minimal, sibling: original})
	_, err = shortPath.ReopenState(t.Context(), before, family, key)
	require.ErrorIs(t, err, ErrInvalidNodeData)
	require.NoError(t, store([]FlushEntry{{Hash: leaf.Hash(), Data: prefix}}))
	_, err = shortPath.ReopenState(t.Context(), splitRoot, family, key)
	require.ErrorIs(t, err, ErrInvalidNodeData)
	prefix[4] ^= 1
	require.NoError(t, store([]FlushEntry{{Hash: leaf.Hash(), Data: prefix}}))
	require.NoError(t, sm.Put(sibling, original))
	require.NoError(t, sm.StoreDirtyAndRelease(store))
	resplitRoot, err := sm.Hash()
	require.NoError(t, err)
	require.Equal(t, splitRoot, resplitRoot)
	require.True(t, sm.HasResidentOnlyLeaves())
	assertResidencyValues(t, sm, map[[32]byte][]byte{key: minimal, sibling: original})
	require.NoError(t, sm.Delete(sibling))
	item, found, err := sm.Get(key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, minimal, item.Data())
	item, found, err = snapshot.Get(key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, original, item.Data())
	require.NoError(t, sm.Put(key, original))
	require.NoError(t, sm.StoreDirtyAndRelease(store))
	require.False(t, sm.HasResidentOnlyLeaves())
	assertResidencyValues(t, sm, map[[32]byte][]byte{key: original})
}

func TestTransactionLeafPromotion(t *testing.T) {
	key, sibling, third := [32]byte{0x12}, [32]byte{0x13}, [32]byte{0x14}
	data := []byte("transaction payload")
	check := func(sm *SHAMap, survivor [32]byte, kind NodeType) {
		t.Helper()
		actual, err := sm.Hash()
		require.NoError(t, err)
		single := New(TypeTransaction)
		require.NoError(t, single.PutWithNodeType(survivor, data, kind))
		expected, err := single.Hash()
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	}
	for _, kinds := range [][2]NodeType{
		{NodeTypeTransactionWithMeta, NodeTypeTransactionWithMeta},
		{NodeTypeTransactionWithMeta, NodeTypeTransactionNoMeta},
		{NodeTypeTransactionNoMeta, NodeTypeTransactionWithMeta},
	} {
		original, incoming := kinds[0], kinds[1]
		sm := New(TypeTransaction)
		require.NoError(t, sm.PutWithNodeType(key, data, original))
		require.NoError(t, sm.PutWithNodeType(sibling, data, incoming))
		fork, err := sm.SnapshotMutable()
		require.NoError(t, err)
		require.NoError(t, sm.Delete(sibling))
		check(sm, key, incoming)
		if original != incoming {
			require.ErrorIs(t, fork.PutWithNodeType(key, data, original), errInvalidType)
		}
		require.NoError(t, fork.PutWithNodeType(key, data, incoming))
		require.NoError(t, fork.Delete(key))
		check(fork, sibling, incoming)
	}

	sm := New(TypeTransaction)
	require.NoError(t, sm.PutWithNodeType(key, data, NodeTypeTransactionWithMeta))
	require.NoError(t, sm.PutWithNodeType(sibling, data, NodeTypeTransactionWithMeta))
	require.NoError(t, sm.PutWithNodeType(third, data, NodeTypeTransactionNoMeta))
	require.NoError(t, sm.Delete(sibling))
	require.NoError(t, sm.Delete(third))
	check(sm, key, NodeTypeTransactionNoMeta)
}

// TestNewLeafNode_RejectsShortPayload pins rippled's minSHAMapItemBytes
// (SHAMapTreeNode.h): a leaf whose item payload is under 12 bytes is
// rejected across all three leaf kinds. The bound is on the payload
// itself — for keyed kinds that is the data after the 32-byte key/tag is
// stripped (matching rippled's post-`s.chop(tag)` check).
func TestNewLeafNode_RejectsShortPayload(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1) // non-zero: account-state rejects a zero key
	}

	ctors := []struct {
		name string
		fn   func(*Item) (*leafNode, error)
	}{
		{"account_state", newAccountStateLeafNode},
		{"transaction", newTransactionLeafNode},
		{"transaction_with_meta", newTransactionWithMetaLeafNode},
	}

	for _, c := range ctors {
		t.Run(c.name, func(t *testing.T) {
			if _, err := c.fn(NewItem(key, make([]byte, 11))); !errors.Is(err, errItemTooSmall) {
				t.Fatalf("11-byte payload: want ErrItemTooSmall, got %v", err)
			}
			if _, err := c.fn(NewItem(key, make([]byte, 12))); err != nil {
				t.Fatalf("12-byte payload: unexpected error %v", err)
			}
		})
	}
}

// TestLeafFromWire_RejectsShortPayload exercises the wire-deserialization
// path actually hit by peer-received SHAMap nodes: the 12-byte minimum is
// measured after the trailing key/tag is stripped, so a node with 11 data
// bytes plus a full key is still rejected as too short.
func TestLeafFromWire_RejectsShortPayload(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}

	// account-state wire = stateData | key(32) | wireType(1)
	buildAS := func(dataLen int) []byte {
		w := make([]byte, 0, dataLen+33)
		w = append(w, make([]byte, dataLen)...)
		w = append(w, key...)
		return append(w, byte(protocol.WireTypeAccountState))
	}
	if _, err := newAccountStateLeafFromWire(buildAS(11)); !errors.Is(err, errItemTooSmall) {
		t.Fatalf("AS 11-byte payload: want ErrItemTooSmall, got %v", err)
	}
	if _, err := newAccountStateLeafFromWire(buildAS(12)); err != nil {
		t.Fatalf("AS 12-byte payload: unexpected error %v", err)
	}

	// transaction (no meta) wire = txData | wireType(1)
	buildTxn := func(dataLen int) []byte {
		return append(make([]byte, dataLen), byte(protocol.WireTypeTransaction))
	}
	if _, err := newTransactionLeafFromWire(buildTxn(11)); !errors.Is(err, errItemTooSmall) {
		t.Fatalf("TXN 11-byte payload: want ErrItemTooSmall, got %v", err)
	}
	if _, err := newTransactionLeafFromWire(buildTxn(12)); err != nil {
		t.Fatalf("TXN 12-byte payload: unexpected error %v", err)
	}
}
