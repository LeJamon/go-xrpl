package invariants

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestVaultDebitRequiresExactAvailableChange(t *testing.T) {
	issuer, _ := vvTestAccount(t, 0x33)
	pseudo, _ := vvTestAccount(t, 0x22)
	scale := state.MantissaScaleLarge
	number := func(n int64, exponent int) state.XRPLNumber {
		return state.NewXRPLNumberScaled(n, exponent, scale, state.RoundToNearest)
	}
	asset := vvAsset{currency: "USD", issuer: issuer, numberScale: scale}
	before := vvVault{
		pseudoID: pseudo, asset: asset,
		assetsAvailable: number(700_000, 0), assetsTotal: number(1_300_000, 0), assetsDeployed: number(600_000, 0),
	}
	after := before
	after.assetsAvailable = number(699_999, 0)
	after.assetsTotal = number(1_299_999, 0)
	c := vvChecker{
		txAccountID: issuer,
		numberScale: scale,
		rules:       amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_2_0, amendment.FeatureFixCleanup3_4_0}),
		deltas: map[[32]byte]vvDelta{
			keylet.Line(pseudo, issuer, "USD").Key: {delta: number(-10_000_000_001, -10), scale: -10},
		},
	}
	for _, version := range []uint8{0, vault.VaultVersionCashBasis, vault.VaultVersionFixedPrecision} {
		before.leVersion, after.leVersion = version, version
		c.beforeVault = []vvVault{before}
		withdraw, clawback := "", ""
		if version == vault.VaultVersionFixedPrecision {
			withdraw = "withdrawal and assets available must add up"
			clawback = "clawback and assets available must add up"
		}
		require.Equal(t, withdraw, c.reconcileWithdrawAssets(before, after, asset))
		require.Equal(t, clawback, c.reconcileClawbackAssets(before, after, asset))
	}
}
