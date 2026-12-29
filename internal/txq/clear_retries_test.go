package txq

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func TestFailedClearSignedRetries(t *testing.T) {
	for _, tc := range []struct {
		name              string
		fee               uint64
		retries           int
		earlier, incoming ter.Result
	}{
		{"below threshold", 144947, 0, ter.TefPAST_SEQ, ter.TesSUCCESS},
		{"earlier failure", 144948, 0, ter.TefPAST_SEQ, ter.TesSUCCESS},
		{"incoming failure", 144948, 0, ter.TesSUCCESS, ter.TefPAST_SEQ},
		{"one retry left", 145000, 1, ter.TesSUCCESS, ter.TefPAST_SEQ},
		{"all succeed", 145000, 0, ter.TesSUCCESS, ter.TesSUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MinimumTxnInLedger = 1
			q := mustNew(cfg)
			account := [20]byte{1}
			aq := newAccountQueue(account)
			q.byAccount[account] = aq
			add := func(id byte, fee uint64) *candidate {
				c := newCandidate([32]byte{id}, account, FeeLevel(fee*256/10), NewSeqProxySequence(uint32(id)), 0, ter.TesSUCCESS, txConsequences{Fee: fee})
				c.Txn = &mockTx{id: id}
				aq.Add(c)
				q.insertByFee(c)
				return c
			}
			first := add(9, 20)
			second := add(10, 33)
			second.RetriesRemaining = tc.retries
			second.LastResult = ter.TerPRE_SEQ
			incoming := &mockTx{id: 11}
			before := q.AccountTxs(account)
			sandbox := &mockSandbox{results: map[*mockTx]struct {
				res     ter.Result
				applied bool
			}{
				first.Txn.(*mockTx):  {ter.TesSUCCESS, true},
				second.Txn.(*mockTx): {tc.earlier, tc.earlier == ter.TesSUCCESS},
				incoming:             {tc.incoming, tc.incoming == ter.TesSUCCESS},
			}}
			result := q.tryClearAccountQueue(&mockClearCtx{sandbox: sandbox}, aq, incoming, NewSeqProxySequence(11), FeeLevel(tc.fee*256/10), 2, 9, tx.TapNONE)
			if tc.earlier == ter.TesSUCCESS && tc.incoming == ter.TesSUCCESS {
				require.Equal(t, &ApplyResult{Result: ter.TesSUCCESS, Applied: true}, result)
				require.True(t, sandbox.committed)
				require.Empty(t, q.AllTxs())
				return
			}
			require.Nil(t, result)
			require.False(t, sandbox.committed)
			if tc.fee < 144948 {
				require.Empty(t, sandbox.appliedTo)
			} else {
				before[0].RetriesRemaining--
				before[0].LastResult = ter.TesSUCCESS
				before[0].HasLastResult = true
				before[1].RetriesRemaining--
				before[1].LastResult = tc.earlier
			}
			require.Equal(t, before, q.AccountTxs(account))
		})
	}
}
