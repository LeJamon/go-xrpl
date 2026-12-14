package oracle

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/stretchr/testify/require"
)

func TestBuilderCommonOptionsPreservePresence(t *testing.T) {
	alice := jtx.NewAccount("alice")
	built := OracleSet(alice, 7, 946684800).
		Provider("").
		URI("").
		AssetClass("").
		AddPriceNoScale("XRP", "USD", 0).
		Fee(0).
		Sequence(0).
		Flags(0).
		BuildOracleSet()

	require.Equal(t, "0", built.Fee)
	require.NotNil(t, built.Sequence)
	require.Zero(t, *built.Sequence)
	require.NotNil(t, built.Flags)
	require.Zero(t, *built.Flags)
	require.True(t, built.ProviderPresent)
	require.True(t, built.URIPresent)
	require.True(t, built.AssetClassPresent)

	omitted := OracleDelete(alice, 7).BuildOracleDelete()
	require.Equal(t, "10", omitted.Fee)
	require.Nil(t, omitted.Sequence)
	require.Nil(t, omitted.Flags)
}
