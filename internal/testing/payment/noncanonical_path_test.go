package payment

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

// TestPaymentNonCanonicalPathElement checks the fixCleanup3_5_0 preflight
// check on path elements. A zero account or zero issuer sets no type bit in
// rippled's STPathElement, so the element counts as None. The destination is
// not funded, so only the preflight check can stop the payment before the fee
// is charged: preflight returns temBAD_PATH and nothing changes.
// Reference: rippled Payment.cpp preflight (isCanonical, fixCleanup3_5_0).
func TestPaymentNonCanonicalPathElement(t *testing.T) {
	elements := map[string]payment.PathStep{
		"zero account": {Account: protocol.ZeroAccount},
		"zero issuer":  {Issuer: protocol.ZeroAccount},
	}
	for name, element := range elements {
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("fixCleanup3_5_0")
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			gw := jtx.NewAccount("gw")
			env.FundAmount(alice, uint64(jtx.XRP(10000)))
			env.FundAmount(gw, uint64(jtx.XRP(10000)))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(trust(alice, gw, "USD", 1000)))
			env.Close()

			before := env.Balance(alice)
			seq := env.Seq(alice)
			usd := tx.NewIssuedAmountFromFloat64(50, "USD", gw.Address)
			result := env.Submit(PayIssued(alice, bob, usd).Paths([][]payment.PathStep{{issuerPath(gw), element}}).Build())

			require.Equal(t, "temBAD_PATH", result.Code, result.Message)
			require.Equal(t, before, env.Balance(alice))
			require.Equal(t, seq, env.Seq(alice))
		})
	}
}
