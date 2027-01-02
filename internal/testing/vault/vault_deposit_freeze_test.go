package vault_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	trustbuilder "github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestVaultDepositIOUFreezeOutcomes(t *testing.T) {
	const currency = "USD"
	cases := []struct {
		name       string
		holderSide bool
		deepFreeze bool
		want       string
	}{
		{name: "holder freeze", holderSide: true, want: jtx.TesSUCCESS},
		{name: "holder deep freeze", holderSide: true, deepFreeze: true, want: jtx.TecINSUFFICIENT_FUNDS},
		{name: "issuer deep freeze", deepFreeze: true, want: jtx.TecFROZEN},
	}
	for _, test := range cases {
		for _, fix330 := range []bool{true, false} {
			mode := "legacy"
			if fix330 {
				mode = "fixCleanup3_3_0"
			}
			t.Run(test.name+"/"+mode, func(t *testing.T) {
				env := newVaultEnv(t)
				if fix330 {
					env.EnableFeature("fixCleanup3_3_0")
				} else {
					env.DisableFeature("fixCleanup3_3_0")
				}
				env.Close()
				issuer := jtx.NewAccount("issuer")
				owner := jtx.NewAccount("owner")
				depositor := jtx.NewAccount("depositor")
				env.Fund(issuer, owner, depositor)
				jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(issuer).DefaultRipple().Build()))
				env.Trust(depositor, tx.NewIssuedAmountFromFloat64(1_000, currency, issuer.Address))
				env.PayIOU(issuer, depositor, issuer, currency, 100)

				sequence := env.Seq(owner)
				create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: currency, Issuer: issuer.Address})
				create.Common.Fee = createFee
				jtx.RequireTxSuccess(t, env.Submit(create))

				line := trustbuilder.TrustLine(issuer, currency, depositor, "0")
				if test.holderSide {
					line = trustbuilder.TrustLine(depositor, currency, issuer, "1000")
				}
				frozen, deepFrozen := state.LsfHighFreeze, state.LsfHighDeepFreeze
				if keylet.IsLowAccount(depositor.ID, issuer.ID) == test.holderSide {
					frozen, deepFrozen = state.LsfLowFreeze, state.LsfLowDeepFreeze
				}
				line.Freeze()
				wantFlags := frozen
				if test.deepFreeze {
					line.DeepFreeze()
					wantFlags |= deepFrozen
				}
				jtx.RequireTxSuccess(t, env.Submit(line.Build()))
				const mask = state.LsfLowFreeze | state.LsfHighFreeze | state.LsfLowDeepFreeze | state.LsfHighDeepFreeze
				require.Equal(t, wantFlags, env.TrustLineFlags(depositor, issuer, currency)&mask)
				env.Close()

				result := env.Submit(vault.NewVaultDeposit(
					depositor.Address,
					vaultID(owner, sequence),
					tx.NewIssuedAmountFromFloat64(10, currency, issuer.Address),
				))
				wantBalance := 90.0
				if test.want == jtx.TesSUCCESS {
					jtx.RequireTxSuccess(t, result)
				} else {
					requireFeeOnlyPaymentClaim(t, env, result, test.want)
					wantBalance = 100
				}
				balance, ok := iouLineBalance(t, env, depositor.ID, issuer.ID, currency)
				require.True(t, ok)
				require.InDelta(t, wantBalance, balance, 1e-9)
			})
		}
	}
}
