package vault

import (
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/LeJamon/go-xrpl/amendment"
	codecTypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// VaultCreate creates a new vault.
type VaultCreate struct {
	tx.BaseTx

	// Asset is the asset the vault holds (required)
	Asset tx.Asset `json:"Asset" xrpl:"Asset,asset"`

	// Data is arbitrary data (optional)
	Data string `json:"Data,omitempty" xrpl:"Data,omitempty"`

	// DomainID is the permissioned domain ID (optional)
	DomainID string `json:"DomainID,omitempty" xrpl:"DomainID,omitempty"`

	// AssetsMaximum is the maximum assets the vault can hold (optional). It is a
	// NUMBER field, carried as its decimal/scientific string form.
	AssetsMaximum *string `json:"AssetsMaximum,omitempty" xrpl:"AssetsMaximum,omitempty"`

	// MPTokenMetadata is metadata for the vault shares (optional)
	MPTokenMetadata string `json:"MPTokenMetadata,omitempty" xrpl:"MPTokenMetadata,omitempty"`

	// WithdrawalPolicy configures withdrawal rules (optional)
	WithdrawalPolicy *uint8 `json:"WithdrawalPolicy,omitempty" xrpl:"WithdrawalPolicy,omitempty"`

	// Scale is the asset scale for the share issuance (optional, IOU only, 0..18).
	Scale *uint8 `json:"Scale,omitempty" xrpl:"Scale,omitempty"`

	VaultKind *uint8 `json:"VaultKind,omitempty" xrpl:"VaultKind,omitempty"`

	SubscriptionDate *uint32 `json:"SubscriptionDate,omitempty" xrpl:"SubscriptionDate,omitempty"`
	RedemptionDate   *uint32 `json:"RedemptionDate,omitempty" xrpl:"RedemptionDate,omitempty"`
}

func (v *VaultCreate) UnmarshalJSON(data []byte) error {
	type alias VaultCreate
	decoded := struct {
		AssetsMaximum json.RawMessage `json:"AssetsMaximum"`
		*alias
	}{alias: (*alias)(v)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.AssetsMaximum != nil {
		maximum, err := parseAssetsMaximumJSON(decoded.AssetsMaximum)
		if err != nil {
			return err
		}
		v.AssetsMaximum = maximum
	}
	return nil
}

// NewVaultCreate creates a new VaultCreate transaction
func NewVaultCreate(account string, asset tx.Asset) *VaultCreate {
	return &VaultCreate{
		BaseTx: *tx.NewBaseTx(tx.TypeVaultCreate, account),
		Asset:  asset,
	}
}

func (v *VaultCreate) TxType() tx.Type {
	return tx.TypeVaultCreate
}

// Reference: rippled VaultCreate.cpp preflight()
// GetFlagsMask adopts the engine FlagsMasker seam with the VaultCreate-specific
// invalid-flags mask (rippled VaultCreate::getFlagsMask = tfVaultCreateMask),
// checked at preflight0.
func (v *VaultCreate) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tfVaultCreateMask
}

func (v *VaultCreate) Validate() error {
	if err := v.BaseTx.Validate(); err != nil {
		return err
	}

	// Asset is required (an issued currency, XRP, or an MPT issuance).
	if v.Asset.Currency == "" && !v.Asset.IsMPT() {
		return ErrVaultAssetRequired
	}

	// Data is a Blob: present-but-empty and over-length (in decoded bytes)
	// are both rejected.
	if v.Data != "" || v.Common.HasField("Data") {
		dataBytes, err := decodeBlob(v.Data)
		if err != nil {
			return ErrVaultDataTooLong
		}
		if len(dataBytes) == 0 {
			return ErrVaultDataEmpty
		}
		if len(dataBytes) > MaxVaultDataLength {
			return ErrVaultDataTooLong
		}
	}

	// Validate WithdrawalPolicy if present
	if v.WithdrawalPolicy != nil {
		if *v.WithdrawalPolicy != VaultStrategyFirstComeFirstServe {
			return ErrVaultWithdrawalPolicy
		}
	}

	// Validate DomainID if present
	if v.DomainID != "" || v.Common.HasField("DomainID") {
		if _, err := tx.ParseHash256NonZero(v.DomainID); err != nil {
			if isZeroHash(v.DomainID) {
				return ErrVaultDomainIDZero
			}
			return ter.Errorf(ter.TemMALFORMED, "DomainID must be a valid 256-bit hash")
		}
		// DomainID only allowed on private vaults
		if v.Common.Flags == nil || (*v.Common.Flags&VaultFlagPrivate) == 0 {
			return ErrVaultDomainNotPrivate
		}
	}

	if err := validateAssetsMaximum(v.AssetsMaximum); err != nil {
		return err
	}

	// MPTokenMetadata is a Blob: present-but-empty and over-length (in decoded
	// bytes) are both rejected.
	if v.MPTokenMetadata != "" || v.Common.HasField("MPTokenMetadata") {
		metaBytes, err := decodeBlob(v.MPTokenMetadata)
		if err != nil {
			return ErrVaultMetadataTooLong
		}
		if len(metaBytes) == 0 {
			return ErrVaultMetadataEmpty
		}
		if len(metaBytes) > MaxMPTokenMetadataLength {
			return ErrVaultMetadataTooLong
		}
	}

	// Scale is only valid for an IOU asset and must not exceed the max IOU scale.
	if v.Scale != nil {
		if isNativeAsset(v.Asset) || v.Asset.IsMPT() {
			return ErrVaultScaleForbidden
		}
		if *v.Scale > vaultMaximumIOUScale {
			return ErrVaultScaleTooLarge
		}
	}

	return v.validateLifecycle()
}

// isNativeAsset reports whether a is the native XRP asset.
func isNativeAsset(a tx.Asset) bool {
	return a.IsNative()
}

// PreflightRules rejects an AssetsMaximum out of range for the asset.
func (v *VaultCreate) PreflightRules(rules *amendment.Rules) error {
	if v.Scale != nil {
		maxScale := vaultMaximumIOUScale
		if DefaultVaultVersion(rules) == VaultVersionFixedPrecision {
			maxScale = vaultMaximumFixedIOUScale
		}
		if *v.Scale > maxScale {
			return ErrVaultScaleTooLarge
		}
	}
	if !checkAssetsMaximumRepresentable(v.AssetsMaximum, v.Asset, rules) {
		return ter.Errorf(ter.TemMALFORMED, "AssetsMaximum is out of range for the asset")
	}
	return nil
}

func valueOrScale(scale *uint8) uint8 {
	if scale == nil {
		return vaultDefaultIOUScale
	}
	return *scale
}

func (v *VaultCreate) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(v)
}

func (v *VaultCreate) RequiredAmendments() [][32]byte {
	amendments := [][32]byte{amendment.FeatureSingleAssetVault, amendment.FeatureMPTokensV1}
	if v.DomainID != "" || v.Common.HasField("DomainID") {
		amendments = append(amendments, amendment.FeaturePermissionedDomains)
	}
	return amendments
}

func (v *VaultCreate) hasVaultKind() bool {
	return v.VaultKind != nil || v.Common.HasField("VaultKind")
}

func (v *VaultCreate) hasLifecycleFields() bool {
	return v.hasVaultKind() || v.SubscriptionDate != nil || v.Common.HasField("SubscriptionDate") ||
		v.RedemptionDate != nil || v.Common.HasField("RedemptionDate")
}

func (v *VaultCreate) vaultKindValue() uint8 {
	if v.VaultKind != nil {
		return *v.VaultKind
	}
	return VaultKindOpenEnded
}

func (v *VaultCreate) validateLifecycle() error {
	kind := v.vaultKindValue()
	if kind != VaultKindOpenEnded && kind != VaultKindClosedEnded {
		return ErrVaultKindInvalid
	}
	subscriptionPresent := v.SubscriptionDate != nil || v.Common.HasField("SubscriptionDate")
	redemptionPresent := v.RedemptionDate != nil || v.Common.HasField("RedemptionDate")
	if kind == VaultKindOpenEnded {
		if subscriptionPresent || redemptionPresent {
			return ErrVaultDatesForbidden
		}
		return nil
	}
	if !subscriptionPresent || !redemptionPresent || v.SubscriptionDate == nil || v.RedemptionDate == nil {
		return ErrVaultDatesRequired
	}
	if !IsValidClosedEndedGap(*v.SubscriptionDate, *v.RedemptionDate) {
		return ErrVaultDatesInvalid
	}
	return nil
}

// CheckExtraFeatures gates lifecycle fields before common preflight checks.
func (v *VaultCreate) CheckExtraFeatures(rules *amendment.Rules) error {
	if v.hasLifecycleFields() && (rules == nil || !rules.Enabled(amendment.FeatureLendingProtocolV1_1)) {
		return ter.Errorf(ter.TemDISABLED, "LendingProtocolV1_1 amendment is disabled")
	}
	return nil
}

// Preclaim runs the stateful checks: the vault asset must be addable, must not
// be issued by a pseudo-account, must not be frozen for the owner, a private
// vault's DomainID must exist, and the derived pseudo-account must not collide.
// Reference: rippled VaultCreate::preclaim.
func (v *VaultCreate) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(v.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	asset := v.Asset

	if res := canAddHolding(view, asset); res != ter.TesSUCCESS {
		return res
	}

	// A vault must not hold an asset issued by a pseudo-account (e.g. AMM LP
	// tokens or other vault shares) — such an asset could never be clawed back.
	if asset.IsMPT() {
		if id, ok := assetMPTID(asset); ok && tx.IsPseudoAccountID(view, mptIDIssuer(id)) {
			return ter.TecWRONG_ASSET
		}
	} else if !isNativeAsset(asset) && asset.Issuer != "" {
		if issuerID, derr := state.DecodeAccountID(asset.Issuer); derr == nil {
			if tx.IsPseudoAccountID(view, issuerID) {
				return ter.TecWRONG_ASSET
			}
		}
	}

	if res := mptutil.CheckFrozen(view, accountID, asset); res != ter.TesSUCCESS {
		return res
	}

	if v.DomainID != "" {
		domainID, derr := hex.DecodeString(v.DomainID)
		if derr != nil || len(domainID) != 32 {
			return ter.TemMALFORMED
		}
		var id [32]byte
		copy(id[:], domainID)
		if exists, _ := view.Exists(keylet.PermissionedDomainByID(id)); !exists {
			return ter.TecOBJECT_NOT_FOUND
		}
	}

	vaultKey := keylet.Vault(accountID, v.GetCommon().SeqProxy())
	if tx.PseudoAccountAddress(view, config.ParentHash, vaultKey.Key) == ([20]byte{}) {
		return ter.TerADDRESS_COLLISION
	}

	if config.RequireRules().Enabled(amendment.FeatureLendingProtocolV1_1) {
		if (v.SubscriptionDate != nil && config.ParentCloseTime >= *v.SubscriptionDate) ||
			(v.RedemptionDate != nil && config.ParentCloseTime >= *v.RedemptionDate) {
			return ter.TecEXPIRED
		}
	}
	if DefaultVaultVersion(config.RequireRules()) == VaultVersionFixedPrecision && v.AssetsMaximum != nil {
		maximum, nerr := parseCreateSetNumberForRules(*v.AssetsMaximum, config.RequireRules())
		if nerr != nil || !IsOnAssetBaseGrid(v.Asset, maximum, baseScaleForAsset(v.Asset, valueOrScale(v.Scale))) {
			return ter.TecPRECISION_LOSS
		}
	}

	return ter.TesSUCCESS
}

// Apply creates the vault ledger entry, its pseudo-account, and the share
// MPTokenIssuance held by that pseudo-account.
// Reference: rippled VaultCreate::doApply.
func (v *VaultCreate) Apply(ctx *tx.ApplyContext) ter.Result {
	accountID := ctx.AccountID
	owner := ctx.Account
	asset := v.Asset
	sequence := v.GetCommon().SeqProxy()

	vaultKey := keylet.Vault(accountID, sequence)
	if exists, _ := ctx.View.Exists(vaultKey); exists {
		return ter.TecDUPLICATE
	}

	// Link the vault into the owner's directory.
	ownerDirKey := keylet.OwnerDir(accountID)
	vaultDir, err := state.DirInsert(ctx.View, ownerDirKey, vaultKey.Key, false, func(d *state.DirectoryNode) {
		d.Owner = accountID
	})
	if err != nil {
		return ter.TecDIR_FULL
	}

	newOwnerCount := tx.ConfineOwnerCount(owner.OwnerCount, 2)
	if ctx.PriorBalance() < ctx.AccountReserve(newOwnerCount) {
		return ter.TecINSUFFICIENT_RESERVE
	}

	// Compute the share issuance scale and flags. Scale applies to IOU assets
	// only; XRP and MPT vaults use scale 0.
	scale := uint8(0)
	if !isNativeAsset(asset) && !asset.IsMPT() {
		if v.Scale != nil {
			scale = *v.Scale
		} else {
			scale = vaultDefaultIOUScale
		}
	}
	txFlags := v.GetFlags()
	mptFlags := uint32(0)
	if txFlags&VaultFlagShareNonTransferable == 0 {
		mptFlags |= entry.LsfMPTCanEscrow | entry.LsfMPTCanTrade | entry.LsfMPTCanTransfer
	}
	if txFlags&VaultFlagPrivate != 0 {
		mptFlags |= entry.LsfMPTRequireAuth
	}

	// Create the pseudo-account, inserted before holdings so trust-line creation
	// can read it back.
	pseudoID, pseudo, res := tx.CreatePseudoAccount(ctx, vaultKey.Key, tx.PseudoVaultID)
	if res != ter.TesSUCCESS {
		return res
	}

	// Create the share MPTokenIssuance held by the pseudo-account.
	shareMPTID := keylet.MakeMPTID(1, pseudoID)
	shareKey := keylet.MPTIssuance(shareMPTID)
	issuance := &state.MPTokenIssuanceData{
		Issuer:            pseudoID,
		Sequence:          1,
		OutstandingAmount: 0,
		Flags:             mptFlags,
		AssetScale:        scale,
	}
	if v.MPTokenMetadata != "" {
		issuance.MPTokenMetadata = v.MPTokenMetadata
	}
	if v.DomainID != "" {
		domainID := strings.ToUpper(v.DomainID)
		issuance.DomainID = &domainID
	}
	pseudoDirKey := keylet.OwnerDir(pseudoID)
	shareDir, err := state.DirInsert(ctx.View, pseudoDirKey, shareKey.Key, false, func(d *state.DirectoryNode) {
		d.Owner = pseudoID
	})
	if err != nil {
		return ter.TecDIR_FULL
	}
	issuance.OwnerNode = shareDir.Page
	pseudo.OwnerCount++

	// Give the pseudo-account an empty holding for the vault asset (a trust line
	// for an IOU asset; nothing for XRP).
	lineDelta, res := addEmptyHolding(ctx, pseudoID, asset, ctx.PriorBalance())
	if res != ter.TesSUCCESS {
		return res
	}
	pseudo.OwnerCount = uint32(int32(pseudo.OwnerCount) + lineDelta)

	// Post-fixCleanup3_2_0: surface the pseudo-account's holding of the underlying
	// (its MPToken for an MPT asset, its trust line for an IOU) on the share
	// issuance, so a share's transferability/tradability/freeze inherit from the
	// underlying. XRP underlyings leave it unset.
	if ctx.Rules().FixCleanup3_2_0Enabled() && !asset.IsNative() {
		var holdingKey [32]byte
		if asset.IsMPT() {
			id, mok := assetMPTID(asset)
			if !mok {
				return ter.TefINTERNAL
			}
			holdingKey = keylet.MPTokenByID(id, pseudoID).Key
		} else {
			issuerID, derr := state.DecodeAccountID(asset.Issuer)
			if derr != nil {
				return ter.TefINTERNAL
			}
			holdingKey = keylet.Line(pseudoID, issuerID, asset.Currency).Key
		}
		refHex := protocol.UpperHex(holdingKey[:])
		issuance.ReferenceHolding = &refHex
	}

	// Build and insert the vault entry.
	policy := VaultStrategyFirstComeFirstServe
	if v.WithdrawalPolicy != nil {
		policy = *v.WithdrawalPolicy
	}
	vd := &vaultData{
		Owner:            accountID,
		Account:          pseudoID,
		Sequence:         sequence,
		OwnerNode:        vaultDir.Page,
		ShareMPTID:       shareMPTID,
		Asset:            asset,
		WithdrawalPolicy: policy,
		Scale:            scale,
		Flags:            txFlags & VaultFlagPrivate,
		Data:             v.Data,
	}
	version := DefaultVaultVersion(ctx.Rules())
	if version != 0 {
		vd.VaultKind = v.vaultKindValue()
		if vd.VaultKind == VaultKindClosedEnded {
			subscriptionDate := *v.SubscriptionDate
			redemptionDate := *v.RedemptionDate
			vd.SubscriptionDate = &subscriptionDate
			vd.RedemptionDate = &redemptionDate
		}
		vd.LEVersion = version
		if version == VaultVersionFixedPrecision {
			vd.AssetsDeployed = ""
			vd.YieldUnrealized = ""
		}
	}
	if asset.IsMPT() {
		vd.AssetIsMPT = true
		if id, ok := assetMPTID(asset); ok {
			vd.AssetMPTID = id
		}
	}
	if v.AssetsMaximum != nil {
		maximum, nerr := parseCreateSetNumberForRules(*v.AssetsMaximum, ctx.Rules())
		if nerr != nil {
			return ter.TefINTERNAL
		}
		vd.AssetsMaximum = canonicalCreateSetAssetsMaximum(asset, maximum)
	}
	if err := associateVaultAsset(vd, ctx.Rules()); err != nil {
		return ter.TefINTERNAL
	}
	vaultBytes, err := serializeVaultForRules(vd, ctx.Rules())
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Insert(vaultKey, vaultBytes); err != nil {
		return ter.TefINTERNAL
	}

	// Persist the pseudo-account's final owner count.
	pseudoBytes, err := state.SerializeAccountRoot(pseudo)
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Update(keylet.Account(pseudoID), pseudoBytes); err != nil {
		return ter.TefINTERNAL
	}

	shareBytes, err := state.SerializeMPTokenIssuance(issuance)
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Insert(shareKey, shareBytes); err != nil {
		return ter.TefINTERNAL
	}

	// Charge the owner for the vault + pseudo-account before creating the owner's
	// own share MPToken (which bumps the owner count once more).
	owner.OwnerCount = newOwnerCount

	// Explicitly create the vault owner's share MPToken.
	if res := ensureHolderMPToken(ctx, accountID, shareMPTID); res != ter.TesSUCCESS {
		return res
	}
	// A private vault authorizes its owner's shares up front.
	if txFlags&VaultFlagPrivate != 0 {
		if res := authorizeHolderMPToken(ctx, accountID, shareMPTID); res != ter.TesSUCCESS {
			return res
		}
	}

	return ter.TesSUCCESS
}

// decodeBlob decodes a hex-encoded Blob field to its raw bytes.
func decodeBlob(s string) ([]byte, error) {
	return (&codecTypes.Blob{}).FromJSON(s)
}

// isZeroHash reports whether s is a valid 64-char hex string decoding to the
// all-zero 256-bit hash.
func isZeroHash(s string) bool {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return false
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
