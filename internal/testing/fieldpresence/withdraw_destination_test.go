package fieldpresence_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	lendingtx "github.com/LeJamon/go-xrpl/internal/tx/lending"
	vaulttx "github.com/LeJamon/go-xrpl/internal/tx/vault"
)

func TestWithdrawPresentEmptyDestinationIsZeroAccount(t *testing.T) {
	objectID := strings.Repeat("AB", 32)
	for _, test := range []struct {
		name  string
		build func(*jtx.Account) txcore.Transaction
	}{
		{name: "VaultWithdraw", build: func(alice *jtx.Account) txcore.Transaction {
			return vaulttx.NewVaultWithdraw(alice.Address, objectID, txcore.NewXRPAmount(1))
		}},
		{name: "LoanBrokerCoverWithdraw", build: func(alice *jtx.Account) txcore.Transaction {
			return lendingtx.NewLoanBrokerCoverWithdraw(alice.Address, objectID, txcore.NewXRPAmount(1))
		}},
	} {
		for _, present := range []bool{true, false} {
			name := test.name + "/absent"
			if present {
				name = test.name + "/present empty"
			}
			t.Run(name, func(t *testing.T) {
				env := jtx.NewTestEnv(t)
				alice := jtx.NewAccount("withdraw-alice")
				env.Fund(alice)
				env.Close()
				beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

				transaction := test.build(alice)
				if present {
					transaction.GetCommon().SetPresentFields(map[string]bool{"Destination": true})
				}
				result := env.SubmitSignedBinary(transaction)

				if present {
					jtx.RequireTxFail(t, result, "temMALFORMED")
					require.Equal(t, beforeSequence, env.Seq(alice))
					require.Equal(t, beforeBalance, env.Balance(alice))
					return
				}
				jtx.RequireTxClaimed(t, result, "tecNO_ENTRY")
				require.Equal(t, beforeSequence+1, env.Seq(alice))
				require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(alice))
			})
		}
	}
}
