package replaytool

import (
	_ "embed"
	"testing"

	"github.com/stretchr/testify/require"
)

//go:embed testdata/book_step_overshoot_239616.json
var bookStepOvershootFixture []byte

func TestHistoricalBookStepOvershoot(t *testing.T) {
	fixture := parseHistoricalLedgerFixture(t, bookStepOvershootFixture)
	require.Len(t, fixture.Transactions, 11)
	payment := fixture.Transactions[10]
	require.Equal(t, "418C05F5964189714098E458C7B398E2608F51745554612F280A0701A333DF8C", payment.Hash)
	require.Equal(t, "tecPATH_PARTIAL", payment.PeerResult)

	replayHistoricalLedgerFixture(t, fixture)
}
