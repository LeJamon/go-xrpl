package check_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/check"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestCheck_CashFlowOverflowIsNotApplied(t *testing.T) {
	tests := []struct {
		name      string
		qualityIn uint32
		overflow  bool
	}{
		{"quality in 0.4", 400_000_000, true},
		{"quality in 0.6", 600_000_000, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			gw := jtx.NewAccount("gateway")
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			usd := func(mantissa int64, exponent int) tx.Amount {
				return tx.NewIssuedAmount(mantissa, exponent, "USD", gw.Address)
			}

			env.Fund(gw, alice, bob)
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(trustset.TrustLine(alice, "USD", gw, "1000").Build()))
			jtx.RequireTxSuccess(t, env.Submit(trustset.TrustLine(bob, "USD", gw, "1000").QualityIn(test.qualityIn).Build()))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, alice, usd(100, 0)).Build()))
			env.Close()
			checkSeq := env.Seq(alice)
			checkKey := keylet.Check(alice.ID, checkSeq)
			jtx.RequireTxSuccess(t, env.Submit(check.CheckCreate(alice, bob, usd(10, 0)).Build()))
			env.Close()

			bobXRP, bobSeq := env.Balance(bob), env.Seq(bob)
			result := env.Submit(check.CheckCashDeliverMin(bob, check.GetCheckID(alice, checkSeq), usd(1, 0)).Build())

			if !test.overflow {
				jtx.RequireTxSuccess(t, result)
				require.Equal(t, ter.TesSUCCESS, result.Metadata.TransactionResult)
				require.Equal(t, env.BaseFee(), result.Fee)
				env.Close()
				require.Equal(t, bobXRP-env.BaseFee(), env.Balance(bob))
				require.Equal(t, bobSeq+1, env.Seq(bob))
				require.Zero(t, env.IOUBalance(bob, gw, "USD").Compare(usd(10, 0)))
				require.Zero(t, env.IOUBalance(alice, gw, "USD").Compare(usd(90, 0)))
				require.False(t, env.LedgerEntryExists(checkKey))
				return
			}

			require.Equal(t, ter.TefEXCEPTION, result.Result)
			require.False(t, result.Applied)
			require.Zero(t, result.Fee)
			require.Nil(t, result.Metadata)
			env.Close()
			require.Equal(t, bobXRP, env.Balance(bob))
			require.Equal(t, bobSeq, env.Seq(bob))
			require.Zero(t, env.IOUBalance(bob, gw, "USD").Compare(usd(0, 0)))
			require.Zero(t, env.IOUBalance(alice, gw, "USD").Compare(usd(100, 0)))
			require.True(t, env.LedgerEntryExists(checkKey))
			require.Equal(t, float64(1000), env.Limit(bob, gw, "USD"))

			aliceXRP, aliceSeq := env.Balance(alice), env.Seq(alice)
			paid := env.Submit(payment.PayIssued(alice, bob, usd(4_999_999_999_999_999, 80)).
				SendMax(usd(10, 0)).PartialPayment().Build())
			jtx.RequireTxClaimed(t, paid, "tecINTERNAL")
			require.Equal(t, ter.TecINTERNAL, paid.Metadata.TransactionResult)
			require.Equal(t, env.BaseFee(), paid.Fee)
			env.Close()
			require.Equal(t, aliceXRP-env.BaseFee(), env.Balance(alice))
			require.Equal(t, aliceSeq+1, env.Seq(alice))
			require.Zero(t, env.IOUBalance(bob, gw, "USD").Compare(usd(0, 0)))
			require.Zero(t, env.IOUBalance(alice, gw, "USD").Compare(usd(100, 0)))
		})
	}
}
