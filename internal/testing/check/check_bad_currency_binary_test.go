package check_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	checkbuilder "github.com/LeJamon/go-xrpl/internal/testing/check"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

const badCurrencyHex = "0000000000000000000000005852500000000000"

func TestCheck_BadCurrencySignedBinary(t *testing.T) {
	tests := []struct {
		name   string
		signer func(alice, bob *jtx.Account) *jtx.Account
		build  func(env *jtx.TestEnv, alice, bob, gw *jtx.Account) tx.Transaction
	}{
		{
			name:   "CheckCreate/SendMax",
			signer: func(alice, _ *jtx.Account) *jtx.Account { return alice },
			build: func(_ *jtx.TestEnv, alice, bob, gw *jtx.Account) tx.Transaction {
				return checkbuilder.CheckCreate(alice, bob, tx.NewIssuedAmountFromFloat64(10, badCurrencyHex, gw.Address)).Build()
			},
		},
		{
			name:   "CheckCash/Amount",
			signer: func(_, bob *jtx.Account) *jtx.Account { return bob },
			build: func(env *jtx.TestEnv, alice, bob, gw *jtx.Account) tx.Transaction {
				checkID := checkbuilder.GetCheckID(alice, env.Seq(alice))
				return checkbuilder.CheckCashAmount(bob, checkID, tx.NewIssuedAmountFromFloat64(10, badCurrencyHex, gw.Address)).Build()
			},
		},
		{
			name:   "CheckCash/DeliverMin",
			signer: func(_, bob *jtx.Account) *jtx.Account { return bob },
			build: func(env *jtx.TestEnv, alice, bob, gw *jtx.Account) tx.Transaction {
				checkID := checkbuilder.GetCheckID(alice, env.Seq(alice))
				return checkbuilder.CheckCashDeliverMin(bob, checkID, tx.NewIssuedAmountFromFloat64(10, badCurrencyHex, gw.Address)).Build()
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			gw := jtx.NewAccount("gateway")
			env.Fund(alice, bob, gw)
			env.Close()

			signer := tc.signer(alice, bob)
			seq, balance := env.Seq(signer), env.Balance(signer)
			result := env.SubmitSignedBinary(tc.build(env, alice, bob, gw))

			jtx.RequireTxFail(t, result, jtx.TemBAD_CURRENCY)
			require.False(t, result.Applied)
			require.Equal(t, seq, env.Seq(signer))
			require.Equal(t, balance, env.Balance(signer))
			require.Equal(t, uint32(0), env.OwnerCount(alice))
		})
	}
}
