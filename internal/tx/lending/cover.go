package lending

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending/lmath"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
)

// brokerCoverRate is the raw cover-rate product: the cover-rate minimum applied
// to the broker's debt total, rounded up with no asset-scale rounding.
func brokerCoverRate(debtTotal lmath.N, coverRateMinimum uint32) lmath.N {
	return lmath.TenthBipsOfValueRounded(debtTotal, coverRateMinimum, state.RoundUpward)
}

// brokerCoverRateAtScale rounds the cover-rate product up to a decimal scale.
func brokerCoverRateAtScale(debtTotal lmath.N, coverRateMinimum uint32, scale int, integral bool) lmath.N {
	return lmath.RoundAssetUpward(lmath.Asset{Integral: integral}, brokerCoverRate(debtTotal, coverRateMinimum), scale)
}

// minimumBrokerCover is the post-fixCleanup3_2_0 minimum first-loss cover: the
// cover-rate product rounded up at the vault's AssetsTotal scale. DebtTotal is a
// broker-level aggregate kept at vault scale, so the rounding must use the vault
// scale — never an individual loan's scale.
func minimumBrokerCover(debtTotal lmath.N, coverRateMinimum uint32, vaultScale int, integral bool) lmath.N {
	return brokerCoverRateAtScale(debtTotal, coverRateMinimum, vaultScale, integral)
}

func minimumBrokerCoverForVault(debtTotal lmath.N, coverRateMinimum uint32, v *vault.VaultLending, rules *amendment.Rules) lmath.N {
	return minimumBrokerCover(
		debtTotal,
		coverRateMinimum,
		vault.VaultBaseScaleForLending(v, rules),
		v.Asset.IsNative() || v.Asset.IsMPT(),
	)
}

func brokerCoverPosteriorScale(v *vault.VaultLending, coverAvailable, delta lmath.N, rules *amendment.Rules) int {
	integral := v != nil && (v.Asset.IsNative() || v.Asset.IsMPT())
	if v == nil || !v.FixedPrecision() || integral {
		return delta.AssetExponent(integral, state.RoundToNearest)
	}
	post := coverAvailable.Add(delta)
	scale := post.AssetExponent(false, state.RoundDownward)
	base := vault.VaultBaseScaleForLending(v, rules)
	if scale < base {
		return base
	}
	return scale
}

func creditToPosteriorBrokerCoverScale(v *vault.VaultLending, b *loanBrokerData, raw lmath.N, rules *amendment.Rules) lmath.N {
	if v == nil || b == nil || !v.FixedPrecision() {
		return raw
	}
	if v.Asset.IsNative() || v.Asset.IsMPT() {
		return raw.RoundToAssetScale(true, 0, state.RoundDownward)
	}
	reference := lendNumForRules(b.CoverAvailable, rules)
	scale := brokerCoverPosteriorScale(v, reference, raw, rules)
	floored := reference.AddRounded(raw, state.RoundDownward).RoundToAssetScale(false, scale, state.RoundDownward)
	return floored.Sub(reference)
}

func debitToPosteriorBrokerCoverScale(v *vault.VaultLending, b *loanBrokerData, amount lmath.N, rules *amendment.Rules) lmath.N {
	if v == nil || b == nil || !v.FixedPrecision() || v.Asset.IsNative() || v.Asset.IsMPT() {
		return amount
	}
	reference := lendNumForRules(b.CoverAvailable, rules)
	scale := brokerCoverPosteriorScale(v, reference, amount.Negate(), rules)
	return amount.RoundToAssetScale(false, scale, state.RoundTowardsZero)
}

func checkOptionalBrokerCoverInflow(v *vault.VaultLending, b *loanBrokerData, rounded lmath.N, rules *amendment.Rules) ter.Result {
	if v == nil || b == nil || !v.FixedPrecision() {
		return ter.TesSUCCESS
	}
	base := vault.VaultBaseScaleForLending(v, rules)
	if brokerCoverPosteriorScale(v, lendNumForRules(b.CoverAvailable, rules), rounded, rules) != base {
		return ter.TecLIMIT_EXCEEDED
	}
	limit := state.NewXRPLNumber(9, 15+base)
	if lendNumForRules(b.CoverAvailable, rules).AddRounded(rounded, state.RoundTowardsZero).Cmp(limit) > 0 {
		return ter.TecLIMIT_EXCEEDED
	}
	return ter.TesSUCCESS
}

func adjustBrokerDebtTotalForVault(b *loanBrokerData, v *vault.VaultLending, delta lmath.N, scale int, rules *amendment.Rules) {
	current := lendNumForRules(b.DebtTotal, rules)
	if v != nil && v.FixedPrecision() {
		b.DebtTotal = numStr(current.Add(delta))
		return
	}
	b.DebtTotal = numStr(lmath.AdjustImprecise(mathAsset(v.Asset), current, delta, scale))
}

func lendingNumberToAssetAmount(n lmath.N, asset tx.Asset) tx.Amount {
	if asset.IsNative() {
		return tx.NewXRPAmount(n.ToInt64WithMode(state.RoundTowardsZero))
	}
	if asset.IsMPT() {
		return state.NewMPTAmountWithIssuanceID(n.ToInt64WithMode(state.RoundTowardsZero), asset.Issuer, asset.MPTIssuanceID)
	}
	return tx.NewIssuedAmount(n.Mantissa(), n.Exponent(), asset.Currency, asset.Issuer)
}

// canApplyToBrokerCover rejects a cover deposit/withdraw/clawback amount so small
// it rounds to zero at the broker's CoverAvailable scale (fixCleanup3_2_0),
// preventing a silent sub-ULP no-op where both the pseudo holding and
// CoverAvailable absorb the same rounded zero. Ungated it always succeeds.
func canApplyToBrokerCover(fix320 bool, coverAvailable, amount lmath.N, integral bool) ter.Result {
	if !fix320 {
		return ter.TesSUCCESS
	}
	if amount.IsZero() {
		return ter.TecPRECISION_LOSS
	}
	coverScale := coverAvailable.AssetExponent(integral, state.RoundToNearest)
	if amount.RoundToAssetScale(integral, coverScale, state.RoundToNearest).IsZero() {
		return ter.TecPRECISION_LOSS
	}
	return ter.TesSUCCESS
}

// roundCoverDeposit quantizes a cover-deposit amount down to the broker's
// CoverAvailable scale (fixCleanup3_2_0) so the same value drives both the
// trustline transfer and the CoverAvailable increment; sub-scale dust is
// rejected with tecPRECISION_LOSS. Ungated it returns the amount unchanged.
func roundCoverDeposit(fix320 bool, coverAvailable, amount lmath.N, integral bool) (lmath.N, ter.Result) {
	if !fix320 {
		return amount, ter.TesSUCCESS
	}
	coverScale := coverAvailable.AssetExponent(integral, state.RoundToNearest)
	rounded := amount.RoundToAssetScale(integral, coverScale, state.RoundDownward)
	if rounded.IsZero() {
		return amount.Sub(amount), ter.TecPRECISION_LOSS
	}
	return rounded, ter.TesSUCCESS
}
