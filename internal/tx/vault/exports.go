package vault

import (
	"bytes"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// AssetReadView is the minimal read surface PseudoAssetHolds needs, satisfied by
// both the apply view and the invariant framework's read-only view.
type AssetReadView interface {
	Read(k keylet.Keylet) ([]byte, error)
}

// PseudoAssetHolds returns how much of the vault's asset (decoded from vaultData)
// the given pseudo-account holds. Pseudo-accounts have no XRP reserve, so the XRP
// path returns the full balance (rippled xrpLiquid + isPseudoAccount). A missing
// trust line / MPToken means zero holdings; ok is false only on a read/parse
// error. Used by the ValidLoanBroker invariant.
func PseudoAssetHolds(view AssetReadView, account [20]byte, vaultData []byte, rules *amendment.Rules) (state.XRPLNumber, bool) {
	return PseudoAssetHoldsWithNumberContext(view, account, vaultData, tx.NumberContextForRules(rules))
}

// PseudoAssetHoldsWithNumberContext uses the transaction's selected Number context.
func PseudoAssetHoldsWithNumberContext(view AssetReadView, account [20]byte, vaultData []byte, numberContext state.NumberContext) (state.XRPLNumber, bool) {
	zero := func() state.XRPLNumber { return numberContext.Int(0) }
	vd, err := parseVault(vaultData)
	if err != nil {
		return zero(), false
	}
	if vd.AssetIsMPT {
		data, rerr := view.Read(keylet.MPTokenByID(vd.AssetMPTID, account))
		if rerr != nil {
			return zero(), false
		}
		if data == nil {
			return zero(), true
		}
		token, perr := state.ParseMPToken(data)
		if perr != nil {
			return zero(), false
		}
		return numberContext.Int(int64(token.MPTAmount)), true
	}
	if isNativeAsset(vd.Asset) {
		data, rerr := view.Read(keylet.Account(account))
		if rerr != nil {
			return zero(), false
		}
		if data == nil {
			return zero(), true
		}
		ar, perr := state.ParseAccountRoot(data)
		if perr != nil {
			return zero(), false
		}
		return numberContext.Int(int64(ar.Balance)), true
	}
	issuerID, derr := state.DecodeAccountID(vd.Asset.Issuer)
	if derr != nil {
		return zero(), false
	}
	data, rerr := view.Read(keylet.Line(account, issuerID, vd.Asset.Currency))
	if rerr != nil {
		return zero(), false
	}
	if data == nil {
		return zero(), true
	}
	rs, perr := state.ParseRippleState(data)
	if perr != nil {
		return zero(), false
	}
	bal, berr := vaultNumberScaled(rs.Balance.Value(), numberContext.Scale())
	if berr != nil {
		return zero(), false
	}
	// Balance is stored in the low account's terms; negate for the high account.
	if bytes.Compare(account[:], issuerID[:]) > 0 {
		bal = bal.Negate()
	}
	return bal, true
}

// ParseLedgerNumber parses a serialized NUMBER field's string form into an
// XRPLNumber; "" and "0" are zero. ok is false on a malformed value.
func ParseLedgerNumber(s string, rules *amendment.Rules) (state.XRPLNumber, bool) {
	return ParseLedgerNumberWithNumberContext(s, tx.NumberContextForRules(rules))
}

// ParseLedgerNumberWithNumberContext parses a NUMBER under the selected transaction context.
func ParseLedgerNumberWithNumberContext(s string, numberContext state.NumberContext) (state.XRPLNumber, bool) {
	n, err := vaultNumberScaled(s, numberContext.Scale())
	if err != nil {
		return numberContext.Int(0), false
	}
	return n, true
}

// Reuse surface for the lending package. A LoanBroker sits on a Vault and reuses
// its holding-management machinery; these thin wrappers share the tested
// vault-internal helpers instead of duplicating them. The family-generic
// primitives (pseudo-account creation, AccountRoot reads) live in the tx root.

// CanAddHolding reports whether accountID could hold asset (issuer/DefaultRipple
// for IOU, issuance existence + CanTransfer for MPT).
func CanAddHolding(view tx.ReadOnlyLedgerView, asset tx.Asset) ter.Result {
	return canAddHolding(view, asset)
}

// HoldingExists reports whether accountID already has a holding for asset.
// Issuers and native XRP always have an implicit holding.
func HoldingExists(view tx.ReadOnlyLedgerView, accountID [20]byte, asset tx.Asset) (bool, error) {
	return holdingExists(view, accountID, asset)
}

// AddEmptyHolding gives accountID a zero-balance holding for asset, returning the
// owner-count delta to apply.
func AddEmptyHolding(ctx *tx.ApplyContext, accountID [20]byte, asset tx.Asset, priorBalance uint64) (int32, ter.Result) {
	return addEmptyHolding(ctx, accountID, asset, priorBalance)
}

// RemoveAssetHolding deletes accountID's IOU trust line for asset (XRP/MPT no-op),
// returning the owner-count delta.
func RemoveAssetHolding(ctx *tx.ApplyContext, accountID [20]byte, asset tx.Asset) (int32, ter.Result) {
	return removeVaultAssetHolding(ctx, accountID, asset)
}

// ApplyAssetHoldingOwnerCount loads accountID and applies the owner-count delta
// returned by RemoveAssetHolding.
func ApplyAssetHoldingOwnerCount(view tx.LedgerView, accountID [20]byte, delta int32) (*state.AccountRoot, ter.Result) {
	return applyAssetHoldingOwnerCount(view, accountID, delta)
}

// CanWithdraw validates delivery of amount from → to (destination exists,
// dest-tag / deposit-auth, IOU trust-limit).
func CanWithdraw(view tx.ReadOnlyLedgerView, from, to [20]byte, amount tx.Amount, hasDestTag bool, credentialIDs []string, numberContext state.NumberContext) ter.Result {
	return canWithdraw(view, from, to, amount, hasDestTag, credentialIDs, numberContext)
}

// AccountHoldsFull returns how much of asset accountID can spend
// (accountHolds with shFULL_BALANCE), issuer treated as effectively unbounded.
func AccountHoldsFull(view tx.ReadOnlyLedgerView, config tx.EngineConfig, accountID [20]byte, asset tx.Asset) (state.XRPLNumber, error) {
	return spendableAsset(view, config, accountID, asset)
}

// SendAsset moves amountN of asset from → to (XRP/IOU/MPT), writing ctx.Account
// through for the submitter. amountN is interpreted as drops/units for the
// integral types and as the decimal value for an IOU.
func SendAsset(ctx *tx.ApplyContext, from, to [20]byte, asset tx.Asset, amountN state.XRPLNumber) ter.Result {
	if from == to || amountN.IsZero() {
		return ter.TesSUCCESS
	}
	if isNativeAsset(asset) {
		drops := amountN.ToInt64WithMode(state.RoundTowardsZero)
		if res := adjustXRPBalance(ctx, from, -drops); res != ter.TesSUCCESS {
			return res
		}
		return adjustXRPBalance(ctx, to, drops)
	}
	if asset.IsMPT() {
		id, ok := assetMPTID(asset)
		if !ok {
			return ter.TefINTERNAL
		}
		return sendMPTAsset(ctx, id, from, to, uint64(amountN.ToInt64WithMode(state.RoundTowardsZero)))
	}
	amt := state.NewIssuedAmountFromValue(amountN.Mantissa(), amountN.Exponent(), asset.Currency, asset.Issuer)
	return tx.RippleSendIOU(ctx.View, from, to, amt, true)
}

// adjustXRPBalance adds delta drops to an account, modifying ctx.Account for the
// submitter (which the engine writes back) and the SLE otherwise.
func adjustXRPBalance(ctx *tx.ApplyContext, account [20]byte, delta int64) ter.Result {
	if account == ctx.AccountID {
		nb := int64(ctx.Account.Balance) + delta
		if nb < 0 {
			return xrpShortfall(ctx)
		}
		ctx.Account.Balance = uint64(nb)
		return ter.TesSUCCESS
	}
	ar, err := tx.ReadAccountRoot(ctx.View, account)
	if err != nil || ar == nil {
		return ter.TefINTERNAL
	}
	nb := int64(ar.Balance) + delta
	if nb < 0 {
		return xrpShortfall(ctx)
	}
	ar.Balance = uint64(nb)
	data, serr := state.SerializeAccountRoot(ar)
	if serr != nil {
		return ter.TefINTERNAL
	}
	if uerr := ctx.View.Update(keylet.Account(account), data); uerr != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

// VaultInfo is the subset of a vault entry the lending package reads.
type VaultInfo struct {
	Account          [20]byte // pseudo-account
	Owner            [20]byte
	ShareMPTID       [24]byte
	Asset            tx.Asset
	OwnerNode        uint64
	VaultKind        uint8
	SubscriptionDate *uint32
	RedemptionDate   *uint32
	LEVersion        uint8
	Scale            uint8
	Flags            uint32
}

// ReadVaultInfo reads the vault at vaultKey, returning (nil, nil) when absent.
func ReadVaultInfo(view AssetReadView, vaultKey keylet.Keylet) (*VaultInfo, error) {
	vd, err := readVault(view, vaultKey)
	if err != nil || vd == nil {
		return nil, err
	}
	return &VaultInfo{
		Account:          vd.Account,
		Owner:            vd.Owner,
		ShareMPTID:       vd.ShareMPTID,
		Asset:            vaultAssetOf(vd),
		OwnerNode:        vd.OwnerNode,
		VaultKind:        vd.VaultKind,
		SubscriptionDate: vd.SubscriptionDate,
		RedemptionDate:   vd.RedemptionDate,
		LEVersion:        vd.LEVersion,
		Scale:            vd.Scale,
		Flags:            vd.Flags,
	}, nil
}

// VaultLending exposes the mutable NUMBER totals the lending transactors read and
// write (loan disbursement, impairment loss tracking). The NUMBER fields are the
// codec's decimal-string form ("" = zero).
type VaultLending struct {
	VaultInfo
	// LEVersion selects the vault's accounting model. An absent field decodes as
	// zero (legacy accrual); version one is cash basis.
	LEVersion       uint8
	AssetsTotal     string
	AssetsAvailable string
	AssetsMaximum   string
	LossUnrealized  string
	AssetsDeployed  string
	YieldUnrealized string
	Scale           uint8
}

// ReadVaultLending reads the vault's full lending view, (nil, nil) when absent.
func ReadVaultLending(view tx.ReadOnlyLedgerView, vaultKey keylet.Keylet) (*VaultLending, error) {
	vd, err := readVault(view, vaultKey)
	if err != nil || vd == nil {
		return nil, err
	}
	return &VaultLending{
		VaultInfo: VaultInfo{
			Account:          vd.Account,
			Owner:            vd.Owner,
			ShareMPTID:       vd.ShareMPTID,
			Asset:            vaultAssetOf(vd),
			OwnerNode:        vd.OwnerNode,
			VaultKind:        vd.VaultKind,
			SubscriptionDate: vd.SubscriptionDate,
			RedemptionDate:   vd.RedemptionDate,
			LEVersion:        vd.LEVersion,
			Scale:            vd.Scale,
			Flags:            vd.Flags,
		},
		LEVersion:       vd.LEVersion,
		AssetsTotal:     vd.AssetsTotal,
		AssetsAvailable: vd.AssetsAvailable,
		AssetsMaximum:   vd.AssetsMaximum,
		LossUnrealized:  vd.LossUnrealized,
		AssetsDeployed:  vd.AssetsDeployed,
		YieldUnrealized: vd.YieldUnrealized,
		Scale:           vd.Scale,
	}, nil
}

// UpdateVaultTotals reads the vault and rewrites its three NUMBER totals
// (AssetsTotal, AssetsAvailable, LossUnrealized) in place. Values are the codec's
// decimal-string form ("" = zero).
func UpdateVaultTotals(ctx *tx.ApplyContext, vaultKey keylet.Keylet, assetsTotal, assetsAvailable, lossUnrealized string) ter.Result {
	vd, err := readVault(ctx.View, vaultKey)
	if err != nil || vd == nil {
		return ter.TefBAD_LEDGER
	}
	// FixedPrecision derives AssetsTotal from the available and deployed rails;
	// callers still pass the legacy total for API compatibility, but it must not
	// overwrite the derived cache.
	if vd.LEVersion != VaultVersionFixedPrecision {
		vd.AssetsTotal = assetsTotal
	}
	vd.AssetsAvailable = assetsAvailable
	vd.LossUnrealized = lossUnrealized
	if vd.LEVersion == VaultVersionFixedPrecision {
		rules := ctx.Rules()
		available := mustVaultNumber(vd.AssetsAvailable, rules)
		deployed := mustVaultNumber(vd.AssetsDeployed, rules)
		vd.AssetsTotal = numberToString(fixedCachedTotal(available, deployed, vd.AssetIsMPT || isNativeAsset(vd.Asset)))
	}
	if err := associateVaultAsset(vd, ctx.Rules()); err != nil {
		return ter.TefINTERNAL
	}
	data, serr := serializeVaultForRules(vd, ctx.Rules())
	if serr != nil {
		return ter.TefINTERNAL
	}
	if uerr := ctx.View.Update(vaultKey, data); uerr != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}
