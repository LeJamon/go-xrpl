package vault

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// FixedPrecision reports whether the vault uses the LendingProtocolV1_2
// accounting rails. Existing vaults keep their encoded version and never
// migrate when the amendment is enabled.
func (v *VaultLending) FixedPrecision() bool {
	return v != nil && v.LEVersion == VaultVersionFixedPrecision
}

// DefaultVaultVersion selects the version written by VaultCreate. The version
// is chosen once at creation and is not changed when amendments later enable.
func DefaultVaultVersion(rules *amendment.Rules) uint8 {
	if rules != nil && rules.Enabled(amendment.FeatureLendingProtocolV1_1) &&
		rules.Enabled(amendment.FeatureLendingProtocolV1_2) &&
		rules.Enabled(amendment.FeatureFixCleanup3_4_0) {
		return VaultVersionFixedPrecision
	}
	if rules != nil && rules.Enabled(amendment.FeatureLendingProtocolV1_1) {
		return VaultVersionCashBasis
	}
	return 0
}

// AssetsTotalNumber returns the total used by lending calculations. Fixed
// precision vaults derive it from available cash and deployed principal;
// older versions retain the stored total.
func (v *VaultLending) AssetsTotalNumber(rules *amendment.Rules) state.XRPLNumber {
	if v == nil {
		return state.NewXRPLNumberScaled(0, 0, tx.NumberContextForRules(rules).Scale(), state.RoundToNearest)
	}
	if !v.FixedPrecision() {
		return mustVaultNumber(v.AssetsTotal, rules)
	}
	available := mustVaultNumber(v.AssetsAvailable, rules)
	deployed := mustVaultNumber(v.AssetsDeployed, rules)
	return fixedTotal(available, deployed)
}

// VaultBaseScaleForLending returns the fixed vault's immutable asset grid. The
// legacy and cash-basis models use their live total scale instead.
func VaultBaseScaleForLending(v *VaultLending, rules *amendment.Rules) int {
	if v == nil {
		return 0
	}
	if v.FixedPrecision() {
		return baseScaleForAsset(v.Asset, v.Scale)
	}
	return VaultScaleForLending(v, rules)
}

// VaultScaleForLending returns the exponent of the current vault total as an asset amount.
func VaultScaleForLending(v *VaultLending, rules *amendment.Rules) int {
	if v == nil {
		return 0
	}
	return vaultLiveScale(v, v.AssetsTotalNumber(rules), rules)
}

func vaultLiveScale(v *VaultLending, total state.XRPLNumber, rules *amendment.Rules) int {
	mode := state.RoundToNearest
	if v.FixedPrecision() {
		mode = state.RoundDownward
		if total.IsZero() {
			return baseScaleForAsset(v.Asset, v.Scale)
		}
	}
	prototype := vaultAssetPrototype(v.Asset)
	exponent := tx.NumberContextForRules(rules).ToAmount(total, prototype, mode).Exponent()
	if v.FixedPrecision() {
		return max(baseScaleForAsset(v.Asset, v.Scale), exponent)
	}
	return exponent
}

func vaultAssetPrototype(asset tx.Asset) state.Amount {
	switch {
	case asset.IsMPT():
		return state.NewMPTAmountWithIssuanceID(0, asset.Issuer, asset.MPTIssuanceID)
	case isNativeAsset(asset):
		return state.NewXRPAmountFromInt(0)
	default:
		return state.NewIssuedAmountFromValue(0, 0, asset.Currency, asset.Issuer)
	}
}

func mustVaultNumber(value string, rules *amendment.Rules) state.XRPLNumber {
	n, err := vaultNumberForRules(value, rules)
	if err != nil {
		return state.NewXRPLNumberScaled(0, 0, vaultNumberScale(rules), state.RoundToNearest)
	}
	return n
}

func zeroNumberForRules(rules *amendment.Rules) state.XRPLNumber {
	return state.NewXRPLNumberScaled(0, 0, vaultNumberScale(rules), state.RoundToNearest)
}

func fixedTotal(available, deployed state.XRPLNumber) state.XRPLNumber {
	return available.AddRounded(deployed, state.RoundDownward)
}

func fixedCachedTotal(available, deployed state.XRPLNumber, integral bool) state.XRPLNumber {
	total := fixedTotal(available, deployed)
	if integral {
		return total.RoundToAssetScale(true, 0, state.RoundDownward)
	}
	return total.RoundToAssetScale(false, total.AssetExponent(false, state.RoundDownward), state.RoundDownward)
}

func posteriorScale(v *VaultLending, reference, delta state.XRPLNumber, rules *amendment.Rules) int {
	if v == nil {
		return delta.AssetExponent(false, state.RoundToNearest)
	}
	return vaultLiveScale(v, reference.Add(delta), rules)
}

// CreditToPosteriorScale floors the exact reference-plus-credit sum on its
// posterior grid, then returns the 16-digit downward-rounded difference.
func CreditToPosteriorScale(
	v *VaultLending,
	reference, raw state.XRPLNumber,
	rules *amendment.Rules,
) state.XRPLNumber {
	if v == nil || !v.FixedPrecision() {
		return raw
	}
	if isNativeAsset(v.Asset) {
		return raw.RoundToDrops(state.RoundDownward)
	}
	if v.Asset.IsMPT() {
		return raw.RoundToAssetScale(true, 0, state.RoundDownward)
	}
	sum := reference.AddRounded(raw, state.RoundDownward)
	grid := vaultLiveScale(v, sum, rules)
	flooredSum := sum.RoundToAssetScale(false, grid, state.RoundDownward)
	credit := flooredSum.AddRounded(reference.Negate(), state.RoundDownward)
	numbers := tx.NumberContextForRules(rules)
	return numbers.FromAmount(
		numbers.ToAmount(credit, vaultAssetPrototype(v.Asset), state.RoundDownward),
		state.RoundToNearest,
	)
}

// CreditToPosteriorVaultScale floors an inflow so the stored available balance
// remains on the posterior asset grid. It returns an effective amount that may
// be smaller than raw by a sub-ULP remainder.
func CreditToPosteriorVaultScale(v *VaultLending, raw state.XRPLNumber, rules *amendment.Rules) state.XRPLNumber {
	if v == nil || !v.FixedPrecision() {
		return raw
	}
	reference := mustVaultNumber(v.AssetsAvailable, rules)
	return CreditToPosteriorScale(v, reference, raw, rules)
}

// RoundToPosteriorVaultScale rounds a vault cash amount at the scale selected
// by the posterior AssetsTotal. VaultDeposit uses this before share conversion
// and before applying the fixed open-zone checks.
func RoundToPosteriorVaultScale(v *VaultLending, amount state.XRPLNumber, rules *amendment.Rules) state.XRPLNumber {
	if v == nil || !v.FixedPrecision() || vaultAssetIntegral(v.Asset) {
		return amount
	}
	reference := v.AssetsTotalNumber(rules)
	grid := posteriorScale(v, reference, amount, rules)
	return amount.RoundToAssetScale(false, grid, state.RoundTowardsZero)
}

// DebitToPosteriorVaultScale rounds an outflow toward zero on the available
// balance's posterior grid.
func DebitToPosteriorVaultScale(v *VaultLending, amount state.XRPLNumber, rules *amendment.Rules) state.XRPLNumber {
	if v == nil || !v.FixedPrecision() || vaultAssetIntegral(v.Asset) {
		return amount
	}
	reference := mustVaultNumber(v.AssetsAvailable, rules)
	grid := posteriorScale(v, reference, amount.Negate(), rules)
	return amount.RoundToAssetScale(false, grid, state.RoundDownward)
}

// CheckOptionalVaultInflow enforces the fixed-precision base grid and open-zone
// capacity. Callers pass the already posterior-rounded effective inflow.
func CheckOptionalVaultInflow(v *VaultLending, rounded state.XRPLNumber, rules *amendment.Rules) ter.Result {
	if v == nil || !v.FixedPrecision() {
		return ter.TesSUCCESS
	}
	base := VaultBaseScaleForLending(v, rules)
	if posteriorScale(v, v.AssetsTotalNumber(rules), rounded, rules) != base {
		return ter.TecLIMIT_EXCEEDED
	}
	limit := state.NewXRPLNumber(9, 15+base)
	capacity := v.AssetsTotalNumber(rules).AddRounded(mustVaultNumber(v.YieldUnrealized, rules), state.RoundTowardsZero)
	capacity = capacity.AddRounded(rounded, state.RoundTowardsZero)
	if capacity.Cmp(limit) > 0 {
		return ter.TecLIMIT_EXCEEDED
	}
	return ter.TesSUCCESS
}

// CheckVaultOpenZone validates a fixed-precision loan origination's interest
// growth. Unlike an asset inflow, interest is not cash and must be checked as
// the exact open-zone delta.
func CheckVaultOpenZone(v *VaultLending, delta state.XRPLNumber, rules *amendment.Rules) ter.Result {
	if v == nil || !v.FixedPrecision() {
		return ter.TesSUCCESS
	}
	capacity := v.AssetsTotalNumber(rules).AddRounded(mustVaultNumber(v.YieldUnrealized, rules), state.RoundTowardsZero)
	capacity = capacity.AddRounded(delta, state.RoundTowardsZero)
	if capacity.Cmp(state.NewXRPLNumber(9, 15+VaultBaseScaleForLending(v, rules))) > 0 {
		return ter.TecLIMIT_EXCEEDED
	}
	return ter.TesSUCCESS
}

// IsOnVaultBaseGrid validates a user-supplied value against the fixed vault's
// immutable grid and the asset's 16-digit representation.
func IsOnVaultBaseGrid(v *VaultLending, value state.XRPLNumber, rules *amendment.Rules) bool {
	if v == nil || !v.FixedPrecision() {
		return true
	}
	return IsOnAssetBaseGrid(v.Asset, value, VaultBaseScaleForLending(v, rules))
}

// IsOnAssetBaseGrid validates a value against an asset's 16-digit form and an
// explicit decimal grid. It is shared by VaultCreate and existing-vault paths.
func IsOnAssetBaseGrid(asset tx.Asset, value state.XRPLNumber, baseScale int) bool {
	integral := vaultAssetIntegral(asset)
	return IsRepresentable(asset, value) &&
		value.RoundToAsset(integral).Cmp(value) == 0 &&
		value.RoundToAssetScale(integral, baseScale, state.RoundTowardsZero).Cmp(value) == 0
}

func baseScaleForAsset(asset tx.Asset, scale uint8) int {
	if vaultAssetIntegral(asset) {
		return 0
	}
	return -int(scale)
}

func vaultAssetIntegral(asset tx.Asset) bool {
	return isNativeAsset(asset) || asset.IsMPT()
}

func vaultScaleForData(vd *vaultData, rules *amendment.Rules) int {
	if vd == nil {
		return 0
	}
	if vd.LEVersion == VaultVersionFixedPrecision {
		return baseScaleForAsset(vaultAssetOf(vd), vd.Scale)
	}
	total := mustVaultNumber(vd.AssetsTotal, rules)
	return total.AssetExponent(vd.AssetIsMPT || isNativeAsset(vd.Asset), state.RoundToNearest)
}

// UpdateVaultFixedBalances applies one fixed-precision balance change. It is
// intentionally the only exported write seam used by lending transactors for
// AssetsAvailable, AssetsDeployed, AssetsTotal, LossUnrealized and
// YieldUnrealized.
func UpdateVaultFixedBalances(
	ctx *tx.ApplyContext,
	vaultKey keylet.Keylet,
	cash, deployed, loss, yield state.XRPLNumber,
) ter.Result {
	vd, err := readVault(ctx.View, vaultKey)
	if err != nil || vd == nil || vd.LEVersion != VaultVersionFixedPrecision {
		return ter.TefBAD_LEDGER
	}
	if result := adjustVaultFixedBalances(vd, cash, deployed, loss, yield, ctx.Rules()); result != ter.TesSUCCESS {
		return result
	}
	return storeVaultBalances(ctx, vaultKey, vd)
}

func adjustVaultFixedBalances(
	vd *vaultData,
	cash, deployed, loss, yield state.XRPLNumber,
	rules *amendment.Rules,
) ter.Result {
	integral := vd.AssetIsMPT || isNativeAsset(vd.Asset)
	availableAfter := mustVaultNumber(vd.AssetsAvailable, rules).Add(cash).RoundToAsset(integral)
	deployedAfter := mustVaultNumber(vd.AssetsDeployed, rules).Add(deployed)
	lossAfter := mustVaultNumber(vd.LossUnrealized, rules).Add(loss)
	yieldAfter := mustVaultNumber(vd.YieldUnrealized, rules).Add(yield)
	if availableAfter.Signum() < 0 || deployedAfter.Signum() < 0 || lossAfter.Signum() < 0 || yieldAfter.Signum() < 0 {
		return ter.TefBAD_LEDGER
	}
	if lossAfter.Cmp(deployedAfter) > 0 {
		return ter.TecLIMIT_EXCEEDED
	}
	if !integral {
		for _, n := range []state.XRPLNumber{deployedAfter, lossAfter, yieldAfter} {
			if n.RoundToAsset(false).Cmp(n) != 0 {
				return ter.TefBAD_LEDGER
			}
		}
	}
	vd.AssetsAvailable = numberToString(availableAfter)
	vd.AssetsDeployed = numberToString(deployedAfter)
	vd.LossUnrealized = numberToString(lossAfter)
	vd.YieldUnrealized = numberToString(yieldAfter)
	vd.AssetsTotal = numberToString(fixedCachedTotal(availableAfter, deployedAfter, integral))
	return ter.TesSUCCESS
}
