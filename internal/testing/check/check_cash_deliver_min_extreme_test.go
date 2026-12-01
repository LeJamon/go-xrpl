package check_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/check"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// A DeliverMin cash requests half the largest IOU value, never the check's
// SendMax: with the maximum 2.0 transfer rate the reverse pass doubles the
// request, and doubling a SendMax near the IOU ceiling overflows (testnet
// ledger 137257 forked on this).
func TestCheck_CashDeliverMinNearIOUCeilingWithMaxTransferRate(t *testing.T) {
	env := jtx.NewTestEnv(t)

	gw := jtx.NewAccount("gateway")
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	usd := func(mantissa int64, exponent int) tx.Amount {
		return tx.NewIssuedAmount(mantissa, exponent, "USD", gw.Address)
	}
	ceiling := usd(9_999_999_999_999_999, 80)

	env.Fund(gw, alice, bob)
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(alice, ceiling).Build()))
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(bob, ceiling).Build()))
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, alice, usd(1_000_000_000_000_000, 79)).Build()))
	env.Close()
	env.SetTransferRate(gw, 2_000_000_000)
	env.Close()

	seq := env.Seq(alice)
	chkID := check.GetCheckID(alice, seq)
	jtx.RequireTxSuccess(t, env.Submit(check.CheckCreate(alice, bob, usd(6_000_000_000_000_000, 80)).Build()))
	env.Close()

	result := env.Submit(check.CheckCashDeliverMin(bob, chkID, usd(1_000_000_000_000_000, -96)).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// alice's 1e94 pays the 2.0 transfer fee, so bob receives 5e93.
	requireDeliveredAmount(t, result, usd(5_000_000_000_000_000, 78))
	require.False(t, env.LedgerEntryExists(keylet.Check(alice.ID, seq)), "the cashed check must be deleted")
}
