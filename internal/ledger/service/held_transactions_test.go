package service

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestNetworkHeldTransactions(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	master := jtx.MasterAccount()
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	build := func(seq uint32, signer *jtx.Account) openledger.PendingTx {
		transaction := payment.Pay(master, jtx.NewAccount("held-payment-destination"), 100_000_000).Sequence(seq).Build()
		env.SignWith(transaction, signer)
		blob, err := tx.SerializeTransaction(transaction)
		require.NoError(t, err)
		pending, err := openledger.ParsePendingTx(blob)
		require.NoError(t, err)
		return pending
	}
	submit := func(ptx openledger.PendingTx) openledger.SubmitOutcome {
		outcome, err := svc.SubmitOpenLedgerTxDetailed(ptx.Blob, false)
		require.NoError(t, err)
		return outcome
	}
	forged := build(2, jtx.NewAccount("different-key"))
	require.False(t, submit(forged).Applied)
	require.Empty(t, svc.heldTransactions.atLimit(forged.Account, 0))
	next := build(2, master)
	require.False(t, submit(next).Applied)
	require.Len(t, svc.heldTransactions.atLimit(next.Account, 0), 1)
	require.True(t, submit(build(1, master)).Applied)
	exists, err := svc.OpenLedgerHasTx(next.Hash)
	require.NoError(t, err)
	require.True(t, exists)
	require.Empty(t, svc.heldTransactions.atLimit(next.Account, 0))

	for seq := uint32(12); seq < 23; seq++ {
		require.False(t, submit(build(seq, master)).Applied)
	}
	require.Len(t, svc.heldTransactions.atLimit(next.Account, 0), int(svc.txQueue.Config().MaximumTxnPerAccount))
	svc.RetryHeldTransactions()
	require.Empty(t, svc.heldTransactions.atLimit(next.Account, 0))
}
