package service

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/txq"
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
	build := func(seq uint32, signer *jtx.Account, lastLedger ...uint32) openledger.PendingTx {
		transaction := payment.Pay(master, jtx.NewAccount("held-payment-destination"), 100_000_000).Sequence(seq).Build()
		if len(lastLedger) > 0 {
			transaction.GetCommon().SetLastLedgerSequence(lastLedger[0])
		}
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

	openSeq := svc.GetOpenLedger().Sequence()
	soon := build(30, master, openSeq+5)
	far := build(31, master, openSeq+6)
	require.False(t, submit(soon).Applied)
	require.False(t, submit(far).Applied)
	svc.RetryHeldTransactions()
	remaining := svc.heldTransactions.atLimit(next.Account, 0)
	require.Len(t, remaining, 1)
	require.Equal(t, soon.Hash, remaining[0].Hash)

	t.Run("zero limit holds one network transaction", func(t *testing.T) {
		queue := txq.DefaultConfig()
		queue.MaximumTxnPerAccount = 0
		cfg := DefaultConfig()
		cfg.TxQ = &queue
		svc, err := New(cfg)
		require.NoError(t, err)
		require.NoError(t, svc.Start())
		t.Cleanup(svc.Stop)

		first := build(20, master)
		for _, pending := range []openledger.PendingTx{first, build(21, master)} {
			outcome, err := svc.SubmitOpenLedgerTxDetailed(pending.Blob, false)
			require.NoError(t, err)
			require.False(t, outcome.Applied)
		}
		remaining := svc.heldTransactions.atLimit(first.Account, 0)
		require.Len(t, remaining, 1)
		require.Equal(t, first.Hash, remaining[0].Hash)
	})
}

func TestHeldReplayUsesSaltFromPreviousClose(t *testing.T) {
	var held heldTransactions
	var salt [32]byte
	salt[0] = 0xff
	first := openledger.PendingTx{Hash: [32]byte{1}, Account: [20]byte{1}}
	second := openledger.PendingTx{Hash: [32]byte{2}, Account: [20]byte{2}}
	insert := func() {
		held.insert(&heldAdmission{local: true}, first)
		held.insert(&heldAdmission{local: true}, second)
	}
	insert()
	held.scheduleClose(salt)
	require.Equal(t, []openledger.PendingTx{first, second}, held.ready)
	held.ready = nil
	insert()
	held.scheduleClose([32]byte{})
	require.Equal(t, []openledger.PendingTx{second, first}, held.ready)
}

func TestHeldTicketRetryLimit(t *testing.T) {
	var held heldTransactions
	applied := openledger.PendingTx{Account: [20]byte{1}, Sequence: 20}
	var tickets []openledger.PendingTx
	for i := uint32(1); i <= 12; i++ {
		ptx := openledger.PendingTx{Account: applied.Account, Sequence: i, IsTicket: true, Hash: [32]byte{byte(i)}}
		held.insert(&heldAdmission{local: true}, ptx)
		tickets = append(tickets, ptx)
	}
	held.popNext(applied)
	require.Equal(t, tickets[:10], held.ready)
	require.Equal(t, tickets[11:], held.atLimit(applied.Account, 0))
}

func TestNetworkHoldRefreshesOnLookup(t *testing.T) {
	var held heldTransactions
	ptx := openledger.PendingTx{Hash: [32]byte{1}}
	held.insert(&heldAdmission{onlyOnce: true, limit: 1}, ptx)
	now := time.Now()
	other := [32]byte{2}
	require.True(t, held.usedLocked(ptx.Hash, now.Add(4*time.Minute)))
	require.False(t, held.usedLocked(other, now.Add(6*time.Minute)))
	require.True(t, held.usedLocked(ptx.Hash, now.Add(6*time.Minute)))
	require.False(t, held.usedLocked(other, now.Add(11*time.Minute)))
	require.False(t, held.usedLocked(ptx.Hash, now.Add(11*time.Minute)))
}
