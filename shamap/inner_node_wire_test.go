package shamap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/protocol"
)

func TestCompressedInnerNodeIgnoresZeroHashBranch(t *testing.T) {
	source := New(TypeState)
	require.NoError(t, source.Put([32]byte{0x10}, make([]byte, 12)))
	require.NoError(t, source.Put([32]byte{0x11}, make([]byte, 12)))
	hash, err := source.Hash()
	require.NoError(t, err)
	nodes, err := source.WalkWireNodes()
	require.NoError(t, err)

	synced := New(TypeState)
	require.NoError(t, synced.StartSync())
	for _, node := range nodes {
		id, err := ParseNodeID(node.NodeID)
		require.NoError(t, err)
		if id.IsRoot() {
			require.NoError(t, synced.AddRootNode(hash, node.Data))
			continue
		}
		data := node.Data
		if protocol.WireType(data[len(data)-1]) == protocol.WireTypeCompressedInner {
			data = append(append(make([]byte, 32), 0x07), data...)
		}
		result, err := synced.AddKnownNodeByID(id, data)
		require.NoError(t, err)
		require.Equal(t, NodeUseful, result)
	}

	require.Empty(t, synced.GetMissingNodes(0, nil))
	require.NoError(t, synced.FinishSync())
}
