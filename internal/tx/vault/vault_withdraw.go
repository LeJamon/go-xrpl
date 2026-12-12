package vault

import (
	"encoding/hex"
	"strings"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/credential"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// VaultWithdraw withdraws assets from a vault.
type VaultWithdraw struct {
	tx.BaseTx

	// VaultID is the ID of the vault (required)
	VaultID string `json:"VaultID" xrpl:"VaultID"`

	// Amount is the amount to withdraw (required)
	Amount tx.Amount `json:"Amount" xrpl:"Amount,amount"`

	// Destination is the destination account (optional)
	Destination string `json:"Destination,omitempty" xrpl:"Destination,omitempty"`

	// DestinationTag is the destination tag (optional)
	DestinationTag *uint32  `json:"DestinationTag,omitempty" xrpl:"DestinationTag,omitempty"`
	CredentialIDs  []string `json:"CredentialIDs,omitempty" xrpl:"CredentialIDs,omitempty"`
}

// NewVaultWithdraw creates a new VaultWithdraw transaction
func NewVaultWithdraw(account, vaultID string, amount tx.Amount) *VaultWithdraw {
	return &VaultWithdraw{
		BaseTx:  *tx.NewBaseTx(tx.TypeVaultWithdraw, account),
		VaultID: vaultID,
		Amount:  amount,
	}
}

func (v *VaultWithdraw) TxType() tx.Type {
	return tx.TypeVaultWithdraw
}

// Reference: rippled VaultWithdraw.cpp preflight()
// GetFlagsMask adopts the engine FlagsMasker seam. VaultWithdraw defines no
// type-specific flags, so it uses the base universal mask, checked at preflight0.
func (v *VaultWithdraw) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (v *VaultWithdraw) Validate() error {
	return v.validate(nil)
}

func (v *VaultWithdraw) PreflightWithRules(rules *amendment.Rules) error {
	return v.validate(rules)
}

func (v *VaultWithdraw) validate(rules *amendment.Rules) error {
	if err := v.BaseTx.Validate(); err != nil {
		return err
	}

	// VaultID is required and cannot be zero
	if v.VaultID == "" {
		return ErrVaultIDRequired
	}
	if _, err := tx.ParseHash256NonZero(v.VaultID); err != nil {
		if isZeroHash(v.VaultID) {
			return ErrVaultIDZero
		}
		return ter.Errorf(ter.TemMALFORMED, "VaultID must be a valid 256-bit hash")
	}

	// Amount must be positive — rejects default, explicit zero, and negative.
	if v.Amount.Signum() <= 0 {
		return ErrVaultAmountNotPos
	}

	// A present Destination must not be the zero account.
	if v.FieldPresent("Destination", v.Destination != "") {
		if id, err := tx.DecodeAccountIDField(v.Destination, true); err == nil && id == ([20]byte{}) {
			return ErrVaultDestZero
		}
	}

	return credential.CheckFieldsWithRules(v.CredentialIDs, v.CredentialIDs != nil || v.HasField("CredentialIDs"), "duplicate credentials", rules)
}

func (v *VaultWithdraw) Flatten() (map[string]any, error) {
	m, err := tx.ReflectFlatten(v)
	if err == nil && v.CredentialIDs != nil {
		m["CredentialIDs"] = v.CredentialIDs
	}
	return m, err
}

func (v *VaultWithdraw) CheckExtraFeatures(rules *amendment.Rules) error {
	if (v.CredentialIDs != nil || v.HasField("CredentialIDs")) &&
		(!rules.Enabled(amendment.FeatureCredentials) || !rules.Enabled(amendment.FeatureFixCleanup3_4_0)) {
		return ter.Errorf(ter.TemDISABLED, "withdrawal credentials are disabled")
	}
	return nil
}

func (v *VaultWithdraw) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeatureSingleAssetVault}
}

func (v *VaultWithdraw) vaultIDBytes() ([32]byte, bool) {
	var id [32]byte
	b, err := hex.DecodeString(v.VaultID)
	if err != nil || len(b) != 32 {
		return id, false
	}
	copy(id[:], b)
	return id, true
}

// amountIsShares reports whether the withdrawal Amount denominates the vault's
// share MPT rather than its underlying asset.
func (v *VaultWithdraw) amountIsShares(vd *vaultData) bool {
	return v.Amount.IsMPT() &&
		strings.EqualFold(v.Amount.MPTIssuanceID(), hex.EncodeToString(vd.ShareMPTID[:]))
}

func (v *VaultWithdraw) hasDestination() bool {
	return v.FieldPresent("Destination", v.Destination != "")
}

func (v *VaultWithdraw) destination(accountID [20]byte) ([20]byte, error) {
	if !v.hasDestination() {
		return accountID, nil
	}
	return tx.DecodeAccountIDField(v.Destination, true)
}

func checkVaultShareFrozen(view tx.ReadOnlyLedgerView, account [20]byte, vd *vaultData) ter.Result {
	share := tx.Asset{MPTIssuanceID: hex.EncodeToString(vd.ShareMPTID[:])}
	return mptutil.CheckFrozen(view, account, share)
}

// Preclaim checks the vault exists, the amount denominates the asset or shares,
// the withdrawal can be delivered to the destination, and nothing is frozen.
// Reference: rippled VaultWithdraw::preclaim.
func (v *VaultWithdraw) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(v.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	vaultID, ok := v.vaultIDBytes()
	if !ok {
		return ter.TemMALFORMED
	}
	vd, verr := readVault(view, keylet.VaultByID(vaultID))
	if verr != nil {
		return ter.TefINTERNAL
	}
	if vd == nil {
		return ter.TecNO_ENTRY
	}
	if config.RequireRules().Enabled(amendment.FeatureLendingProtocolV1_1) &&
		GetVaultPhase(vd.VaultKind, vd.SubscriptionDate, vd.RedemptionDate, config.ParentCloseTime) == VaultPhaseInvestment {
		return ter.TecTOO_SOON
	}

	if !assetMatches(v.Amount, vd) && !v.amountIsShares(vd) {
		return ter.TecWRONG_ASSET
	}

	dstID, derr := v.destination(accountID)
	if derr != nil {
		return ter.TemMALFORMED
	}
	asset := vaultAssetOf(vd)
	if res := canTransfer(
		view,
		asset,
		vd.Account,
		dstID,
		config.RequireRules().FixCleanup3_2_0Enabled(),
	); res != ter.TesSUCCESS {
		return res
	}

	if vd.WithdrawalPolicy != VaultStrategyFirstComeFirstServe {
		return ter.TefINTERNAL
	}
	if res := credential.ValidCredentials(view, accountID, v.CredentialIDs, config.RequireRules()); res != ter.TesSUCCESS {
		return res
	}
	fix340 := config.RequireRules().Enabled(amendment.FeatureFixCleanup3_4_0)
	if fix340 && tx.IsPseudoAccountID(view, dstID) {
		return ter.TecPSEUDO_ACCOUNT
	}

	// canWithdraw exempts share amounts from the trust limit, so convert them to
	// the redeemed asset first; an out-of-range payout then fails here.
	if config.RequireRules().Enabled(amendment.FeatureFixCleanup3_1_3) && v.amountIsShares(vd) {
		if res := v.canWithdrawShares(view, vd, accountID, dstID, config); res != ter.TesSUCCESS {
			return res
		}
	} else if res := canWithdraw(view, accountID, dstID, v.Amount, v.DestinationTag != nil, v.CredentialIDs, config.NumberContext()); res != ter.TesSUCCESS {
		return res
	}

	authType := mptutil.WeakAuth
	if dstID != accountID {
		authType = mptutil.StrongAuth
	}
	if res := mptutil.RequireAssetAuthAt(view, asset, dstID, authType, config.ParentCloseTime); res != ter.TesSUCCESS {
		return res
	}
	if fix340 && dstID == accountID {
		exists, err := holdingExists(view, dstID, asset)
		if err != nil {
			return ter.TefINTERNAL
		}
		if !exists {
			if result := canAddHolding(view, asset); result != ter.TesSUCCESS {
				return result
			}
		}
	}
	issuer, _ := vaultAssetIssuer(vd)
	if fix340 && vd.Flags&VaultFlagPrivate != 0 && dstID != accountID && dstID != issuer {
		issuance, err := readMPTIssuance(view, vd.ShareMPTID)
		if err != nil || issuance == nil {
			return ter.TefINTERNAL
		}
		if issuance.DomainID == nil {
			return ter.TecNO_AUTH
		}
		for _, id := range [][20]byte{accountID, dstID} {
			if result := mptutil.ValidDomain(view, *issuance.DomainID, id, config.ParentCloseTime); result != ter.TesSUCCESS {
				return result
			}
		}
	}
	if config.RequireRules().Enabled(amendment.FeatureFixCleanup3_3_0) {
		if res := mptutil.CheckWithdrawFreeze(view, vd.Account, accountID, dstID, asset); res != ter.TesSUCCESS {
			return res
		}
	} else {
		if res := mptutil.CheckFrozen(view, dstID, asset); res != ter.TesSUCCESS {
			return res
		}
		if res := checkVaultShareFrozen(view, accountID, vd); res != ter.TesSUCCESS {
			return res
		}
	}

	return ter.TesSUCCESS
}

func (v *VaultWithdraw) canWithdrawShares(
	view tx.ReadOnlyLedgerView,
	vd *vaultData,
	accountID, dstID [20]byte,
	config tx.EngineConfig,
) (result ter.Result) {
	issuance, err := readMPTIssuance(view, vd.ShareMPTID)
	if err != nil || issuance == nil {
		return ter.TefINTERNAL
	}
	rules := config.RequireRules()
	waiveLoss := rules.FixCleanup3_2_0Enabled() && isSoleShareholder(view, accountID, vd.ShareMPTID, issuance.OutstandingAmount)
	defer recoverVaultNumberOverflow(&result)
	assets, result := v.sharesToAssetAmount(vd, issuance, waiveLoss, rules)
	if result != ter.TesSUCCESS {
		return result
	}
	if rate := withdrawalTransferRate(view, rules, accountID, dstID, vaultAssetOf(vd)); rate != tx.TransferRateParity {
		assets = assets.MulRatioWithNumberContext(tx.TransferRateParity, rate, false, config.NumberContext())
	}
	return canWithdraw(view, accountID, dstID, assets, v.DestinationTag != nil, v.CredentialIDs, config.NumberContext())
}

// sharesToAssetAmount converts the share-denominated withdrawal Amount into the
// equivalent vault asset amount, so the destination trust-line limit can be
// enforced. Reference: rippled VaultWithdraw::preclaim sharesToAssetsWithdraw.
func (v *VaultWithdraw) sharesToAssetAmount(
	vd *vaultData,
	issuance *state.MPTokenIssuanceData,
	waiveLoss bool,
	rules *amendment.Rules,
) (tx.Amount, ter.Result) {
	sharesN := tx.NumberContextForRules(rules).FromAmount(v.Amount, state.RoundToNearest)
	assetsTotalN, _ := vaultNumberForRules(vd.AssetsTotal, rules)
	if vd.LEVersion == VaultVersionFixedPrecision {
		assetsTotalN = fixedTotal(mustVaultNumber(vd.AssetsAvailable, rules), mustVaultNumber(vd.AssetsDeployed, rules))
	}
	lossN, _ := vaultNumberForRules(vd.LossUnrealized, rules)
	scale := vaultNumberScale(rules)
	if waiveLoss {
		lossN = state.NewXRPLNumberScaled(0, 0, scale, state.RoundToNearest)
	}
	shareTotalN := state.NewXRPLNumberScaled(int64(issuance.OutstandingAmount), 0, scale, state.RoundToNearest)
	asset := vaultAssetOf(vd)
	assetsN := sharesToAssetsWithdraw(
		assetsTotalN,
		lossN,
		shareTotalN,
		sharesN,
		asset.IsNative() || asset.IsMPT(),
	)
	switch {
	case asset.IsNative():
		drops := assetsN.ToInt64WithMode(state.RoundToNearest)
		if aboveNativeMax(drops) {
			return tx.Amount{}, ter.TefEXCEPTION
		}
		return state.NewXRPAmountFromInt(drops), ter.TesSUCCESS
	case asset.IsMPT():
		return state.NewMPTAmountWithIssuanceID(assetsN.ToInt64WithMode(state.RoundToNearest), "", asset.MPTIssuanceID), ter.TesSUCCESS
	}
	return state.NewIssuedAmountFromValue(assetsN.Mantissa(), assetsN.Exponent(), vd.Asset.Currency, vd.Asset.Issuer), ter.TesSUCCESS
}

func aboveNativeMax(drops int64) bool {
	const limit = int64(state.MaxNativeDrops)
	return drops > limit || drops < -limit
}

func assetWithdrawalAmounts(
	assetsTotal,
	lossUnrealized,
	shareTotal,
	assets state.XRPLNumber,
	integral, truncate bool,
) (uint64, state.XRPLNumber, ter.Result) {
	sharesRedeemed := assetsToSharesWithdraw(assetsTotal, lossUnrealized, shareTotal, assets, truncate)
	shares := sharesRedeemed.ToInt64WithMode(state.RoundTowardsZero)
	if shares == 0 {
		return 0, state.XRPLNumber{}, ter.TecPRECISION_LOSS
	}
	if shares < 0 {
		return 0, state.XRPLNumber{}, ter.TecINTERNAL
	}
	assetsWithdrawn := sharesToAssetsWithdraw(
		assetsTotal,
		lossUnrealized,
		shareTotal,
		sharesRedeemed,
		integral,
	)
	return uint64(shares), assetsWithdrawn, ter.TesSUCCESS
}

func (v *VaultWithdraw) withdrawalAmounts(
	ctx *tx.ApplyContext,
	vd *vaultData,
	issuance *state.MPTokenIssuanceData,
	rate uint32,
) (
	assetsTotalN, availN, assetsWithdrawnN state.XRPLNumber,
	shares uint64,
	fix320 bool,
	result ter.Result,
) {
	result = ter.TesSUCCESS

	rules := ctx.Rules()
	numberScale := vaultNumberScale(rules)
	assetsTotalN, _ = vaultNumberForRules(vd.AssetsTotal, rules)
	availN, _ = vaultNumberForRules(vd.AssetsAvailable, rules)
	if vd.LEVersion == VaultVersionFixedPrecision {
		assetsTotalN = fixedTotal(availN, mustVaultNumber(vd.AssetsDeployed, rules))
	}
	lossN, _ := vaultNumberForRules(vd.LossUnrealized, rules)
	shareTotalN := state.NewXRPLNumberScaled(
		int64(issuance.OutstandingAmount),
		0,
		numberScale,
		state.RoundToNearest,
	)

	fix320 = rules.FixCleanup3_2_0Enabled()
	asset := vaultAssetOf(vd)
	integral := asset.IsNative() || asset.IsMPT()
	if fix320 && isSoleShareholder(ctx.View, ctx.AccountID, vd.ShareMPTID, issuance.OutstandingAmount) {
		lossN = state.NewXRPLNumberScaled(0, 0, numberScale, state.RoundToNearest)
	}

	defer recoverVaultNumberOverflow(&result)
	amountN := tx.NumberContextForRules(rules).FromAmount(v.Amount, state.RoundToNearest)
	if v.amountIsShares(vd) {
		if raw, ok := v.Amount.RawMPTValue(); ok {
			shares = raw.Magnitude
		} else {
			units, _ := v.Amount.MPTRaw()
			shares = uint64(units)
		}
		assetsWithdrawnN = sharesToAssetsWithdraw(
			assetsTotalN,
			lossN,
			shareTotalN,
			amountN,
			integral,
		)
	} else {
		assetsN := addTransferFee(amountN, integral, rate, ctx.NumberContext())
		shares, assetsWithdrawnN, result = assetWithdrawalAmounts(assetsTotalN, lossN, shareTotalN, assetsN, integral, rules.FixCleanup3_4_0Enabled())
		if result != ter.TesSUCCESS {
			return assetsTotalN, availN, assetsWithdrawnN, 0, fix320, result
		}
	}
	// An int64 overflow returns tecPATH_DRY. Exceeding the XRP cap within
	// int64 is an amount-construction failure and returns tefEXCEPTION.
	if integral {
		units := assetsWithdrawnN.ToInt64WithMode(state.RoundTowardsZero)
		if asset.IsNative() && aboveNativeMax(units) {
			return assetsTotalN, availN, assetsWithdrawnN, 0, fix320, ter.TefEXCEPTION
		}
	}

	if rules.Enabled(amendment.FeatureFixCleanup3_4_0) && shares != issuance.OutstandingAmount {
		if v.amountIsShares(vd) && assetsWithdrawnN.IsZero() && !assetsTotalN.Sub(lossN).IsZero() {
			return assetsTotalN, availN, assetsWithdrawnN, shares, fix320, ter.TecPRECISION_LOSS
		}
		dustBase := assetsTotalN
		if vd.LEVersion == VaultVersionFixedPrecision {
			dustBase = availN
		}
		if debitIsNonZeroDust(dustBase, assetsWithdrawnN, asset) {
			return assetsTotalN, availN, assetsWithdrawnN, shares, fix320, ter.TecPRECISION_LOSS
		}
	}
	return assetsTotalN, availN, assetsWithdrawnN, shares, fix320, ter.TesSUCCESS
}

func addWithdrawDestinationHolding(ctx *tx.ApplyContext, asset tx.Asset) ter.Result {
	delta, result := addEmptyHolding(ctx, ctx.AccountID, asset, ctx.PriorBalance())
	if result == ter.TecDUPLICATE {
		return ter.TesSUCCESS
	}
	if result != ter.TesSUCCESS {
		return result
	}
	if delta > 0 {
		ctx.Account.OwnerCount = tx.ConfineOwnerCount(ctx.Account.OwnerCount, int(delta))
	}
	return ter.TesSUCCESS
}

// Apply redeems the caller's shares for the underlying asset and delivers it to
// the destination. Reference: rippled VaultWithdraw::doApply.
func (v *VaultWithdraw) Apply(ctx *tx.ApplyContext) ter.Result {
	vaultID, ok := v.vaultIDBytes()
	if !ok {
		return ter.TefINTERNAL
	}
	vaultKey := keylet.VaultByID(vaultID)
	vd, err := readVault(ctx.View, vaultKey)
	if err != nil || vd == nil {
		return ter.TefINTERNAL
	}

	shareData, rerr := ctx.View.Read(keylet.MPTIssuance(vd.ShareMPTID))
	if rerr != nil || shareData == nil {
		return ter.TefINTERNAL
	}
	issuance, perr := state.ParseMPTokenIssuance(shareData)
	if perr != nil {
		return ter.TefINTERNAL
	}

	rules := ctx.Rules()
	asset := vaultAssetOf(vd)
	dstID, derr := v.destination(ctx.AccountID)
	if derr != nil {
		return ter.TefINTERNAL
	}
	rate := withdrawalTransferRate(ctx.View, rules, ctx.AccountID, dstID, asset)
	assetsTotalN, availN, assetsWithdrawnN, shares, fix320, result := v.withdrawalAmounts(ctx, vd, issuance, rate)
	if result != ter.TesSUCCESS {
		return result
	}
	fix340 := rules.FixCleanup3_4_0Enabled()
	integral := asset.IsNative() || asset.IsMPT()
	isFinal := shares == issuance.OutstandingAmount
	if vd.LEVersion == VaultVersionFixedPrecision && isFinal && !mustVaultNumber(vd.AssetsDeployed, rules).IsZero() {
		return ter.TecHAS_OBLIGATIONS
	}
	// The caller must hold enough shares.
	token, terr := readMPToken(ctx.View, keylet.MPTokenByID(vd.ShareMPTID, ctx.AccountID))
	if terr != nil {
		return ter.TefINTERNAL
	}
	if token == nil || token.MPTAmount < shares {
		return ter.TecINSUFFICIENT_FUNDS
	}

	if fix340 && !isFinal && assetsWithdrawnN.Signum() > 0 {
		// Check availability before clamping so an overdraw reports insufficient
		// funds even when the requested payout is below the posterior ULP.
		if availN.Cmp(assetsWithdrawnN) < 0 {
			return ter.TecINSUFFICIENT_FUNDS
		}
		if vd.LEVersion == VaultVersionFixedPrecision {
			vinfo := &VaultLending{
				VaultInfo: VaultInfo{Asset: asset}, LEVersion: vd.LEVersion,
				AssetsTotal: vd.AssetsTotal, AssetsAvailable: vd.AssetsAvailable,
				AssetsDeployed: vd.AssetsDeployed, YieldUnrealized: vd.YieldUnrealized,
				Scale: vd.Scale,
			}
			assetsWithdrawnN = DebitToPosteriorVaultScale(vinfo, assetsWithdrawnN, rules)
			if assetsWithdrawnN.IsZero() {
				return ter.TecPRECISION_LOSS
			}
		} else {
			assetsWithdrawnN, result = clampToAssetsTotalScale(
				assetsTotalN,
				assetsWithdrawnN.Negate(),
				integral,
			)
			if result != ter.TesSUCCESS {
				return result
			}
		}
	}

	// The vault must have enough available assets.
	if availN.Cmp(assetsWithdrawnN) < 0 {
		return ter.TecINSUFFICIENT_FUNDS
	}

	if fix320 && shares == issuance.OutstandingAmount {
		// Burning every outstanding share drains the vault: pay out all remaining
		// available assets and leave no dust behind. Reaching here with a non-zero
		// unrealized loss is impossible — the available-assets guard above rejects
		// it, since a waived loss makes assetsWithdrawn exceed the available total.
		assetsWithdrawnN = availN
		if vd.LEVersion != VaultVersionFixedPrecision {
			vd.AssetsTotal = ""
			vd.AssetsAvailable = ""
		}
	} else if vd.LEVersion != VaultVersionFixedPrecision {
		vd.AssetsTotal = numberToString(assetsTotalN.Sub(assetsWithdrawnN))
		vd.AssetsAvailable = numberToString(availN.Sub(assetsWithdrawnN))
	}
	assetsDeliveredN := SubtractTransferFee(assetsWithdrawnN, integral, rate, ctx.NumberContext())
	if assetsWithdrawnN.Signum() > 0 && assetsDeliveredN.IsZero() {
		return ter.TecPRECISION_LOSS
	}
	if vd.LEVersion == VaultVersionFixedPrecision {
		if result = UpdateVaultFixedBalances(ctx, vaultKey, assetsWithdrawnN.Negate(), zeroNumberForRules(rules), zeroNumberForRules(rules), zeroNumberForRules(rules)); result != ter.TesSUCCESS {
			return result
		}
	} else {
		if err := associateVaultAsset(vd, rules); err != nil {
			return ter.TefINTERNAL
		}
		newVault, serr := serializeVaultForRules(vd, rules)
		if serr != nil {
			return ter.TefINTERNAL
		}
		if uerr := ctx.View.Update(vaultKey, newVault); uerr != nil {
			return ter.TefINTERNAL
		}
	}

	// Burn the redeemed shares.
	if res := burnShares(ctx, vd.ShareMPTID, ctx.AccountID, shares); res != ter.TesSUCCESS {
		return res
	}
	if ctx.AccountID != vd.Owner {
		if res := removeEmptyShareMPToken(ctx, ctx.AccountID, vd.ShareMPTID); res != ter.TesSUCCESS && res != ter.TecHAS_OBLIGATIONS {
			return res
		}
	}

	// Deliver the asset to the destination, creating a holding when withdrawing
	// to self.
	if dstID == ctx.AccountID {
		if !rules.Enabled(amendment.FeatureFixCleanup3_4_0) || !assetsWithdrawnN.IsZero() {
			if res := addWithdrawDestinationHolding(ctx, asset); res != ter.TesSUCCESS {
				return res
			}
		}
	} else {
		dstAccount, err := tx.ReadAccountRoot(ctx.View, dstID)
		if err != nil {
			return ter.TefINTERNAL
		}
		if res := credential.VerifyDepositPreauth(ctx, v.CredentialIDs, ctx.AccountID, dstID, dstAccount); res != ter.TesSUCCESS {
			return res
		}
	}
	holding, herr := actualAssetHolding(ctx.View, vd.Account, asset, rules)
	if herr != nil || holding.Cmp(assetsWithdrawnN) < 0 {
		return ter.TefINTERNAL
	}
	if assetsDeliveredN.Cmp(assetsWithdrawnN) != 0 {
		return sendAssetThroughIssuer(ctx, vd.Account, dstID, asset, assetsWithdrawnN, assetsDeliveredN)
	}
	if res := sendAssetFromVault(ctx, vd.Account, dstID, asset, assetsWithdrawnN); res != ter.TesSUCCESS {
		return res
	}

	return ter.TesSUCCESS
}

// withdrawalTransferRate returns the transfer rate a withdrawal pays. Under
// fixCleanup3_5_0 a holder other than the issuer withdrawing to another such
// holder pays the issuer's fee; every other withdrawal is fee-free.
func withdrawalTransferRate(view tx.ReadOnlyLedgerView, rules *amendment.Rules, account, destination [20]byte, asset tx.Asset) uint32 {
	if !rules.Enabled(amendment.FeatureFixCleanup3_5_0) || asset.IsNative() || destination == account {
		return tx.TransferRateParity
	}
	if asset.IsMPT() {
		id, ok := assetMPTID(asset)
		if !ok || mptIDIssuer(id) == account || mptIDIssuer(id) == destination {
			return tx.TransferRateParity
		}
		return mptutil.TransferRate(view, id)
	}
	issuer, err := state.DecodeAccountID(asset.Issuer)
	if err != nil || issuer == account || issuer == destination {
		return tx.TransferRateParity
	}
	return tx.GetTransferRateByID(view, issuer)
}

// addTransferFee returns what must leave the sender for n to reach the
// receiver once the issuer keeps its fee at rate, rounded up.
func addTransferFee(n state.XRPLNumber, integral bool, rate uint32, numberContext state.NumberContext) state.XRPLNumber {
	if rate == tx.TransferRateParity {
		return n
	}
	return mulAssetRatio(n, integral, rate, tx.TransferRateParity, true, numberContext)
}

// SubtractTransferFee returns what reaches the receiver when n leaves the
// sender and the issuer keeps its fee at rate, rounded down.
func SubtractTransferFee(n state.XRPLNumber, integral bool, rate uint32, numberContext state.NumberContext) state.XRPLNumber {
	if rate == tx.TransferRateParity {
		return n
	}
	return mulAssetRatio(n, integral, tx.TransferRateParity, rate, false, numberContext)
}

// mulAssetRatio returns n * num / den at the asset's precision: exact for an
// integral asset, rounded to the 16-digit IOU mantissa otherwise.
func mulAssetRatio(n state.XRPLNumber, integral bool, num, den uint32, roundUp bool, numberContext state.NumberContext) state.XRPLNumber {
	prototype := state.NewIssuedAmountFromValue(0, 0, "", "")
	if integral {
		prototype = state.NewMPTAmountDirect(0, "", "")
	}
	amount := numberContext.ToAmount(n, prototype, state.RoundToNearest)
	return numberContext.FromAmount(amount.MulRatioWithNumberContext(num, den, roundUp, numberContext), state.RoundToNearest)
}
