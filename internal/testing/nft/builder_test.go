package nft

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/stretchr/testify/require"
)

func TestBuilderBuildsDoNotAliasSequence(t *testing.T) {
	alice := jtx.NewAccount("alice")
	builder := NFTokenMint(alice, 7).Sequence(1)

	first := builder.BuildNFTokenMint()
	builder.Sequence(2)
	second := builder.BuildNFTokenMint()

	require.Equal(t, uint32(1), *first.Sequence)
	require.Equal(t, uint32(2), *second.Sequence)
	require.NotSame(t, first.Sequence, second.Sequence)
}
