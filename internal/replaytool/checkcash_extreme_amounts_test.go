package replaytool

import (
	_ "embed"
	"testing"

	"github.com/stretchr/testify/require"
)

//go:embed testdata/checkcash_extreme_amounts_137257.json
var checkCashExtremeAmountsFixture []byte

func TestHistoricalCheckCashExtremeAmounts(t *testing.T) {
	fixture := parseHistoricalLedgerFixture(t, checkCashExtremeAmountsFixture)
	require.Len(t, fixture.Transactions, 11)
	cashRecord := fixture.Transactions[7]
	require.Equal(t, "77E8CC8977B22B2727F22A570EA8B758EDEE88A5EF5A70FFB6EDFCF7FC4A8082", cashRecord.Hash)
	require.Equal(t, "tesSUCCESS", cashRecord.PeerResult)

	replayHistoricalLedgerFixture(t, fixture)
}
