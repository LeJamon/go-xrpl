package amm_test

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	ammtest "github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/require"
)

func TestAMMDepositEPricePreflight(t *testing.T) {
	alice, issuer := jtx.NewAccount("ammprice-qa"), jtx.NewAccount("ep-issuer")
	usd := tx.Asset{Currency: "USD", Issuer: issuer.Address}
	amount := func(currency string, value int64) tx.Amount {
		if currency == "XRP" {
			return tx.NewXRPAmount(value)
		}
		return tx.NewIssuedAmountFromFloat64(float64(value), currency, issuer.Address)
	}
	check := func(t *testing.T, deposit, price tx.Amount, modern, disabled, extraFlag bool, want ter.Result) {
		t.Helper()
		env := jtx.NewTestEnvWithTxQ(t, txq.StandaloneConfig())
		if modern {
			env.EnableFeature("MPTokensV2")
		} else {
			env.DisableFeature("MPTokensV2")
		}
		if disabled {
			env.DisableFeature("AMM")
		}
		env.FundAmountNoRipple(alice, 2_000_000_000)
		env.FundAmountNoRipple(issuer, 2_000_000_000)
		env.CloseToParentCloseTime(835360800)
		balance, seq := env.Balance(alice), env.Seq(alice)
		for _, direct := range []bool{true, false} {
			env.SetBypassTxQ(direct)
			builder := ammtest.AMMDeposit(alice, ammtest.XRP(), usd).LimitLPToken().Amount(deposit).EPrice(price)
			if extraFlag {
				builder.SingleAsset()
			}
			res := env.SubmitSignedBinary(builder.Build())
			require.Equal(t, want, res.Result, "direct=%t", direct)
			require.False(t, res.Applied)
			require.False(t, res.Queued)
			require.Zero(t, res.Fee)
			require.Nil(t, res.Metadata)
			require.Zero(t, env.TxQMetrics().TxCount)
			require.Equal(t, balance, env.Balance(alice))
			require.Equal(t, seq, env.Seq(alice))
			require.Zero(t, env.Ledger().TxCount())
		}
		env.Close()
		require.Zero(t, env.LastClosedLedger().TxCount())
	}
	for _, pair := range [][2]string{{"USD", "XRP"}, {"XRP", "USD"}, {"USD", "EUR"}, {"XRP", "EUR"}} {
		for _, n := range []int64{0, 1} {
			for _, p := range []int64{-1, 0, 1} {
				t.Run(fmt.Sprintf("%s%d_%s%d", pair[0], n, pair[1], p), func(t *testing.T) {
					check(t, amount(pair[0], n), amount(pair[1], p), false, false, false, ter.TemBAD_AMM_TOKENS)
				})
			}
		}
	}
	for _, tc := range []struct {
		name                        string
		deposit, price              tx.Amount
		modern, disabled, extraFlag bool
		want                        ter.Result
	}{
		{name: "same asset zero", deposit: amount("USD", 0), price: amount("USD", 0), want: ter.TemBAD_AMOUNT},
		{name: "same asset negative", deposit: amount("XRP", 1), price: amount("XRP", -1), want: ter.TemBAD_AMOUNT},
		{name: "negative deposit", deposit: amount("USD", -1), price: amount("XRP", 0), want: ter.TemBAD_AMOUNT},
		{name: "valid price", deposit: amount("USD", 0), price: amount("USD", 1), want: ter.TerNO_AMM},
		{name: "modern zero", deposit: amount("USD", 0), price: amount("XRP", 0), modern: true, want: ter.TemBAD_AMOUNT},
		{name: "modern negative", deposit: amount("USD", 1), price: amount("EUR", -1), modern: true, want: ter.TemBAD_AMOUNT},
		{name: "modern positive", deposit: amount("USD", 0), price: amount("XRP", 1), modern: true, want: ter.TerNO_AMM},
		{name: "two modes", deposit: amount("USD", 0), price: amount("XRP", 0), extraFlag: true, want: ter.TemMALFORMED},
		{name: "AMM disabled", deposit: amount("USD", 0), price: amount("XRP", 0), disabled: true, want: ter.TemDISABLED},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, tc.deposit, tc.price, tc.modern, tc.disabled, tc.extraFlag, tc.want) })
	}
}
