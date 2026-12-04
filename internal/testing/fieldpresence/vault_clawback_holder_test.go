package fieldpresence_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	vaulttx "github.com/LeJamon/go-xrpl/internal/tx/vault"
)

func TestVaultClawbackPresentEmptyHolderIsZeroAccount(t *testing.T) {
	vaultID := strings.Repeat("AB", 32)
	for _, present := range []bool{true, false} {
		name := "absent"
		if present {
			name = "present empty"
		}
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("clawback-alice")
			env.Fund(alice)
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			transaction := vaulttx.NewVaultClawback(alice.Address, vaultID, "")
			if !present {
				jtx.RequireTxFail(t, env.Submit(transaction), "temMALFORMED")
				require.Equal(t, beforeSequence, env.Seq(alice))
				require.Equal(t, beforeBalance, env.Balance(alice))
				return
			}
			transaction.SetPresentFields(map[string]bool{"Holder": true})
			jtx.RequireTxClaimed(t, env.SubmitSignedBinary(transaction), "tecNO_ENTRY")
			require.Equal(t, beforeSequence+1, env.Seq(alice))
			require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(alice))
		})
	}
}
