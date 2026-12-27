package payment

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txpayment "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/stretchr/testify/require"
)

func newXRPPathLoopEnv(t *testing.T, currencies ...string) (*jtx.TestEnv, *jtx.Account, *jtx.Account, *jtx.Account) {
	t.Helper()

	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	gw := jtx.NewAccount("gw")

	env.FundAmount(alice, uint64(jtx.XRP(10_000)))
	env.FundAmount(bob, uint64(jtx.XRP(10_000)))
	env.FundAmount(gw, uint64(jtx.XRP(10_000)))
	env.Close()

	for _, currency := range currencies {
		result := env.Submit(trust(alice, gw, currency, 1_000))
		jtx.RequireTxSuccess(t, result)
		result = env.Submit(trust(bob, gw, currency, 1_000))
		jtx.RequireTxSuccess(t, result)
	}
	env.Close()

	for _, currency := range currencies {
		amount := tx.NewIssuedAmountFromFloat64(100, currency, gw.Address)
		result := env.Submit(PayIssued(gw, alice, amount).Build())
		jtx.RequireTxSuccess(t, result)
	}
	env.Close()

	return env, alice, bob, gw
}

func TestXRPPathLoop_Start(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD", "EUR")
	xrp100 := tx.NewXRPAmount(jtx.XRP(100))
	usd100 := tx.NewIssuedAmountFromFloat64(100, "USD", gw.Address)
	eur100 := tx.NewIssuedAmountFromFloat64(100, "EUR", gw.Address)

	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, usd100, xrp100))
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, xrp100, usd100))
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, eur100, xrp100))
	env.Close()

	paths := [][]txpayment.PathStep{{
		issuePath("USD", gw),
		currencyPath("XRP"),
		issuePath("EUR", gw),
	}}
	result := env.Submit(PayIssued(alice, bob,
		tx.NewIssuedAmountFromFloat64(1, "EUR", gw.Address),
	).SendMax(tx.NewXRPAmount(jtx.XRP(1))).Paths(paths).NoDirectRipple().Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH_LOOP)
}

func TestXRPPathLoop_End(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD", "EUR")
	xrp100 := tx.NewXRPAmount(jtx.XRP(100))
	usd100 := tx.NewIssuedAmountFromFloat64(100, "USD", gw.Address)
	eur100 := tx.NewIssuedAmountFromFloat64(100, "EUR", gw.Address)

	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, usd100, xrp100))
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, xrp100, eur100))
	env.Close()

	paths := [][]txpayment.PathStep{{
		currencyPath("XRP"),
		issuePath("USD", gw),
		currencyPath("XRP"),
	}}
	result := env.Submit(Pay(alice, bob, uint64(jtx.XRP(1))).
		SendMax(tx.NewIssuedAmountFromFloat64(1, "EUR", gw.Address)).
		Paths(paths).
		NoDirectRipple().
		Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH_LOOP)
}

func TestXRPPathLoop_Middle(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD", "EUR", "JPY")
	xrp100 := tx.NewXRPAmount(jtx.XRP(100))
	usd100 := tx.NewIssuedAmountFromFloat64(100, "USD", gw.Address)
	eur100 := tx.NewIssuedAmountFromFloat64(100, "EUR", gw.Address)
	jpy100 := tx.NewIssuedAmountFromFloat64(100, "JPY", gw.Address)

	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, xrp100, usd100))
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, eur100, xrp100))
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, xrp100, eur100))
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(alice, jpy100, xrp100))
	env.Close()

	paths := [][]txpayment.PathStep{{
		currencyPath("XRP"),
		issuePath("EUR", gw),
		currencyPath("XRP"),
		issuePath("JPY", gw),
	}}
	result := env.Submit(PayIssued(alice, bob,
		tx.NewIssuedAmountFromFloat64(1, "JPY", gw.Address),
	).SendMax(tx.NewIssuedAmountFromFloat64(1, "USD", gw.Address)).Paths(paths).NoDirectRipple().Build())
	jtx.RequireTxFail(t, result, jtx.TemBAD_PATH_LOOP)
}

func TestXRPBookRejectsExplicitAccountAfterIt(t *testing.T) {
	env, alice, bob, gw := newXRPPathLoopEnv(t, "USD")
	carol := jtx.NewAccount("carol")
	env.FundAmount(carol, uint64(jtx.XRP(10_000)))
	env.Close()
	usd := func(value float64) tx.Amount { return tx.NewIssuedAmountFromFloat64(value, "USD", gw.Address) }
	jtx.RequireTxSuccess(t, env.CreatePassiveOffer(bob, tx.NewXRPAmount(jtx.XRP(100)), usd(100)))
	env.Close()

	for _, tc := range []struct {
		name        string
		destination *jtx.Account
		path        []txpayment.PathStep
		want        string
	}{
		{"other account", carol, []txpayment.PathStep{currencyPath("XRP"), accountPath(bob)}, jtx.TemBAD_PATH},
		{"destination", carol, []txpayment.PathStep{currencyPath("XRP"), accountPath(carol)}, jtx.TemBAD_PATH},
		{"destination after a longer path", carol, []txpayment.PathStep{accountPath(gw), currencyPath("XRP"), accountPath(carol)}, jtx.TemBAD_PATH},
		{"issuer as destination", gw, []txpayment.PathStep{currencyPath("XRP"), accountPath(gw)}, jtx.TemBAD_PATH},
		{"no account", carol, []txpayment.PathStep{currencyPath("XRP")}, jtx.TesSUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aliceXRP, aliceSeq := env.Balance(alice), env.Seq(alice)
			destinationXRP := env.Balance(tc.destination)
			aliceUSD := env.BalanceIOU(alice, "USD", gw)

			result := env.Submit(Pay(alice, tc.destination, uint64(jtx.XRP(1))).
				SendMax(usd(2)).
				Paths([][]txpayment.PathStep{tc.path}).
				NoDirectRipple().
				Build())

			require.Equal(t, tc.want, result.Code)
			if tc.want == jtx.TesSUCCESS {
				require.True(t, result.Applied)
				require.Equal(t, aliceXRP-env.BaseFee(), env.Balance(alice))
				require.Equal(t, destinationXRP+uint64(jtx.XRP(1)), env.Balance(tc.destination))
				jtx.RequireIOUBalance(t, env, alice, gw, "USD", aliceUSD-1)
				return
			}
			require.False(t, result.Applied)
			require.Equal(t, aliceXRP, env.Balance(alice))
			require.Equal(t, aliceSeq, env.Seq(alice))
			require.Equal(t, destinationXRP, env.Balance(tc.destination))
			jtx.RequireIOUBalance(t, env, alice, gw, "USD", aliceUSD)
		})
	}
}
