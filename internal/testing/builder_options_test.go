package jtx

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestBuilderOptionsApply(t *testing.T) {
	sequence := uint32(7)
	options := BuilderOptions{Fee: 42, Sequence: &sequence}

	first := &tx.Common{}
	options.Apply(first)
	*first.Sequence = 9

	second := &tx.Common{}
	options.Apply(second)

	require.Equal(t, "42", first.Fee)
	require.Equal(t, "42", second.Fee)
	require.Equal(t, uint32(9), *first.Sequence)
	require.Equal(t, uint32(7), sequence)
	require.Equal(t, uint32(7), *second.Sequence)
	require.NotSame(t, first.Sequence, second.Sequence)

	zero := uint32(0)
	explicitZero := &tx.Common{}
	BuilderOptions{Fee: 0, Sequence: &zero}.Apply(explicitZero)
	require.Equal(t, "0", explicitZero.Fee)
	require.NotNil(t, explicitZero.Sequence)
	require.Zero(t, *explicitZero.Sequence)

	omitted := &tx.Common{}
	BuilderOptions{Fee: 10}.Apply(omitted)
	require.Equal(t, "10", omitted.Fee)
	require.Nil(t, omitted.Sequence)
}
