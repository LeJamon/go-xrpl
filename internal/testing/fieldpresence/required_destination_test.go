package fieldpresence_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	accounttx "github.com/LeJamon/go-xrpl/internal/tx/account"
	checktx "github.com/LeJamon/go-xrpl/internal/tx/check"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestRequiredDestinationPresentEmptyIsZeroAccount(t *testing.T) {
	for _, test := range []struct {
		name  string
		fee   func(*jtx.TestEnv) uint64
		build func(*jtx.Account) txcore.Transaction
	}{
		{name: "CheckCreate", fee: (*jtx.TestEnv).BaseFee, build: func(alice *jtx.Account) txcore.Transaction {
			return checktx.NewCheckCreate(alice.Address, "", txcore.NewXRPAmount(1))
		}},
		{name: "AccountDelete", fee: (*jtx.TestEnv).ReserveIncrement, build: func(alice *jtx.Account) txcore.Transaction {
			return accounttx.NewAccountDelete(alice.Address, "")
		}},
	} {
		t.Run(test.name+"/present empty", func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("required-destination-alice")
			env.Fund(alice)
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)
			beforeOwners := env.OwnerCount(alice)

			transaction := test.build(alice)
			transaction.GetCommon().SetPresentFields(map[string]bool{"Destination": true})
			result := env.SubmitSignedBinary(transaction)

			jtx.RequireTxClaimed(t, result, "tecNO_DST")
			require.True(t, env.Exists(alice))
			require.Equal(t, beforeSequence+1, env.Seq(alice))
			require.Equal(t, beforeBalance-test.fee(env), env.Balance(alice))
			require.Equal(t, beforeOwners, env.OwnerCount(alice))
		})
		t.Run(test.name+"/absent", func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("required-destination-alice")
			env.Fund(alice)
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			jtx.RequireTxFail(t, env.Submit(test.build(alice)), "temDST_NEEDED")
			require.Equal(t, beforeSequence, env.Seq(alice))
			require.Equal(t, beforeBalance, env.Balance(alice))
		})
	}
}

func TestCheckCreatePresentEmptyDestinationFundedZeroAccount(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("required-destination-alice")
	env.Fund(alice)
	env.InsertZeroAccount()
	env.Close()
	beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

	check := checktx.NewCheckCreate(alice.Address, "", txcore.NewXRPAmount(1))
	check.SetPresentFields(map[string]bool{"Destination": true})
	jtx.RequireTxSuccess(t, env.SubmitSignedBinary(check))

	require.Equal(t, beforeSequence+1, env.Seq(alice))
	require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(alice))
	require.Equal(t, uint32(1), env.OwnerCount(alice))
	require.True(t, env.LedgerEntryExists(keylet.Check(alice.ID, beforeSequence)))
	data, err := env.LedgerEntry(keylet.OwnerDir([20]byte{}))
	require.NoError(t, err)
	var directory entry.DirectoryNode
	require.NoError(t, directory.Decode(data))
	require.Equal(t, protocol.ZeroAccount, directory.Owner)
}

func TestAccountDeletePresentEmptyDestinationFundedZeroAccount(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("required-destination-alice")
	zero := jtx.NewAccountWithAddress("zero", protocol.ZeroAccount)
	env.Fund(alice)
	env.InsertZeroAccount()
	env.Close()
	env.IncLedgerSeqForAccDel(alice)
	aliceBalance, zeroBalance := env.Balance(alice), env.Balance(zero)

	deletion := accounttx.NewAccountDelete(alice.Address, "")
	deletion.SetPresentFields(map[string]bool{"Destination": true})
	jtx.RequireTxSuccess(t, env.SubmitSignedBinary(deletion))

	require.False(t, env.Exists(alice))
	require.Equal(t, zeroBalance+aliceBalance-env.ReserveIncrement(), env.Balance(zero))
}
