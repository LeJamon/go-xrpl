package vault_test

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/stretchr/testify/require"
)

// TestVault_IOULifecycleInvariants exercises the ValidVault invariant across an
// IOU vault's create → deposit → withdraw → delete. IOU is the branch that needs
// scale-aware rounding of balance deltas (the trust-line balances carry an
// exponent), so a clean tesSUCCESS through the whole lifecycle proves the
// invariant does not false-positive on the rounded delta reconciliation.
func TestVault_IOULifecycleInvariants(t *testing.T) {
	env := newVaultEnv(t)
	issuer := jtx.NewAccount("issuer")
	owner := jtx.NewAccount("owner")
	depositor := jtx.NewAccount("depositor")
	env.Fund(issuer, owner, depositor)

	// The depositor trusts the issuer and receives 1000 USD.
	env.Trust(depositor, tx.NewIssuedAmountFromFloat64(10000, "USD", issuer.Address))
	env.PayIOU(issuer, depositor, issuer, "USD", 1000)

	// Owner creates a USD vault.
	createSeq := env.Seq(owner)
	create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "USD", Issuer: issuer.Address})
	create.Common.Fee = createFee
	jtx.RequireTxSuccess(t, env.Submit(create))
	id := vaultID(owner, createSeq)

	// Deposit 100 USD, trading assets for freshly minted shares.
	dep := vault.NewVaultDeposit(depositor.Address, id, tx.NewIssuedAmountFromFloat64(100, "USD", issuer.Address))
	jtx.RequireTxSuccess(t, env.Submit(dep))

	// Withdraw the deposited assets back, redeeming shares.
	wd := vault.NewVaultWithdraw(depositor.Address, id, tx.NewIssuedAmountFromFloat64(100, "USD", issuer.Address))
	jtx.RequireTxSuccess(t, env.Submit(wd))

	// The now-empty vault can be deleted.
	del := vault.NewVaultDelete(owner.Address, id)
	jtx.RequireTxSuccess(t, env.Submit(del))
	if env.VaultExists(id) {
		t.Fatalf("IOU vault still exists after delete")
	}
}

func TestVaultWithdrawRecreatedTrustLinePassesInvariant(t *testing.T) {
	cases := []struct {
		name        string
		mantissa    int64
		exponent    int
		deleteLine  bool
		wantBalance string
	}{
		{"FractionalAmount/DeletedLine", 4, -1, true, "0.4"},
		{"VaultScaleRounding/DeletedLine", 123_456_789, -10, true, "0.012345"},
		{"WholeAmount/DeletedLine", 5, 0, true, "5"},
		{"FractionalAmount/ExistingLine", 4, -1, false, "0.4"},
	}
	for _, cleanup := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, tc.name), func(t *testing.T) {
				env := newVaultEnv(t)
				if cleanup {
					env.EnableFeature("fixCleanup3_2_0")
				} else {
					env.DisableFeature("fixCleanup3_2_0")
				}
				env.Close()

				owner := jtx.NewAccount("line-owner")
				issuer := jtx.NewAccount("line-issuer")
				depositor := jtx.NewAccount("line-depositor")
				env.Fund(owner, issuer, depositor)
				env.Trust(depositor, tx.NewIssuedAmount(1, 6, "USD", issuer.Address))
				env.PayIOU(issuer, depositor, issuer, "USD", 1_000)
				createSequence := env.Seq(owner)
				create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "USD", Issuer: issuer.Address})
				create.Common.Fee = createFee
				jtx.RequireTxSuccess(t, env.Submit(create))
				id := vaultID(owner, createSequence)
				jtx.RequireTxSuccess(t, env.Submit(vault.NewVaultDeposit(depositor.Address, id, tx.NewIssuedAmount(1_000, 0, "USD", issuer.Address))))
				if tc.deleteLine {
					jtx.RequireTxSuccess(t, env.Submit(trustset.NewTrustSet(depositor.Address, tx.NewIssuedAmount(0, 0, "USD", issuer.Address))))
				}
				env.Close()
				require.Equal(t, !tc.deleteLine, env.TrustLineExists(depositor, issuer, "USD"))

				beforeBalance := env.Balance(depositor)
				beforeSequence := env.Seq(depositor)
				beforeOwnerCount := env.OwnerCount(depositor)
				result := env.Submit(vault.NewVaultWithdraw(depositor.Address, id, tx.NewIssuedAmount(tc.mantissa, tc.exponent, "USD", issuer.Address)))
				jtx.RequireTxSuccess(t, result)
				require.True(t, result.Applied)
				require.NotNil(t, result.Metadata)
				require.Equal(t, "tesSUCCESS", result.Metadata.TransactionResult.String())
				require.Equal(t, env.BaseFee(), result.Fee)
				require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(depositor))
				require.Equal(t, beforeSequence+1, env.Seq(depositor))
				wantOwnerCount := beforeOwnerCount
				if tc.deleteLine {
					wantOwnerCount++
				}
				require.Equal(t, wantOwnerCount, env.OwnerCount(depositor))
				require.Equal(t, tc.wantBalance, env.IOUBalance(depositor, issuer, "USD").Value())
			})
		}
	}
}
