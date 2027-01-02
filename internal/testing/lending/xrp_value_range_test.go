package lending_test

import (
	"math"
	"strconv"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/stretchr/testify/require"
)

func withThirtyYearsInterest(set *lending.LoanSet) {
	rate, interval := uint32(100_000), uint32(943_000_000)
	set.InterestRate, set.PaymentInterval = &rate, &interval
}

func requireExceptionWithoutWrites(t *testing.T, env *jtx.TestEnv, submit func() jtx.TxResult) {
	t.Helper()
	before := loanSetLedgerState(t, env)
	result := submit()
	require.Equal(t, ter.TefEXCEPTION.String(), result.Code)
	require.False(t, result.Applied)
	require.Equal(t, before, loanSetLedgerState(t, env))
}

func TestLoanSetAccruedXRPAboveMaximum(t *testing.T) {
	for _, tc := range []struct {
		name      string
		principal string
		fullCover bool
	}{
		{name: "assets total", principal: "1600000000000000"},
		{name: "debt total", principal: "1700000000000000"},
		{name: "minimum cover", principal: "1700000000000000", fullCover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newXRPVaultFixture(t, vaultVersionLegacy, func(set *lending.LoanBrokerSet) {
				if rate := uint32(100_000); tc.fullCover {
					set.CoverRateMinimum, set.CoverRateLiquidation = &rate, &rate
				}
			}, 6_000_000_000_000_000)
			if tc.fullCover {
				const cover = 50_000_000_000_000_000
				f.env.Pay(f.owner, cover)
				jtx.RequireTxSuccess(t, f.env.Submit(lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, tx.NewXRPAmount(cover))))
			}
			jtx.RequireTxSuccess(t, f.submitLoan("1600000000000000", withThirtyYearsInterest))
			f.env.Close()

			requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
				return f.submitLoan(tc.principal, withThirtyYearsInterest)
			})
		})
	}
}

func TestLoanSetTotalValueAboveXRPMaximum(t *testing.T) {
	for version, name := range vaultVersionNames {
		t.Run(name, func(t *testing.T) {
			f := newXRPVaultFixture(t, version, nil, 3_300_000_000_000_000)
			requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
				return f.submitLoan("3300000000000000", withThirtyYearsInterest)
			})
		})
	}
}

func TestVaultDepositAssetsTotalAboveXRPMaximum(t *testing.T) {
	f := newXRPVaultFixture(t, vaultVersionLegacy, nil, 6_000_000_000_000_000)
	jtx.RequireTxSuccess(t, f.submitLoan("1600000000000000", withThirtyYearsInterest))
	const deposit = 47_000_000_000_000_000
	f.env.Pay(f.owner, deposit)

	requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
		return f.env.Submit(vault.NewVaultDeposit(f.owner.Address, f.vaultID, tx.NewXRPAmount(deposit)))
	})
}

func TestVaultDepositXRPShortfallBeforeTotalOverflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		open bool
		want ter.Result
	}{
		{"open", true, ter.TelFAILED_PROCESSING},
		{"closed", false, ter.TecFAILED_PROCESSING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newXRPVaultFixture(t, vaultVersionLegacy, nil, 6_000_000_000_000_000)
			jtx.RequireTxSuccess(t, f.submitLoan("1600000000000000", withThirtyYearsInterest))
			const amount = 47_000_000_000_000_000
			holder := f.holders[0]
			f.env.Pay(holder, amount)
			balance, sequence := f.env.Balance(holder), f.env.Seq(holder)
			before := f.vault()

			// Leave less than the deposit even after rounding it down to whole shares.
			fee := balance - amount + 1_000
			deposit := vault.NewVaultDeposit(holder.Address, f.vaultID, tx.NewXRPAmount(amount))
			deposit.Common.Fee = strconv.FormatUint(fee, 10)
			f.env.SetOpenLedger(tc.open)
			result := f.env.Submit(deposit)
			require.Equal(t, tc.want.String(), result.Code)
			require.Equal(t, !tc.open, result.Applied)
			if !tc.open {
				balance -= fee
				sequence++
			}
			require.Equal(t, balance, f.env.Balance(holder))
			require.Equal(t, sequence, f.env.Seq(holder))
			require.Equal(t, before, f.vault())
		})
	}
}

func TestLoanPayLateInterestAboveXRPMaximum(t *testing.T) {
	const twentyFiveYears = 25 * 365 * 24 * 60 * 60
	const principal = 5_000_000_000_000_000
	f := newXRPVaultFixture(t, vault.VaultVersionFixedPrecision, nil, principal)
	jtx.RequireTxSuccess(t, f.submitLoan("5000000000000000", func(set *lending.LoanSet) {
		rate := uint32(100_000)
		set.LateInterestRate = &rate
	}))
	f.closePastDue(twentyFiveYears)

	requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
		pay := lending.NewLoanPay(f.borrower.Address, f.loanID(), tx.NewXRPAmount(principal))
		flags := lending.TfLoanLatePayment
		pay.GetCommon().Flags = &flags
		return f.env.Submit(pay)
	})
}

func TestLoanBrokerCoverDepositAboveAssetMaximum(t *testing.T) {
	t.Run("XRP", func(t *testing.T) {
		f := newXRPVaultFixture(t, vault.VaultVersionFixedPrecision, nil, 1_000)
		jtx.RequireTxSuccess(t, f.env.Submit(lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, tx.NewXRPAmount(1))))
		requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
			return f.env.Submit(lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, tx.NewXRPAmount(100_000_000_000_000_000)))
		})
	})
	t.Run("MPT", func(t *testing.T) {
		f := newLoanSetAssetFixtureWithEnv(t, newVersionedLendingEnv(t, vault.VaultVersionFixedPrecision), "MPT", true)
		f.createHolding(f.owner)
		f.fundHolding(f.owner, 1_000)
		jtx.RequireTxSuccess(t, f.env.Submit(lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, f.amount(1_000))))
		requireExceptionWithoutWrites(t, f.env, func() jtx.TxResult {
			return f.env.Submit(lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, f.amount(math.MaxInt64)))
		})
	})
}
