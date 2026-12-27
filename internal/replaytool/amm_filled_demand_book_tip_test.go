package replaytool

import (
	_ "embed"
	"testing"

	"github.com/stretchr/testify/require"
)

//go:embed testdata/amm_filled_demand_book_tip_99227077.json
var ammFilledDemandBookTipFixture []byte

func TestHistoricalAMMFilledDemandLeavesBookTipUntouched(t *testing.T) {
	fixture := parseHistoricalLedgerFixture(t, ammFilledDemandBookTipFixture)
	require.Len(t, fixture.Transactions, 1)

	replayHistoricalLedgerFixture(t, fixture)
}
