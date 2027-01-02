package lending_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func paidOffLegacyXRPFixture(t *testing.T) *xrpVaultFixture {
	t.Helper()
	f := newXRPVaultFixture(t, vaultVersionLegacy, nil, 10_000_000)
	jtx.RequireTxSuccess(t, f.submitLoan("1", nil))
	pay := lending.NewLoanPay(f.borrower.Address, f.loanID(), tx.NewXRPAmount(1))
	pay.GetCommon().Fee = "20"
	jtx.RequireTxSuccess(t, f.env.Submit(pay))
	return f
}

func TestLoanDeleteRejectsOutOfRangeLegacyXRPVaultTotal(t *testing.T) {
	f := paidOffLegacyXRPFixture(t)
	fields := decodeLendingEntry(t, f.env, f.vaultKey)
	fields["AssetsTotal"] = "100000000000000001"
	data, err := binarycodec.EncodeDecodedFields(fields)
	require.NoError(t, err)
	require.NoError(t, f.env.Ledger().Update(f.vaultKey, data))

	before := loanSetLedgerState(t, f.env)
	balance, sequence := f.env.Balance(f.borrower), f.env.Seq(f.borrower)
	result := f.env.Submit(lending.NewLoanDelete(f.borrower.Address, f.loanID()))

	require.Equal(t, ter.TefEXCEPTION.String(), result.Code)
	require.True(t, result.ApplyInvoked)
	require.False(t, result.Applied)
	require.Zero(t, result.Fee)
	require.Nil(t, result.Metadata)
	require.Equal(t, balance, f.env.Balance(f.borrower))
	require.Equal(t, sequence, f.env.Seq(f.borrower))
	require.Equal(t, before, loanSetLedgerState(t, f.env))
}

func TestLoanDeleteAllowsValidLegacyXRPVaultTotal(t *testing.T) {
	f := paidOffLegacyXRPFixture(t)
	jtx.RequireTxSuccess(t, f.env.Submit(lending.NewLoanDelete(f.borrower.Address, f.loanID())))
	require.False(t, f.env.LedgerEntryExists(f.loanKey))
}
