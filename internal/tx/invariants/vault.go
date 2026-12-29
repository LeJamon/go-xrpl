package invariants

import (
	"bytes"
	"encoding/json"
	"math/big"
	"slices"
	"strconv"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// vvMaxMPTokenAmount is the default share-supply cap (2^63-1) when a share
// issuance omits MaximumAmount.
const vvMaxMPTokenAmount = protocol.MaxMPTokenAmount

// vvAsset is a vault's underlying asset: native XRP, an MPT, or an IOU.
type vvAsset struct {
	isXRP       bool
	isMPT       bool
	mptID       [24]byte
	currency    string
	issuer      [20]byte // IOU issuer
	numberScale state.MantissaScale
}

func (a vvAsset) integral() bool { return a.isXRP || a.isMPT }

// issuerID returns the asset's issuer: the IOU issuer, or the account embedded in
// an MPT issuance ID. Native XRP has no issuer (zero value).
func (a vvAsset) issuerID() [20]byte {
	if a.isMPT {
		var id [20]byte
		copy(id[:], a.mptID[4:])
		return id
	}
	return a.issuer
}

func (a vvAsset) equal(b vvAsset) bool {
	return a.isXRP == b.isXRP && a.isMPT == b.isMPT &&
		a.mptID == b.mptID && a.currency == b.currency && a.issuer == b.issuer
}

// scaleOf returns the decimal scale of n for this asset (0 for integral assets).
func (a vvAsset) scaleOf(n state.XRPLNumber) int {
	return n.AssetExponent(a.integral(), state.RoundToNearest)
}

// round snaps n to this asset's precision at the given decimal scale.
func (a vvAsset) round(n state.XRPLNumber, scale int) state.XRPLNumber {
	return a.roundMode(n, scale, state.RoundToNearest)
}

func (a vvAsset) roundMode(n state.XRPLNumber, scale int, mode state.RoundingMode) state.XRPLNumber {
	if a.integral() || n.IsZero() {
		return n.RoundToAssetScale(a.integral(), scale, mode)
	}

	iou := n.ToIOUAmountValueRounded(mode)
	if iou.Exponent() >= scale {
		return state.NewXRPLNumberScaled(
			iou.Mantissa(), iou.Exponent(), a.numberScale, state.RoundToNearest)
	}

	// Round the canonical IOU coefficient to the requested decimal exponent.
	divisor := new(big.Int).Exp(
		big.NewInt(10), big.NewInt(int64(scale-iou.Exponent())), nil)
	mantissa := big.NewInt(iou.Mantissa())
	negative := mantissa.Sign() < 0
	mantissa.Abs(mantissa)
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(mantissa, divisor, remainder)

	increment := false
	switch mode {
	case state.RoundDownward:
		increment = negative && remainder.Sign() != 0
	case state.RoundUpward:
		increment = !negative && remainder.Sign() != 0
	case state.RoundToNearest:
		twiceRemainder := new(big.Int).Lsh(new(big.Int).Set(remainder), 1)
		cmp := twiceRemainder.Cmp(divisor)
		increment = cmp > 0 || cmp == 0 && quotient.Bit(0) == 1
	}
	if increment {
		quotient.Add(quotient, big.NewInt(1))
	}
	if negative {
		quotient.Neg(quotient)
	}
	return state.NewXRPLNumberScaled(
		quotient.Int64(), scale, a.numberScale, state.RoundToNearest)
}

func (a vvAsset) makeDelta(before, after state.XRPLNumber) vvDelta {
	return vvDelta{delta: after.Sub(before), scale: max(a.scaleOf(after), a.scaleOf(before))}
}

// vvVault is the checker's view of a Vault ledger entry.
type vvVault struct {
	key                 [32]byte
	asset               vvAsset
	pseudoID            [20]byte
	owner               [20]byte
	shareMPTID          [24]byte
	assetsTotal         state.XRPLNumber
	assetsAvailable     state.XRPLNumber
	assetsMaximum       state.XRPLNumber
	lossUnrealized      state.XRPLNumber
	assetsDeployed      state.XRPLNumber
	yieldUnrealized     state.XRPLNumber
	leVersion           uint8
	scale               uint8
	vaultKind           uint8
	hasVaultKind        bool
	subscriptionDate    uint32
	hasSubscriptionDate bool
	redemptionDate      uint32
	hasRedemptionDate   bool
}

func (v vvVault) holdsNoAssets() bool {
	return v.assetsAvailable.IsZero() && v.assetsTotal.IsZero()
}

// vvShares is the checker's view of a share MPTokenIssuance.
type vvShares struct {
	shareMPTID  [24]byte
	sharesTotal uint64
	sharesMax   uint64
}

// vvDelta is a balance change and the coarsest decimal scale it should round to.
type vvDelta struct {
	delta state.XRPLNumber
	scale int
}

// checkValidVault is the ValidVault entry point. finalize consults what visit
// records only once a Vault entry is present, so a transaction touching none
// skips decoding its entries.
func checkValidVault(tx Transaction, result Result, fee uint64, entries []InvariantEntry, view ReadView, rules *amendment.Rules, numberContexts ...state.NumberContext) *InvariantViolation {
	return validVault(tx, result, fee, entries, view, rules, touchesVault(entries), numberContexts...)
}

func touchesVault(entries []InvariantEntry) bool {
	return slices.ContainsFunc(entries, func(e InvariantEntry) bool { return e.EntryType == entry.TypeVault })
}

func validVault(tx Transaction, result Result, fee uint64, entries []InvariantEntry, view ReadView, rules *amendment.Rules, visit bool, numberContexts ...state.NumberContext) *InvariantViolation {
	if result != TesSUCCESS {
		return nil
	}
	if !visit && !hasPrivilege(tx.TxType(), mustModifyVault) {
		return nil
	}

	numberContext := txcore.NumberContextForRules(rules)
	if len(numberContexts) > 0 {
		numberContext = numberContexts[0]
	}
	c := &vvChecker{
		deltas:        map[[32]byte]vvDelta{},
		view:          view,
		fee:           fee,
		txType:        tx.TxType(),
		rules:         rules,
		numberContext: numberContext,
		numberScale:   numberContext.Scale(),
		hasTxField:    tx.TxHasField,
	}
	if flat, err := tx.Flatten(); err == nil {
		c.flat = flat
	}
	c.txAccountID, _ = state.DecodeAccountID(tx.TxAccount())
	if provider, ok := tx.(FeePayerProvider); ok {
		c.feePayerID, c.feePayerPreFunded, c.feePayerKnown = provider.FeePayer()
	}
	if provider, ok := tx.(CurrentCloseTimeProvider); ok {
		c.currentCloseTime, c.currentCloseTimeKnown = provider.CurrentCloseTime()
	}
	if visit {
		c.visit(entries)
	}

	msg := c.finalize()
	if msg == "" {
		return nil
	}
	// return !enforce: a violation only fails the tx when SingleAssetVault is on.
	if rules == nil || !rules.Enabled(amendment.FeatureSingleAssetVault) {
		return nil
	}
	return &InvariantViolation{Name: "ValidVault", Message: msg}
}

type vvChecker struct {
	beforeVault  []vvVault
	afterVault   []vvVault
	beforeShares []vvShares
	afterShares  []vvShares
	deltas       map[[32]byte]vvDelta

	view                  ReadView
	fee                   uint64
	txType                TxType
	flat                  map[string]any
	txAccountID           [20]byte
	rules                 *amendment.Rules
	numberContext         state.NumberContext
	numberScale           state.MantissaScale
	hasTxField            func(string) bool
	feePayerID            [20]byte
	feePayerKnown         bool
	feePayerPreFunded     bool
	currentCloseTime      uint32
	currentCloseTimeKnown bool
}

// vaultMinScale is the decimal scale that balance deltas round to before the
// deposit/withdraw reconciliation. Post-fixCleanup3_2_0 it is simply the
// posterior AssetsTotal scale; pre-amendment it is the coarsest scale across the
// supplied deltas.
func (c *vvChecker) vaultMinScale(vaultAsset vvAsset, afterVault vvVault, deltas ...vvDelta) int {
	if c.rules != nil && c.rules.FixCleanup3_2_0Enabled() {
		return vaultAsset.scaleOf(afterVault.assetsTotal)
	}
	return vvCoarsestScale(deltas...)
}

// visit is the visitEntry phase: it classifies every modified entry and records
// the vault objects, share issuances, and balance deltas the finalize phase
// reconciles.
func (c *vvChecker) visit(entries []InvariantEntry) {
	for _, e := range entries {
		delta := vvZero(c.numberScale)
		scale := 0
		sign := 0

		if e.Before != nil {
			if bf, err := e.model(e.Before); err == nil {
				switch e.EntryType {
				case entry.TypeVault:
					if v, ok := vvMakeVault(bf, e.Key, c.numberScale); ok {
						c.beforeVault = append(c.beforeVault, v)
					}
				case entry.TypeMPTokenIssuance:
					c.beforeShares = append(c.beforeShares, vvMakeShares(bf))
					delta = vvNumFromU64(vvU64(bf, "OutstandingAmount"), c.numberScale)
					scale, sign = 0, 1
				case entry.TypeMPToken:
					delta = vvNumFromU64(vvU64(bf, "MPTAmount"), c.numberScale)
					scale, sign = 0, -1
				case entry.TypeAccountRoot:
					delta = vvNumFromI64(vvI64(bf, "Balance"), c.numberScale)
					scale, sign = 0, -1
				case entry.TypeRippleState:
					amt := vvBalanceAmount(bf)
					delta = vvNumFromAmount(amt, c.numberScale)
					scale, sign = amt.Exponent(), -1
				}
			}
		}

		if !e.IsDelete && e.After != nil {
			if af, err := e.model(e.After); err == nil {
				switch e.EntryType {
				case entry.TypeVault:
					if v, ok := vvMakeVault(af, e.Key, c.numberScale); ok {
						c.afterVault = append(c.afterVault, v)
					}
				case entry.TypeMPTokenIssuance:
					c.afterShares = append(c.afterShares, vvMakeShares(af))
					delta = delta.Sub(vvNumFromU64(vvU64(af, "OutstandingAmount"), c.numberScale))
					scale, sign = 0, 1
				case entry.TypeMPToken:
					delta = delta.Sub(vvNumFromU64(vvU64(af, "MPTAmount"), c.numberScale))
					scale, sign = 0, -1
				case entry.TypeAccountRoot:
					delta = delta.Sub(vvNumFromI64(vvI64(af, "Balance"), c.numberScale))
					scale, sign = 0, -1
				case entry.TypeRippleState:
					amt := vvBalanceAmount(af)
					delta = delta.Sub(vvNumFromAmount(amt, c.numberScale))
					// A line created by the transaction has no before scale.
					if sign == 0 || amt.Exponent() > scale {
						scale = amt.Exponent()
					}
					sign = -1
				}
			}
		}

		if sign != 0 {
			if sign < 0 {
				delta = delta.Negate()
			}
			c.deltas[e.Key] = vvDelta{delta: delta, scale: scale}
		}
	}
}

// deltaAssets returns the change in id's holding of vaultAsset, if any.
func (c *vvChecker) deltaAssets(vaultAsset vvAsset, id [20]byte) (vvDelta, bool) {
	if vaultAsset.isXRP {
		d, ok := c.deltas[keylet.Account(id).Key]
		return d, ok
	}
	if vaultAsset.isMPT {
		d, ok := c.deltas[keylet.MPTokenByID(vaultAsset.mptID, id).Key]
		return d, ok
	}
	d, ok := c.deltas[keylet.Line(id, vaultAsset.issuer, vaultAsset.currency).Key]
	if !ok {
		return vvDelta{}, false
	}
	// The RippleState balance is stored from the low account's perspective; flip
	// it to id's perspective when id is the high account.
	if bytes.Compare(id[:], vaultAsset.issuer[:]) > 0 {
		d.delta = d.delta.Negate()
	}
	return d, true
}

// Without resolved context, prefunded sponsorship cannot be distinguished
// from cosigned sponsorship; engine callers always supply that context.
func (c *vvChecker) feePayerForCorrection() ([20]byte, bool) {
	if c.feePayerKnown {
		return c.feePayerID, c.feePayerPreFunded
	}
	if c.flat != nil {
		if flattenedUint32Field(c.flat, "SponsorFlags")&txcore.SpfSponsorFee != 0 {
			if sponsor, ok := c.flat["Sponsor"].(string); ok {
				if id, err := txcore.DecodeAccountIDField(sponsor, true); err == nil {
					return id, false
				}
			}
		}
		if delegate, ok := c.flat["Delegate"].(string); ok {
			if id, err := txcore.DecodeAccountIDField(delegate, true); err == nil {
				return id, false
			}
		}
	}
	return c.txAccountID, false
}

// Remove the actual fee payer's fee from economic XRP deltas. A prefunded
// fee changes the Sponsorship object, so no AccountRoot needs correction.
func (c *vvChecker) deltaAssetsForParty(vaultAsset vvAsset, id [20]byte) (vvDelta, bool) {
	ret, ok := c.deltaAssets(vaultAsset, id)
	if !ok || !vaultAsset.isXRP {
		return ret, ok
	}

	feePayerID, feePayerPreFunded := c.feePayerForCorrection()
	fix340 := c.rules != nil && c.fixCleanup3_4_0Enabled()
	if !fix340 {
		// Legacy correction applies only when Account also pays the fee.
		if id != c.txAccountID || feePayerID != id {
			return ret, ok
		}
		ret.delta = ret.delta.Add(vvNumFromI64(int64(c.fee), c.numberScale))
		if ret.delta.IsZero() {
			return vvDelta{}, false
		}
		return ret, true
	}

	if !feePayerPreFunded && feePayerID == id {
		ret.delta = ret.delta.Add(vvNumFromI64(int64(c.fee), c.numberScale))
	}
	// Normalize an economically zero AccountRoot delta so a touched sender cannot
	// be mistaken for a second payout recipient.
	if ret.delta.IsZero() {
		return vvDelta{}, false
	}
	return ret, true
}

func (c *vvChecker) deltaAssetsTxAccount(vaultAsset vvAsset) (vvDelta, bool) {
	return c.deltaAssetsForParty(vaultAsset, c.txAccountID)
}

// deltaShares returns the change in id's share holding for the vault, reading the
// share issuance's OutstandingAmount for the pseudo-account and a holder MPToken
// otherwise.
func (c *vvChecker) deltaShares(afterVault vvVault, id [20]byte) (vvDelta, bool) {
	var key [32]byte
	if id == afterVault.pseudoID {
		key = keylet.MPTIssuance(afterVault.shareMPTID).Key
	} else {
		key = keylet.MPTokenByID(afterVault.shareMPTID, id).Key
	}
	d, ok := c.deltas[key]
	return d, ok
}

func (c *vvChecker) flatStr(key string) (string, bool) {
	v, ok := c.flat[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func (c *vvChecker) flatAccountID(key string) ([20]byte, bool) {
	s, ok := c.flatStr(key)
	if !ok || s == "" {
		return [20]byte{}, false
	}
	id, err := state.DecodeAccountID(s)
	if err != nil {
		return [20]byte{}, false
	}
	return id, true
}

func (c *vvChecker) flatAmount(key string) (state.Amount, bool) {
	v, ok := c.flat[key]
	if !ok {
		return state.Amount{}, false
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return state.Amount{}, false
	}
	amt, err := state.AmountFromJSON(raw)
	if err != nil {
		return state.Amount{}, false
	}
	return amt, true
}

func (c *vvChecker) txHasField(name string) bool {
	if c.hasTxField != nil && c.hasTxField(name) {
		return true
	}
	_, ok := c.flat[name]
	return ok
}

func (c *vvChecker) fixCleanup3_4_0Enabled() bool {
	return c.rules != nil && c.rules.Enabled(amendment.FeatureFixCleanup3_4_0)
}

func (c *vvChecker) vaultPhase(v vvVault) vault.VaultPhase {
	kind := vault.VaultKindOpenEnded
	if v.hasVaultKind {
		kind = v.vaultKind
	}
	var subscription, redemption *uint32
	if v.hasSubscriptionDate && c.currentCloseTimeKnown {
		subscription = &v.subscriptionDate
	}
	if v.hasRedemptionDate {
		redemption = &v.redemptionDate
	}
	return vault.GetVaultPhase(kind, subscription, redemption, c.currentCloseTime)
}

func (c *vvChecker) agreesWithinOneUnit(lhs, rhs state.XRPLNumber, asset vvAsset, scale int) bool {
	if asset.integral() {
		return lhs.Cmp(rhs) == 0
	}
	diff := lhs.Sub(rhs)
	if diff.Signum() < 0 {
		diff = diff.Negate()
	}
	tolerance := state.NewXRPLNumberScaled(1, scale, c.numberScale, state.RoundToNearest)
	return diff.Cmp(tolerance) <= 0
}

func (c *vvChecker) lessOrEqualPlusOneUnit(lhs, rhs state.XRPLNumber, asset vvAsset, scale int) bool {
	if asset.integral() {
		return lhs.Cmp(rhs) <= 0
	}
	tolerance := state.NewXRPLNumberScaled(1, scale, c.numberScale, state.RoundToNearest)
	return lhs.Cmp(rhs.Add(tolerance)) <= 0
}

// finalize is the finalize phase; it returns "" when every invariant holds, or
// the first violation message otherwise. Every rippled failure path funnels
// through `return !enforce`, so reporting the first failure is equivalent to
// rippled's accumulate-then-fail for the transaction result.
func (c *vvChecker) finalize() string {
	if len(c.afterVault) == 0 && len(c.beforeVault) == 0 {
		if hasPrivilege(c.txType, mustModifyVault) {
			return "vault operation succeeded without modifying a vault"
		}
		return "" // not a vault operation
	} else if !(hasPrivilege(c.txType, mustModifyVault) || hasPrivilege(c.txType, mayModifyVault)) {
		return "vault updated by a wrong transaction type"
	}

	if len(c.beforeVault) > 1 || len(c.afterVault) > 1 {
		return "vault operation updated more than a single vault"
	}

	// ttVAULT_DELETE is the only vault-modifying transaction without an "after"
	// vault, so it is handled first.
	if len(c.afterVault) == 0 {
		return c.finalizeDelete()
	} else if c.txType == protocol.TxTypeVaultDelete {
		return "vault deletion succeeded without deleting a vault"
	}

	return c.finalizeUpdate()
}

func (c *vvChecker) finalizeDelete() string {
	beforeVault := c.beforeVault[0]

	deleted, ok := c.findShares(c.beforeShares, beforeVault.shareMPTID)
	if !ok {
		return "deleted vault must also delete shares"
	}
	if deleted.sharesTotal != 0 {
		return "deleted vault must have no shares outstanding"
	}
	if !beforeVault.assetsTotal.IsZero() {
		return "deleted vault must have no assets outstanding"
	}
	if !beforeVault.assetsAvailable.IsZero() {
		return "deleted vault must have no assets available"
	}
	return ""
}

func (c *vvChecker) finalizeUpdate() string {
	afterVault := c.afterVault[0]

	updatedShares, hasUpdated := c.findShares(c.afterShares, afterVault.shareMPTID)
	if !hasUpdated {
		if data, err := c.view.Read(keylet.MPTIssuance(afterVault.shareMPTID)); err == nil && data != nil {
			if m, derr := decodeEntry(data); derr == nil {
				updatedShares, hasUpdated = vvMakeShares(m), true
			}
		}
	}

	// Before LendingProtocolV1_1, these three fields are enforced here. The
	// amendment moves all Vault structural immutability into
	// NoModifiedUnmodifiableFields so it is checked uniformly with Loan and
	// LoanBroker entries.
	if len(c.beforeVault) != 0 && (c.rules == nil || !c.rules.Enabled(amendment.FeatureLendingProtocolV1_1)) {
		bv := c.beforeVault[0]
		if !afterVault.asset.equal(bv.asset) || afterVault.pseudoID != bv.pseudoID ||
			afterVault.shareMPTID != bv.shareMPTID {
			return "violation of vault immutable data"
		}
	}

	if !hasUpdated {
		return "updated vault must have shares"
	}

	if updatedShares.sharesTotal == 0 {
		if !afterVault.assetsTotal.IsZero() {
			return "updated zero sized vault must have no assets outstanding"
		}
		if !afterVault.assetsAvailable.IsZero() {
			return "updated zero sized vault must have no assets available"
		}
		if afterVault.leVersion == vault.VaultVersionFixedPrecision && !afterVault.assetsDeployed.IsZero() {
			return "updated zero sized vault must have no AssetsDeployed"
		}
	} else if updatedShares.sharesTotal > updatedShares.sharesMax {
		return "updated shares must not exceed maximum"
	}

	if afterVault.assetsAvailable.Signum() < 0 {
		return "assets available must be positive"
	}
	if afterVault.assetsAvailable.Cmp(afterVault.assetsTotal) > 0 {
		return "assets available must not be greater than assets outstanding"
	}
	if afterVault.leVersion != vault.VaultVersionFixedPrecision {
		gapExceeded := afterVault.lossUnrealized.Cmp(afterVault.assetsTotal.Sub(afterVault.assetsAvailable)) > 0
		if c.rules != nil && c.fixCleanup3_4_0Enabled() {
			scale := afterVault.asset.scaleOf(afterVault.assetsTotal)
			gapExceeded = !c.lessOrEqualPlusOneUnit(
				afterVault.lossUnrealized,
				afterVault.assetsTotal.Sub(afterVault.assetsAvailable),
				afterVault.asset,
				scale,
			)
		}
		if gapExceeded {
			return "loss unrealized must not exceed the difference between assets outstanding and available"
		}
	}
	if c.rules != nil && c.fixCleanup3_4_0Enabled() && afterVault.lossUnrealized.Signum() < 0 {
		return "loss unrealized must not be negative"
	}
	if afterVault.assetsTotal.Signum() < 0 {
		return "assets outstanding must be positive"
	}
	if afterVault.assetsMaximum.Signum() < 0 {
		return "assets maximum must be positive"
	}
	if afterVault.leVersion == vault.VaultVersionFixedPrecision {
		if afterVault.assetsDeployed.Signum() < 0 || afterVault.yieldUnrealized.Signum() < 0 {
			return "fixed-precision vault balance must be non-negative"
		}
		if !fixedPrecisionAmountRepresentable(afterVault.asset, afterVault.assetsDeployed) {
			return "fixed-precision vault AssetsDeployed must be exactly representable at the vault asset's precision"
		}
		if afterVault.lossUnrealized.Cmp(afterVault.assetsDeployed) > 0 {
			return "fixed-precision vault loss must not exceed assets deployed"
		}
		derivedTotal := afterVault.assetsAvailable.AddRounded(afterVault.assetsDeployed, state.RoundDownward)
		derivedTotal = derivedTotal.RoundToAssetScale(
			afterVault.asset.integral(),
			derivedTotal.AssetExponent(afterVault.asset.integral(), state.RoundDownward),
			state.RoundDownward,
		)
		if derivedTotal.Cmp(afterVault.assetsTotal) != 0 {
			return "fixed-precision vault assets total must equal available plus deployed"
		}
	}

	if len(c.beforeVault) == 0 && c.txType != protocol.TxTypeVaultCreate {
		return "vault created by a wrong transaction type"
	}

	if len(c.beforeVault) != 0 &&
		afterVault.lossUnrealized.Cmp(c.beforeVault[0].lossUnrealized) != 0 &&
		c.txType != protocol.TxTypeLoanManage && c.txType != protocol.TxTypeLoanPay {
		return "vault transaction must not change loss unrealized"
	}
	if afterVault.leVersion == vault.VaultVersionFixedPrecision && len(c.beforeVault) != 0 {
		beforeVault := c.beforeVault[0]
		fixedBalanceWriter := c.txType == protocol.TxTypeLoanSet ||
			c.txType == protocol.TxTypeLoanPay || c.txType == protocol.TxTypeLoanManage
		if afterVault.assetsDeployed.Cmp(beforeVault.assetsDeployed) != 0 &&
			!fixedBalanceWriter {
			return "vault transaction must not change AssetsDeployed"
		}
		if afterVault.yieldUnrealized.Cmp(beforeVault.yieldUnrealized) != 0 &&
			!fixedBalanceWriter {
			return "vault transaction must not change yield unrealized"
		}
	}

	var beforeShares *vvShares
	if len(c.beforeVault) != 0 {
		if s, ok := c.findShares(c.beforeShares, c.beforeVault[0].shareMPTID); ok {
			beforeShares = &s
		}
	}

	if beforeShares == nil &&
		(c.txType == protocol.TxTypeVaultDeposit || c.txType == protocol.TxTypeVaultWithdraw || c.txType == protocol.TxTypeVaultClawback) {
		return "vault operation succeeded without updating shares"
	}

	switch c.txType {
	case protocol.TxTypeVaultCreate:
		return c.finalizeCreate(afterVault, updatedShares)
	case protocol.TxTypeVaultSet:
		return c.finalizeSet(afterVault, updatedShares, beforeShares)
	case protocol.TxTypeVaultDeposit:
		return c.finalizeDeposit(afterVault, updatedShares)
	case protocol.TxTypeVaultWithdraw:
		return c.finalizeWithdraw(afterVault)
	case protocol.TxTypeVaultClawback:
		return c.finalizeClawback(afterVault, beforeShares)
	case protocol.TxTypeLoanSet:
		if c.vaultPhase(afterVault) != vault.VaultPhaseNoPhase && c.vaultPhase(afterVault) != vault.VaultPhaseInvestment {
			return "loan origination only allowed in Investment phase"
		}
		return ""
	case protocol.TxTypeLoanManage, protocol.TxTypeLoanPay:
		return ""
	default:
		return ""
	}
}

func (c *vvChecker) finalizeCreate(afterVault vvVault, updatedShares vvShares) string {
	if len(c.beforeVault) != 0 {
		return "create operation must not have updated a vault"
	}
	if !afterVault.assetsAvailable.IsZero() || !afterVault.assetsTotal.IsZero() ||
		!afterVault.lossUnrealized.IsZero() || updatedShares.sharesTotal != 0 ||
		(afterVault.leVersion == vault.VaultVersionFixedPrecision &&
			(!afterVault.assetsDeployed.IsZero() || !afterVault.yieldUnrealized.IsZero())) {
		return "created vault must be empty"
	}
	sharesIssuer := vvMPTIDIssuer(updatedShares.shareMPTID)
	if afterVault.pseudoID != sharesIssuer {
		return "shares issuer and vault pseudo-account must be the same"
	}
	data, err := c.view.Read(keylet.Account(sharesIssuer))
	if err != nil || data == nil {
		return "shares issuer must exist"
	}
	ar, perr := state.ParseAccountRoot(data)
	if perr != nil || ar == nil {
		return "shares issuer must exist"
	}
	if !ar.IsPseudoAccount() {
		return "shares issuer must be a pseudo-account"
	}
	if !ar.HasVaultID() || ar.VaultID != afterVault.key {
		return "shares issuer pseudo-account must point back to the vault"
	}
	if afterVault.hasVaultKind && afterVault.vaultKind == vault.VaultKindClosedEnded {
		if !afterVault.hasSubscriptionDate || !afterVault.hasRedemptionDate {
			return "closed-ended vault must have SubscriptionDate and RedemptionDate"
		}
		if !vault.IsValidClosedEndedGap(afterVault.subscriptionDate, afterVault.redemptionDate) {
			return "closed-ended vault RedemptionDate - SubscriptionDate must be within [MIN_INVESTMENT_PERIOD, MAX_INVESTMENT_PERIOD)"
		}
	}
	return ""
}

func fixedPrecisionAmountRepresentable(asset vvAsset, value state.XRPLNumber) (representable bool) {
	defer func() {
		if recover() != nil {
			representable = false
		}
	}()
	if asset.isXRP && !vault.IsRepresentable(txcore.Asset{Currency: "XRP"}, value) {
		return false
	}
	return value.RoundToAsset(asset.integral()).Cmp(value) == 0
}

func (c *vvChecker) finalizeSet(afterVault vvVault, updatedShares vvShares, beforeShares *vvShares) string {
	beforeVault := c.beforeVault[0]
	vaultAsset := afterVault.asset

	if _, moved := c.deltaAssets(vaultAsset, afterVault.pseudoID); moved {
		return "set must not change vault balance"
	}
	if beforeVault.assetsTotal.Cmp(afterVault.assetsTotal) != 0 {
		return "set must not change assets outstanding"
	}
	if afterVault.assetsMaximum.Signum() > 0 && afterVault.assetsTotal.Cmp(afterVault.assetsMaximum) > 0 {
		fix340 := c.rules != nil && c.fixCleanup3_4_0Enabled()
		if !fix340 || c.txHasField("AssetsMaximum") ||
			beforeVault.assetsMaximum.Cmp(afterVault.assetsMaximum) != 0 {
			return "set assets outstanding must not exceed assets maximum"
		}
	}
	if beforeVault.assetsAvailable.Cmp(afterVault.assetsAvailable) != 0 {
		return "set must not change assets available"
	}
	if beforeShares != nil && beforeShares.sharesTotal != updatedShares.sharesTotal {
		return "set must not change shares outstanding"
	}
	return ""
}

func (c *vvChecker) finalizeDeposit(afterVault vvVault, updatedShares vvShares) string {
	beforeVault := c.beforeVault[0]
	vaultAsset := afterVault.asset
	phase := c.vaultPhase(afterVault)
	if phase != vault.VaultPhaseNoPhase && phase != vault.VaultPhaseSubscription {
		return "deposit only allowed in Subscription or NoPhase"
	}

	if msg := c.reconcileDepositAssets(beforeVault, afterVault, vaultAsset); msg != "" {
		return msg
	}

	if afterVault.assetsMaximum.Signum() > 0 && afterVault.assetsTotal.Cmp(afterVault.assetsMaximum) > 0 {
		return "deposit assets outstanding must not exceed assets maximum"
	}

	maybeAccDeltaShares, sok := c.deltaShares(afterVault, c.txAccountID)
	if !sok {
		return "deposit must change depositor shares"
	}
	if maybeAccDeltaShares.delta.Signum() <= 0 {
		return "deposit must increase depositor shares"
	}

	maybeVaultDeltaShares, vok := c.deltaShares(afterVault, afterVault.pseudoID)
	if !vok || maybeVaultDeltaShares.delta.IsZero() {
		return "deposit must change vault shares"
	}
	if maybeVaultDeltaShares.delta.Negate().Cmp(maybeAccDeltaShares.delta) != 0 {
		return "deposit must change depositor and vault shares by equal amount"
	}
	return ""
}

func (c *vvChecker) reconcileDepositAssets(beforeVault, afterVault vvVault, vaultAsset vvAsset) string {
	maybeVaultDeltaAssets, ok := c.deltaAssets(vaultAsset, afterVault.pseudoID)
	if !ok {
		return "deposit must change vault balance"
	}

	totalDelta := vaultAsset.makeDelta(beforeVault.assetsTotal, afterVault.assetsTotal)
	availableDelta := vaultAsset.makeDelta(beforeVault.assetsAvailable, afterVault.assetsAvailable)
	minScale := c.vaultMinScale(vaultAsset, afterVault, maybeVaultDeltaAssets, totalDelta, availableDelta)

	vaultDeltaAssets := vaultAsset.round(maybeVaultDeltaAssets.delta, minScale)
	txAmt, _ := c.flatAmount("Amount")
	txAmount := vaultAsset.round(vvNumFromAmount(txAmt, c.numberScale), minScale)

	if vaultDeltaAssets.Cmp(txAmount) > 0 {
		return "deposit must not change vault balance by more than deposited amount"
	}
	if vaultDeltaAssets.Signum() <= 0 {
		return "deposit must increase vault balance"
	}

	issuerDeposit := !vaultAsset.isXRP && c.txAccountID == vaultAsset.issuerID()
	if !issuerDeposit {
		maybeAccDeltaAssets, aok := c.deltaAssetsTxAccount(vaultAsset)
		if !aok {
			return "deposit must change depositor balance"
		}
		localMinScale := max(minScale, vvCoarsestScale(maybeAccDeltaAssets))
		accountDeltaAssets := vaultAsset.round(maybeAccDeltaAssets.delta, localMinScale)
		localVaultDeltaAssets := vaultAsset.round(vaultDeltaAssets, localMinScale)
		if accountDeltaAssets.Signum() >= 0 {
			return "deposit must decrease depositor balance"
		}
		addsUp := localVaultDeltaAssets.Negate().Cmp(accountDeltaAssets) == 0
		if c.rules != nil && c.fixCleanup3_4_0Enabled() {
			addsUp = c.agreesWithinOneUnit(
				localVaultDeltaAssets.Negate(), accountDeltaAssets, vaultAsset, localMinScale)
		}
		if !addsUp {
			return "deposit must change vault and depositor balance by equal amount"
		}
	}

	assetTotalDelta := vaultAsset.round(afterVault.assetsTotal.Sub(beforeVault.assetsTotal), minScale)
	addsUp := assetTotalDelta.Cmp(vaultDeltaAssets) == 0
	if c.rules != nil && c.fixCleanup3_4_0Enabled() {
		addsUp = c.agreesWithinOneUnit(assetTotalDelta, vaultDeltaAssets, vaultAsset, minScale)
	}
	if !addsUp {
		return "deposit and assets outstanding must add up"
	}
	assetAvailableDelta := vaultAsset.round(afterVault.assetsAvailable.Sub(beforeVault.assetsAvailable), minScale)
	addsUp = assetAvailableDelta.Cmp(vaultDeltaAssets) == 0
	if c.rules != nil && c.fixCleanup3_4_0Enabled() {
		addsUp = c.agreesWithinOneUnit(assetAvailableDelta, vaultDeltaAssets, vaultAsset, minScale)
	}
	if !addsUp {
		return "deposit and assets available must add up"
	}
	return ""
}

func (c *vvChecker) finalizeWithdraw(afterVault vvVault) string {
	beforeVault := c.beforeVault[0]
	vaultAsset := afterVault.asset

	if msg := c.reconcileWithdrawAssets(beforeVault, afterVault, vaultAsset); msg != "" {
		return msg
	}

	accountDeltaShares, sok := c.deltaShares(afterVault, c.txAccountID)
	if !sok {
		return "withdrawal must change depositor shares"
	}
	if accountDeltaShares.delta.Signum() >= 0 {
		return "withdrawal must decrease depositor shares"
	}

	vaultDeltaShares, vok := c.deltaShares(afterVault, afterVault.pseudoID)
	if !vok || vaultDeltaShares.delta.IsZero() {
		return "withdrawal must change vault shares"
	}
	if vaultDeltaShares.delta.Negate().Cmp(accountDeltaShares.delta) != 0 {
		return "withdrawal must change depositor and vault shares by equal amount"
	}
	return ""
}

// transferRate returns the transfer rate the vault asset's issuer charges.
func (c *vvChecker) transferRate(a vvAsset) uint32 {
	if a.isXRP {
		return txcore.TransferRateParity
	}
	if a.isMPT {
		return mptutil.TransferRate(mptInvariantView{ReadView: c.view, rules: c.rules}, a.mptID)
	}
	issuer, err := txcore.ReadAccountRoot(c.view, a.issuer)
	if err != nil || issuer == nil || issuer.TransferRate == 0 {
		return txcore.TransferRateParity
	}
	return issuer.TransferRate
}

func (c *vvChecker) reconcileWithdrawAssets(beforeVault, afterVault vvVault, vaultAsset vvAsset) string {
	maybeVaultDeltaAssets, ok := c.deltaAssets(vaultAsset, afterVault.pseudoID)
	zeroDeltaIsLegitimate := c.rules != nil && c.fixCleanup3_4_0Enabled() &&
		!ok && beforeVault.assetsTotal.Cmp(beforeVault.lossUnrealized) == 0
	if !ok && !zeroDeltaIsLegitimate {
		return "withdrawal must change vault balance"
	}

	zeroDelta := vvDelta{delta: vvZero(c.numberScale), scale: 0}
	if !ok {
		maybeVaultDeltaAssets = zeroDelta
	}
	totalDelta := vaultAsset.makeDelta(beforeVault.assetsTotal, afterVault.assetsTotal)
	availableDelta := vaultAsset.makeDelta(beforeVault.assetsAvailable, afterVault.assetsAvailable)
	minScale := c.vaultMinScale(vaultAsset, afterVault, maybeVaultDeltaAssets, totalDelta, availableDelta)

	vaultPseudoDeltaAssets := vaultAsset.round(maybeVaultDeltaAssets.delta, minScale)
	if !zeroDeltaIsLegitimate && vaultPseudoDeltaAssets.Signum() >= 0 {
		return "withdrawal must decrease vault balance"
	}

	phase := c.vaultPhase(afterVault)
	if phase == vault.VaultPhaseInvestment {
		return "withdrawal not allowed during Investment phase"
	}

	dest := c.txAccountID
	destOverride, hasDest := c.flatAccountID("Destination")
	if hasDest {
		dest = destOverride
	}
	issuerWithdrawal := !vaultAsset.isXRP && dest == vaultAsset.issuerID()

	if !issuerWithdrawal {
		destinationID := c.txAccountID
		if hasDest {
			destinationID = destOverride
		}
		distinctDestination := hasDest && destOverride != c.txAccountID
		_, senderOK := c.deltaAssetsForParty(vaultAsset, c.txAccountID)
		if distinctDestination && senderOK {
			return "withdrawal must change one destination balance"
		}
		destinationDelta, destinationOK := c.deltaAssetsForParty(vaultAsset, destinationID)
		if !destinationOK {
			if !zeroDeltaIsLegitimate {
				return "withdrawal must change one destination balance"
			}
		} else {
			localMinScale := max(minScale, vvCoarsestScale(destinationDelta))
			roundedDestinationDelta := vaultAsset.round(destinationDelta.delta, localMinScale)
			tolerateZeroDelta := c.rules != nil && c.rules.FixCleanup3_2_0Enabled() && !vaultAsset.integral()
			invalidDestinationDelta := roundedDestinationDelta.Signum() <= 0
			if tolerateZeroDelta {
				invalidDestinationDelta = roundedDestinationDelta.Signum() < 0
			}
			if invalidDestinationDelta {
				return "withdrawal must increase destination balance"
			}
			localPseudoDeltaAssets := vaultAsset.round(vaultPseudoDeltaAssets, localMinScale)
			expectedDestinationDelta := localPseudoDeltaAssets.Negate()
			rate := c.transferRate(vaultAsset)
			feeAdjusted := c.rules != nil && c.rules.Enabled(amendment.FeatureFixCleanup3_5_0) &&
				distinctDestination && !vaultAsset.isXRP && c.txAccountID != vaultAsset.issuerID() &&
				rate != txcore.TransferRateParity
			if feeAdjusted {
				expectedDestinationDelta = vault.SubtractTransferFee(
					expectedDestinationDelta, vaultAsset.integral(), rate, c.numberContext)
			}
			destroyedAssets := maybeVaultDeltaAssets.delta.Negate().Sub(destinationDelta.delta)
			destroyedIsSubULP := !feeAdjusted && tolerateZeroDelta &&
				vaultAsset.roundMode(destroyedAssets, destinationDelta.scale, state.RoundDownward).IsZero()
			addsUp := expectedDestinationDelta.Cmp(roundedDestinationDelta) == 0
			if c.rules != nil && c.fixCleanup3_4_0Enabled() {
				addsUp = c.agreesWithinOneUnit(expectedDestinationDelta, roundedDestinationDelta, vaultAsset, localMinScale)
			}
			if !destroyedIsSubULP && !addsUp {
				return "withdrawal must change vault and destination balance by equal amount"
			}
		}
	}

	assetTotalDelta := vaultAsset.round(afterVault.assetsTotal.Sub(beforeVault.assetsTotal), minScale)
	addsUp := assetTotalDelta.Cmp(vaultPseudoDeltaAssets) == 0
	if c.rules != nil && c.fixCleanup3_4_0Enabled() {
		addsUp = c.agreesWithinOneUnit(assetTotalDelta, vaultPseudoDeltaAssets, vaultAsset, minScale)
	}
	if !addsUp {
		return "withdrawal and assets outstanding must add up"
	}
	assetAvailableDelta := vaultAsset.round(afterVault.assetsAvailable.Sub(beforeVault.assetsAvailable), minScale)
	addsUp = assetAvailableDelta.Cmp(vaultPseudoDeltaAssets) == 0
	if c.rules != nil && c.fixCleanup3_4_0Enabled() {
		addsUp = c.agreesWithinOneUnit(assetAvailableDelta, vaultPseudoDeltaAssets, vaultAsset, minScale)
	}
	if !addsUp {
		return "withdrawal and assets available must add up"
	}
	return ""
}

func (c *vvChecker) finalizeClawback(afterVault vvVault, beforeShares *vvShares) string {
	beforeVault := c.beforeVault[0]
	vaultAsset := afterVault.asset

	if vaultAsset.isXRP || vaultAsset.issuerID() != c.txAccountID {
		// The owner may force-burn shares of an empty vault with shares still out.
		if !(beforeShares != nil && beforeShares.sharesTotal > 0 &&
			beforeVault.holdsNoAssets() && beforeVault.owner == c.txAccountID) {
			return "clawback may only be performed by the asset issuer, or by the vault owner of an empty vault"
		}
	}

	if msg := c.reconcileClawbackAssets(beforeVault, afterVault, vaultAsset); msg != "" {
		return msg
	}

	holderID, _ := c.flatAccountID("Holder")
	maybeAccountDeltaShares, hok := c.deltaShares(afterVault, holderID)
	if !hok {
		return "clawback must change holder shares"
	}
	if maybeAccountDeltaShares.delta.Signum() >= 0 {
		return "clawback must decrease holder shares"
	}

	vaultDeltaShares, vok := c.deltaShares(afterVault, afterVault.pseudoID)
	if !vok || vaultDeltaShares.delta.IsZero() {
		return "clawback must change vault shares"
	}
	if vaultDeltaShares.delta.Negate().Cmp(maybeAccountDeltaShares.delta) != 0 {
		return "clawback must change holder and vault shares by equal amount"
	}
	return ""
}

func (c *vvChecker) reconcileClawbackAssets(beforeVault, afterVault vvVault, vaultAsset vvAsset) string {
	maybeVaultDeltaAssets, ok := c.deltaAssets(vaultAsset, afterVault.pseudoID)
	if ok {
		totalDelta := vaultAsset.makeDelta(beforeVault.assetsTotal, afterVault.assetsTotal)
		availableDelta := vaultAsset.makeDelta(beforeVault.assetsAvailable, afterVault.assetsAvailable)
		minScale := c.vaultMinScale(vaultAsset, afterVault, maybeVaultDeltaAssets, totalDelta, availableDelta)
		vaultDeltaAssets := vaultAsset.round(maybeVaultDeltaAssets.delta, minScale)
		if vaultDeltaAssets.Signum() >= 0 {
			return "clawback must decrease vault balance"
		}
		assetsTotalDelta := vaultAsset.round(afterVault.assetsTotal.Sub(beforeVault.assetsTotal), minScale)
		addsUp := assetsTotalDelta.Cmp(vaultDeltaAssets) == 0
		if c.rules != nil && c.fixCleanup3_4_0Enabled() {
			addsUp = c.agreesWithinOneUnit(assetsTotalDelta, vaultDeltaAssets, vaultAsset, minScale)
		}
		if !addsUp {
			return "clawback and assets outstanding must add up"
		}
		assetAvailableDelta := vaultAsset.round(afterVault.assetsAvailable.Sub(beforeVault.assetsAvailable), minScale)
		addsUp = assetAvailableDelta.Cmp(vaultDeltaAssets) == 0
		if c.rules != nil && c.fixCleanup3_4_0Enabled() {
			addsUp = c.agreesWithinOneUnit(assetAvailableDelta, vaultDeltaAssets, vaultAsset, minScale)
		}
		if !addsUp {
			return "clawback and assets available must add up"
		}
	} else if !beforeVault.holdsNoAssets() {
		return "clawback must change vault balance"
	}
	return ""
}

func (c *vvChecker) findShares(list []vvShares, shareMPTID [24]byte) (vvShares, bool) {
	for _, s := range list {
		if s.shareMPTID == shareMPTID {
			return s, true
		}
	}
	return vvShares{}, false
}

// --- decode + numeric helpers ---

func vvZero(scale state.MantissaScale) state.XRPLNumber {
	return state.NewXRPLNumberScaled(0, 0, scale, state.RoundToNearest)
}

func vvNumFromI64(v int64, scale state.MantissaScale) state.XRPLNumber {
	return state.NewXRPLNumberScaled(v, 0, scale, state.RoundToNearest)
}

func vvNumFromU64(v uint64, scale state.MantissaScale) state.XRPLNumber {
	return vvNumFromI64(int64(v), scale)
}

func vvNumFromAmount(a state.Amount, scale state.MantissaScale) state.XRPLNumber {
	if a.IsNative() {
		return vvNumFromI64(a.Drops(), scale)
	}
	if a.IsMPT() {
		n, _ := strconv.ParseInt(a.Value(), 10, 64)
		return vvNumFromI64(n, scale)
	}
	return state.NewXRPLNumberScaled(a.Mantissa(), a.Exponent(), scale, state.RoundToNearest)
}

// vvCoarsestScale returns the largest scale among the deltas, or 0 when none.
func vvCoarsestScale(ds ...vvDelta) int {
	if len(ds) == 0 {
		return 0
	}
	m := ds[0].scale
	for _, d := range ds[1:] {
		if d.scale > m {
			m = d.scale
		}
	}
	return m
}

func vvMPTIDIssuer(id [24]byte) [20]byte {
	var issuer [20]byte
	copy(issuer[:], id[4:])
	return issuer
}

func vvMakeVault(decoded decodedLendingEntry, key [32]byte, scale state.MantissaScale) (vvVault, bool) {
	v := vvVault{key: key}
	model, ok := decoded.model.(*entry.Vault)
	if !ok {
		return v, false
	}
	issue, err := model.GetAsset()
	if err != nil {
		return v, false
	}
	if v.asset, ok = vvAssetFromIssue(issue, scale); !ok {
		return v, false
	}
	v.pseudoID, err = model.GetAccount()
	if err != nil {
		return v, false
	}
	if model.HasOwner() {
		v.owner, err = model.GetOwner()
		if err != nil {
			return v, false
		}
	}
	v.shareMPTID, err = model.GetShareMPTID()
	if err != nil {
		return v, false
	}
	v.assetsTotal = vvNumberValue(model.HasAssetsTotal, model.GetAssetsTotal, scale)
	v.assetsAvailable = vvNumberValue(model.HasAssetsAvailable, model.GetAssetsAvailable, scale)
	v.assetsMaximum = vvNumberValue(model.HasAssetsMaximum, model.GetAssetsMaximum, scale)
	v.lossUnrealized = vvNumberValue(model.HasLossUnrealized, model.GetLossUnrealized, scale)
	v.assetsDeployed = vvNumberValue(model.HasAssetsDeployed, model.GetAssetsDeployed, scale)
	v.yieldUnrealized = vvNumberValue(model.HasYieldUnrealized, model.GetYieldUnrealized, scale)
	if model.HasLEVersion() {
		value, err := model.GetLEVersion()
		if err != nil {
			return v, false
		}
		v.leVersion = value
	}
	if model.HasScale() {
		value, err := model.GetScale()
		if err != nil {
			return v, false
		}
		v.scale = value
	}
	if model.HasVaultKind() {
		kind, err := model.GetVaultKind()
		if err != nil {
			return v, false
		}
		v.vaultKind = kind
		v.hasVaultKind = true
	}
	if model.HasSubscriptionDate() {
		value, err := model.GetSubscriptionDate()
		if err != nil {
			return v, false
		}
		v.subscriptionDate = value
		v.hasSubscriptionDate = true
	}
	if model.HasRedemptionDate() {
		value, err := model.GetRedemptionDate()
		if err != nil {
			return v, false
		}
		v.redemptionDate = value
		v.hasRedemptionDate = true
	}
	return v, true
}

func vvMakeShares(decoded decodedLendingEntry) vvShares {
	model, ok := decoded.model.(*entry.MPTokenIssuance)
	if !ok {
		return vvShares{}
	}
	issuer, err := model.GetIssuer()
	if err != nil {
		return vvShares{}
	}
	sequence, err := model.GetSequence()
	if err != nil {
		return vvShares{}
	}
	s := vvShares{shareMPTID: keylet.MakeMPTID(sequence, issuer), sharesMax: vvMaxMPTokenAmount}
	if model.HasOutstandingAmount() {
		s.sharesTotal, _ = model.GetOutstandingAmount()
	}
	if model.HasMaximumAmount() {
		s.sharesMax, _ = model.GetMaximumAmount()
	}
	return s
}

func vvBalanceAmount(decoded decodedLendingEntry) state.Amount {
	model, ok := decoded.model.(*entry.RippleState)
	if !ok || !model.HasBalance() {
		return state.Amount{}
	}
	value, err := model.GetBalance()
	if err != nil {
		return state.Amount{}
	}
	amount, err := state.AmountFromLedgerValue(value)
	if err != nil {
		return state.Amount{}
	}
	return amount
}

// vvU64 reads a typed UInt64 field, 0 when absent.
func vvU64(decoded decodedLendingEntry, key string) uint64 {
	switch model := decoded.model.(type) {
	case *entry.MPTokenIssuance:
		if key == "OutstandingAmount" && model.HasOutstandingAmount() {
			value, _ := model.GetOutstandingAmount()
			return value
		}
	case *entry.MPToken:
		if key == "MPTAmount" && model.HasMPTAmount() {
			value, _ := model.GetMPTAmount()
			return value
		}
	}
	return 0
}

// vvI64 reads a native XRP drops field, 0 when absent.
func vvI64(decoded decodedLendingEntry, key string) int64 {
	if key != "Balance" {
		return 0
	}
	model, ok := decoded.model.(*entry.AccountRoot)
	if !ok || !model.HasBalance() {
		return 0
	}
	value, err := model.GetBalance()
	if err != nil {
		return 0
	}
	amount, err := state.AmountFromLedgerValue(value)
	if err != nil || !amount.IsNative() {
		return 0
	}
	return amount.Drops()
}

func vvNumberValue(has func() bool, get func() (entry.NumberValue, error), scale state.MantissaScale) state.XRPLNumber {
	if !has() {
		return vvZero(scale)
	}
	value, err := get()
	if err != nil {
		return vvZero(scale)
	}
	return vvParseNumber(value, scale)
}

func vvParseNumber(s string, scale state.MantissaScale) state.XRPLNumber {
	if s == "" || s == "0" {
		return vvZero(scale)
	}
	number, err := state.ParseXRPLNumber(s, scale, state.RoundToNearest)
	if err != nil {
		return vvZero(scale)
	}
	return number
}
