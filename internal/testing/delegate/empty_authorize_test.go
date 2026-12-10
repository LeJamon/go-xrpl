package delegate_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	ledgerservice "github.com/LeJamon/go-xrpl/internal/ledger/service"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	batchtest "github.com/LeJamon/go-xrpl/internal/testing/batch"
	"github.com/LeJamon/go-xrpl/internal/tx"
	batchtx "github.com/LeJamon/go-xrpl/internal/tx/batch"
	delegatetx "github.com/LeJamon/go-xrpl/internal/tx/delegate"
	"github.com/LeJamon/go-xrpl/keylet"
)

func newEmptyAuthorizeDelegateSet(account *jtx.Account) *delegatetx.DelegateSet {
	set := delegatetx.NewDelegateSet(account.Address)
	set.Permissions = []delegatetx.Permission{delegatetx.NewPermission("Payment")}
	set.SetPresentFields(map[string]bool{"Authorize": true})
	return set
}

func TestDelegateSetPresentEmptyAuthorizeIsZeroAccount(t *testing.T) {
	for _, funded := range []bool{false, true} {
		name := "zero account missing"
		if funded {
			name = "zero account funded"
		}
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			env.Fund(alice)
			if funded {
				env.InsertZeroAccount()
			}
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			result := env.SubmitSignedBinary(newEmptyAuthorizeDelegateSet(alice))

			require.Equal(t, beforeSequence+1, env.Seq(alice))
			require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(alice))
			delegateExists := env.LedgerEntryExists(keylet.Delegate(alice.ID, [20]byte{}))
			if !funded {
				jtx.RequireTxClaimed(t, result, "tecNO_TARGET")
				require.False(t, delegateExists)
				require.Equal(t, uint32(0), env.OwnerCount(alice))
				return
			}
			jtx.RequireTxSuccess(t, result)
			require.True(t, delegateExists)
			require.Equal(t, uint32(1), env.OwnerCount(alice))
		})
	}
}

func TestDelegateSetPresentEmptyAuthorizeBatchInner(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeatureNow("BatchV1_1")
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	env.Fund(alice, bob)
	env.Close()
	aliceBalance, bobBalance, sequence := env.Balance(alice), env.Balance(bob), env.Seq(alice)

	set := newEmptyAuthorizeDelegateSet(alice)
	set.Fee = "0"
	set.SetSequence(sequence + 1)
	set.SetFlags(tx.TfInnerBatchTxn)
	batchFee := batchtest.CalcBatchFeeFromEnv(env, 0, 2)
	batch := batchtest.NewBatchBuilder(alice, sequence, batchFee, batchtx.BatchFlagIndependent).
		AddInnerTx(set).
		AddInnerTx(batchtest.MakeInnerPaymentXRP(alice, bob, 1, sequence+2)).
		MustBuild()

	jtx.RequireTxSuccess(t, env.SubmitSignedBinary(batch))
	env.Close()

	closed := env.LastClosedLedger()
	for i, want := range []string{"tecNO_TARGET", "tesSUCCESS"} {
		innerID, err := tx.ComputeTransactionHash(batch.RawTransactions[i].RawTransaction.InnerTx)
		require.NoError(t, err)
		stored, found, err := closed.GetTransaction(innerID)
		require.NoError(t, err)
		require.True(t, found)
		accepted := ledgerservice.ParseAcceptedTransaction(stored)
		require.NoError(t, accepted.ParseError())
		require.Equal(t, want, accepted.Metadata()["TransactionResult"])
	}
	require.Equal(t, sequence+3, env.Seq(alice))
	require.Equal(t, aliceBalance-batchFee-uint64(jtx.XRP(1)), env.Balance(alice))
	require.Equal(t, bobBalance+uint64(jtx.XRP(1)), env.Balance(bob))
	require.Equal(t, uint32(0), env.OwnerCount(alice))
	require.False(t, env.LedgerEntryExists(keylet.Delegate(alice.ID, [20]byte{})))
}
