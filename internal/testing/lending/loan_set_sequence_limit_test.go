package lending_test

import (
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func setPenultimateLoanSequence(t *testing.T, f *xrpVaultFixture) {
	t.Helper()
	broker := decodeLendingEntry(t, f.env, f.brokerKey)
	broker["LoanSequence"] = uint32(math.MaxUint32 - 1)
	data, err := binarycodec.EncodeDecodedFields(broker)
	require.NoError(t, err)
	require.NoError(t, f.env.Ledger().Update(f.brokerKey, data))
}

func TestLoanSetFailsWhenBrokerLoanSequenceWraps(t *testing.T) {
	f := newXRPVaultFixture(t, vaultVersionLegacy, nil, 2_000)
	setPenultimateLoanSequence(t, f)
	jtx.RequireTxSuccess(t, f.submitLoan("1000", nil))
	require.True(t, f.env.LedgerEntryExists(keylet.Loan(f.brokerKey.Key, math.MaxUint32-1)))
	requireLoanSequenceWrap(t, f, func() jtx.TxResult {
		return f.submitLoan("1000", nil)
	})
}

func requireLoanSequenceWrap(t *testing.T, f *xrpVaultFixture, submit func() jtx.TxResult) {
	t.Helper()
	vault := decodeLendingEntry(t, f.env, f.vaultKey)
	broker := decodeLendingEntry(t, f.env, f.brokerKey)
	require.Equal(t, uint32(math.MaxUint32), broker["LoanSequence"])
	balance, sequence := f.env.Balance(f.borrower), f.env.Seq(f.borrower)
	result := submit()
	jtx.RequireTxClaimed(t, result, ter.TecMAX_SEQUENCE_REACHED.String())
	require.Equal(t, balance-result.Fee, f.env.Balance(f.borrower))
	require.Equal(t, sequence+1, f.env.Seq(f.borrower))
	require.False(t, f.env.LedgerEntryExists(keylet.Loan(f.brokerKey.Key, math.MaxUint32)))
	require.Equal(t, vault, decodeLendingEntry(t, f.env, f.vaultKey))
	require.Equal(t, broker, decodeLendingEntry(t, f.env, f.brokerKey))
}

func TestLoanSetSequenceWrapAfterDebtCheckBeforeVaultAssociation(t *testing.T) {
	f := newXRPVaultFixture(t, vaultVersionLegacy, nil, 6_000_000_000_000_000)
	setPenultimateLoanSequence(t, f)
	jtx.RequireTxSuccess(t, f.submitLoan("1600000000000000", withThirtyYearsInterest))
	f.env.Close()

	// Both totals overflow for the larger loan. Only the vault total overflows for the smaller one.
	requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
		return f.submitLoan("1700000000000000", withThirtyYearsInterest)
	})
	requireLoanSequenceWrap(t, f, func() jtx.TxResult {
		return f.submitLoan("1600000000000000", withThirtyYearsInterest)
	})
}
