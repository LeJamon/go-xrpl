package fieldpresence_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	ammtx "github.com/LeJamon/go-xrpl/internal/tx/amm"
)

func TestAMMClawbackPresentEmptyHolderIsZeroAccount(t *testing.T) {
	for _, funded := range []bool{false, true} {
		name, want := "zero account missing", "terNO_ACCOUNT"
		if funded {
			name, want = "zero account funded", "terNO_AMM"
		}
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("amm-clawback-alice")
			env.Fund(alice)
			if funded {
				env.InsertZeroAccount()
			}
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			clawback := ammtx.NewAMMClawback(alice.Address, "",
				txcore.Asset{Currency: "USD", Issuer: alice.Address}, txcore.Asset{Currency: "XRP"})
			clawback.SetPresentFields(map[string]bool{"Holder": true})
			jtx.RequireTxFail(t, env.SubmitSignedBinary(clawback), want)
			require.Equal(t, beforeSequence, env.Seq(alice))
			require.Equal(t, beforeBalance, env.Balance(alice))
		})
	}
}
