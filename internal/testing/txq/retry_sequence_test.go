package txq_test

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/require"
)

func TestRetrySequencePercent(t *testing.T) {
	for _, tt := range []struct {
		name    string
		percent uint32
		oldFee  uint64
		newFee  uint64
		want    ter.Result
	}{
		{"default_below", 25, 20, 24, ter.TelCAN_NOT_QUEUE_FEE},
		{"default_equal", 25, 20, 25, ter.TelCAN_NOT_QUEUE_FEE},
		{"default_above", 25, 20, 26, ter.TerQUEUED},
		{"default_floor", 25, 24, 30, ter.TerQUEUED},
		{"zero_equal", 0, 20, 20, ter.TelCAN_NOT_QUEUE_FEE},
		{"zero_above", 0, 20, 21, ter.TerQUEUED},
		{"last_without_wrap", 4294967195, 20, 26, ter.TelCAN_NOT_QUEUE_FEE},
		{"first_wrap", 4294967196, 20, 26, ter.TerQUEUED},
		{"first_wrap_lower_fee", 4294967196, 20, 10, ter.TerQUEUED},
		{"first_wrap_fee_floor", 4294967196, 1000, 9, ter.TelINSUF_FEE_P},
		{"first_wrap_at_base", 4294967196, 1000, 10, ter.TerQUEUED},
		{"second_wrap_equal", 4294967197, 1000, 10, ter.TelCAN_NOT_QUEUE_FEE},
		{"second_wrap_above", 4294967197, 1000, 11, ter.TerQUEUED},
		{"second_wrap", 4294967197, 20, 26, ter.TerQUEUED},
		{"maximum_below", 4294967295, 20, 19, ter.TelCAN_NOT_QUEUE_FEE},
		{"maximum_above", 4294967295, 20, 26, ter.TerQUEUED},
		{"maximum_equal_fee", 4294967295, 20, 20, ter.TerQUEUED},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := txq.DefaultConfig()
			cfg.MinimumTxnInLedger = 2
			cfg.RetrySequencePercent = tt.percent
			q := mustNew(t, cfg)

			env := jtx.NewTestEnv(t)
			alice, bob := jtx.NewAccount("alice"), jtx.NewAccount("bob")
			env.FundAmountNoRipple(alice, uint64(jtx.XRP(1000)))
			env.FundAmountNoRipple(bob, uint64(jtx.XRP(1000)))
			env.Close()
			for range 3 {
				env.Noop(alice)
			}
			env.SetVerifySignatures(true)
			view := openledger.NewTxqAdapter(env.Ledger(), openledger.ApplyConfig{
				BaseFee: env.BaseFee(), ReserveBase: env.ReserveBase(), ReserveIncrement: env.ReserveIncrement(),
				LedgerSequence: env.LedgerSeq(), Rules: env.Rules(), FeeTrack: env.FeeTrack(),
			})
			require.Equal(t, uint64(10), env.BaseFee())
			require.Equal(t, uint32(3), view.GetTxInLedger())
			require.Equal(t, txq.FeeLevel(288000), q.RequiredFeeLevel(view.GetTxInLedger()))
			seq, balance := env.Seq(bob), env.Balance(bob)
			submit := func(fee uint64, tag uint32) (txq.ApplyResult, [32]byte) {
				t.Helper()
				noop := account.NewAccountSet(bob.Address)
				noop.SetSequence(seq)
				noop.Fee = fmt.Sprint(fee)
				noop.SourceTag = &tag
				env.SignWith(noop, bob)
				blob, err := tx.SerializeTransaction(noop)
				require.NoError(t, err)
				p, err := openledger.ParsePendingTx(blob)
				require.NoError(t, err)
				return q.Apply(view, p.Parsed, p.Hash, p.Account), p.Hash
			}
			first, original := submit(tt.oldFee, 1)
			require.Equal(t, txq.ApplyResult{Result: ter.TerQUEUED, Queued: true}, first)
			require.Len(t, q.AllTxs(), 1)
			require.Equal(t, txq.FeeLevel(tt.oldFee*256/10), q.AllTxs()[0].FeeLevel)
			got, replacement := submit(tt.newFee, 2)
			require.NotEqual(t, original, replacement)
			queued := q.AccountTxs(bob.ID)
			require.Len(t, queued, 1)
			require.Equal(t, queued, q.AllTxs())
			require.Equal(t, txq.NewSeqProxySequence(seq), queued[0].SeqProxy)
			require.Equal(t, seq, env.Seq(bob))
			require.Equal(t, balance, env.Balance(bob))
			require.Equal(t, uint32(3), view.GetTxInLedger())
			_, hasOld := q.GetTxBlob(original)
			_, hasNew := q.GetTxBlob(replacement)
			keepNew := tt.want == ter.TerQUEUED
			wantID, wantFee := original, tt.oldFee
			if keepNew {
				wantID, wantFee = replacement, tt.newFee
			}
			require.Equal(t, txq.ApplyResult{Result: tt.want, Queued: keepNew}, got)
			require.Equal(t, !keepNew, hasOld)
			require.Equal(t, keepNew, hasNew)
			require.Equal(t, wantID, queued[0].TxID)
			require.Equal(t, wantFee, queued[0].Fee)
			require.Equal(t, txq.FeeLevel(wantFee*256/10), queued[0].FeeLevel)
		})
	}
}
