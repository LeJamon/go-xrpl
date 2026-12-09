package oversizemeta_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txpayment "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/stretchr/testify/require"
)

// A payment whose metadata would serialize past the largest VL length
// (918744 bytes) fails tecOVERSIZE even though it touches far fewer than the
// 5200 entries the entry cap allows. Shape of testnet ledger 160489: one owner
// sells 1-unit offers along AAA -> BBB -> CCC -> USD.
func TestOversizeMetaBytesBelowEntryCap(t *testing.T) {
	const offersPerBook = 990

	env := jtx.NewTestEnv(t)
	env.EnableOpenLedgerReplay()
	gw := jtx.NewAccount("gw")
	owner := jtx.NewAccount("owner")
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	env.FundAmount(gw, 1_000_000_000_000)
	env.FundAmount(owner, 1_000_000_000_000)
	env.FundAmount(alice, 1_000_000_000_000)
	env.FundAmount(bob, 1_000_000_000_000)
	env.Close()

	for _, c := range []string{"AAA", "BBB", "CCC", "USD"} {
		env.Trust(owner, gw.IOU(c, 1_000_000))
		env.Trust(alice, gw.IOU(c, 1_000_000))
		env.Trust(bob, gw.IOU(c, 1_000_000))
	}
	env.Close()
	for _, c := range []string{"BBB", "CCC", "USD"} {
		jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, owner, gw.IOU(c, 3*offersPerBook)).Build()))
	}
	jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, alice, gw.IOU("AAA", 3*offersPerBook)).Build()))
	env.Close()

	for _, hop := range [][2]string{{"AAA", "BBB"}, {"BBB", "CCC"}, {"CCC", "USD"}} {
		for range offersPerBook {
			jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreate(owner, gw.IOU(hop[0], 1), gw.IOU(hop[1], 1)).Build()))
		}
		env.Close()
	}

	pay := func(amount float64) tx.Transaction {
		return payment.PayIssued(alice, bob, gw.IOU("USD", amount)).
			SendMax(gw.IOU("AAA", amount)).
			Paths([][]txpayment.PathStep{{
				{Currency: "BBB", Issuer: gw.Address},
				{Currency: "CCC", Issuer: gw.Address},
			}}).
			PartialPayment().
			Build()
	}

	jtx.RequireTxSuccess(t, env.Submit(pay(10)))
	env.Close()

	// The rest of the books is ~2.9k offers and their pages, well under 5200
	// entries, but its metadata (~1.1 KB per USD) would exceed 918744 bytes.
	large := pay(offersPerBook)
	jtx.RequireTxSuccess(t, env.Submit(large))
	env.Close()
	id, err := tx.ComputeTransactionHash(large)
	require.NoError(t, err)
	leaf, found, err := env.LastClosedLedger().GetTransaction(id)
	require.NoError(t, err)
	require.True(t, found)
	_, rawMeta, err := tx.SplitTxWithMetaBlobStrict(leaf)
	require.NoError(t, err)
	meta, err := binarycodec.DecodeBytes(rawMeta)
	require.NoError(t, err)
	require.Equal(t, "tecOVERSIZE", meta["TransactionResult"])
	require.Len(t, meta["AffectedNodes"], 1)
	jtx.RequireIOUBalance(t, env, bob, gw, "USD", 10)
	jtx.RequireIOUBalance(t, env, alice, gw, "AAA", 3*offersPerBook-10)
}
