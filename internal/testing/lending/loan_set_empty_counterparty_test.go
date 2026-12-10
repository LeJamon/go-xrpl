package lending_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	txsign "github.com/LeJamon/go-xrpl/internal/tx/sign"
)

func TestLoanSetPresentEmptyCounterpartyIsZeroAccount(t *testing.T) {
	f := newLoanValueRangeFixture(t, "XRP")
	set := lending.NewLoanSet(f.borrower.Address, f.brokerID, "1000")
	set.SetPresentFields(map[string]bool{"Counterparty": true})
	seq := f.env.Seq(f.borrower)
	set.GetCommon().Sequence = &seq
	set.GetCommon().Fee = "100"
	set.GetCommon().SigningPubKey = strings.ToUpper(f.borrower.PublicKeyHex())
	sig, err := txsign.SignCounterpartyWithRules(set,
		strings.ToUpper(f.owner.PublicKeyHex()),
		"00"+strings.ToUpper(f.owner.PrivateKeyHex()), f.env.Rules())
	require.NoError(t, err)
	set.GetCommon().CounterpartySignature = sig

	before := loanSetLedgerState(t, f.env)
	result := f.env.SubmitSignedBinary(set)

	require.Equal(t, "terNO_ACCOUNT", result.Code)
	require.False(t, result.Applied)
	require.Equal(t, before, loanSetLedgerState(t, f.env))
}
