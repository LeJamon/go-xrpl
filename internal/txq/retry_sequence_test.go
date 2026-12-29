package txq

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestRetrySequenceWithOtherCandidates(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RetrySequencePercent = 4294967197
	q := mustNew(cfg)
	acct := [20]byte{9}
	ctx := &stubApplyCtx{
		seq: 10, balance: 10000, exists: true, tickets: map[uint32]bool{2: true},
		baseFee: 10, txInLedger: 100,
	}
	queued := ApplyResult{Result: ter.TerQUEUED, Queued: true}
	for i, txn := range []*seqTx{
		{seq: 10, fee: "10"}, {seq: 11, fee: "1000"}, {seq: 12, fee: "10"}, {ticket: 2, fee: "1000"},
	} {
		require.Equal(t, queued, q.Apply(ctx, txn, [32]byte{byte(i + 1)}, acct))
	}
	original := q.AccountTxs(acct)
	require.Len(t, original, 4)
	for _, txn := range []*seqTx{{seq: 11, fee: "10"}, {ticket: 2, fee: "10"}} {
		require.Equal(t, ter.TelCAN_NOT_QUEUE_FEE, q.Apply(ctx, txn, [32]byte{5}, acct).Result)
	}
	ctx.balance = 1021
	middle := &seqTx{seq: 11, fee: "11"}
	require.Equal(t, ter.TelCAN_NOT_QUEUE_BALANCE, q.Apply(ctx, middle, [32]byte{6}, acct).Result)
	ctx.balance = 10000
	ctx.preclaim = ter.TerINSUF_FEE_B
	require.Equal(t, ter.TerINSUF_FEE_B, q.Apply(ctx, middle, [32]byte{6}, acct).Result)
	require.Equal(t, original, q.AccountTxs(acct))

	ctx.preclaim = ter.TesSUCCESS
	require.Equal(t, queued, q.Apply(ctx, middle, [32]byte{6}, acct))
	require.Equal(t, queued, q.Apply(ctx, &seqTx{ticket: 2, fee: "11"}, [32]byte{7}, acct))
	final := q.AccountTxs(acct)
	require.Len(t, final, 4)
	require.Equal(t, original[0], final[0])
	require.Equal(t, [32]byte{6}, final[1].TxID)
	require.Equal(t, original[2], final[2])
	require.Equal(t, [32]byte{7}, final[3].TxID)
}
