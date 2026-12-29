package amm_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestAMMDepositLimitsCompareExactDrops(t *testing.T) {
	bank, provider := jtx.NewAccount("dock"), jtx.NewAccount("harbor")
	xrp, dollar := amm.XRP(), tx.Asset{Currency: "USD", Issuer: bank.Address}
	usd := func(mantissa int64, exponent int) tx.Amount {
		return state.NewIssuedAmountFromValue(mantissa, exponent, dollar.Currency, dollar.Issuer)
	}
	type lpFunc func(string) tx.Amount
	oneAsset := func(limit int64, lp lpFunc) tx.Transaction {
		return amm.AMMDeposit(provider, xrp, dollar).
			Amount(tx.NewXRPAmount(limit)).LPTokenOut(lp("7107056860390.38")).OneAssetLPToken().Build()
	}
	firstMinimum := func(limit int64, lp lpFunc) tx.Transaction {
		return amm.AMMDeposit(provider, xrp, dollar).
			Amount(tx.NewXRPAmount(limit)).Amount2(usd(1, 0)).LPTokenOut(lp("20000000000000")).LPToken().Build()
	}
	secondMinimum := func(limit int64, lp lpFunc) tx.Transaction {
		return amm.AMMDeposit(provider, dollar, xrp).
			Amount(usd(1, 0)).Amount2(tx.NewXRPAmount(limit)).LPTokenOut(lp("20000000000000")).LPToken().Build()
	}
	firstLimit := func(limit int64, _ lpFunc) tx.Transaction {
		return amm.AMMDeposit(provider, xrp, dollar).
			Amount(tx.NewXRPAmount(limit)).Amount2(usd(3_123_456_789_012_345, -5)).TwoAsset().Build()
	}
	secondLimit := func(limit int64, _ lpFunc) tx.Transaction {
		return amm.AMMDeposit(provider, dollar, xrp).
			Amount(usd(3_123_456_789_012_345, -5)).Amount2(tx.NewXRPAmount(limit)).TwoAsset().Build()
	}

	for _, tc := range []struct {
		name    string
		deposit func(int64, lpFunc) tx.Transaction
		limit   int64
		want    ter.Result
	}{
		{"one asset at the quote", oneAsset, 10_000_000_000_000_010, ter.TesSUCCESS},
		{"one asset below the quote", oneAsset, 10_000_000_000_000_006, ter.TecAMM_FAILED},
		{"first minimum at the deposit", firstMinimum, 12_649_110_640_673_520, ter.TesSUCCESS},
		{"first minimum above the deposit", firstMinimum, 12_649_110_640_673_524, ter.TecAMM_FAILED},
		{"second minimum at the deposit", secondMinimum, 12_649_110_640_673_520, ter.TesSUCCESS},
		{"second minimum above the deposit", secondMinimum, 12_649_110_640_673_524, ter.TecAMM_FAILED},
		{"two assets, first limit at the deposit", firstLimit, 12_493_827_156_049_380, ter.TesSUCCESS},
		{"two assets, first limit below the deposit", firstLimit, 12_493_827_156_049_376, ter.TecAMM_FAILED},
		{"two assets, second limit at the deposit", secondLimit, 12_493_827_156_049_380, ter.TesSUCCESS},
		{"two assets, second limit below the deposit", secondLimit, 12_493_827_156_049_376, ter.TecAMM_FAILED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			for _, name := range []string{"SingleAssetVault", "LendingProtocol", "MPTokensV2"} {
				env.DisableFeature(name)
			}
			env.FundAmount(provider, 45_000_000_000_000_000)
			env.FundAmount(bank, 5_000_000_000)
			env.Close()
			for _, setup := range []tx.Transaction{
				trustset.TrustSet(provider, usd(1, 13)).Build(),
				payment.PayIssued(bank, provider, usd(1, 12)).Build(),
				amm.AMMCreate(provider, tx.NewXRPAmount(20_000_000_000_000_000), usd(5_000_000_000_000_001, -5)).Fee("50000000").Build(),
			} {
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(setup))
				env.Close()
			}
			lpt := env.ReadAMMData(xrp, dollar).LPTokenBalance
			lp := func(value string) tx.Amount {
				amount, err := state.NewIssuedAmountFromDecimalString(value, lpt.Currency, lpt.Issuer)
				require.NoError(t, err)
				return amount
			}
			pool := amm.AMMAccount(t, env, xrp, dollar)
			before := env.AMMPoolXRP(pool)

			result := env.SubmitSignedBinary(tc.deposit(tc.limit, lp))
			require.Equal(t, tc.want.String(), result.Code)
			deposited := int64(env.AMMPoolXRP(pool) - before)
			if tc.want == ter.TesSUCCESS {
				require.Equal(t, tc.limit, deposited)
			} else {
				require.Zero(t, deposited)
			}
		})
	}
}
