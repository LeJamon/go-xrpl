package mptutil

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

// LPTokenFreezeStatus reports the outcome of probing whether a token issuer is
// an AMM pseudo-account and, if so, whether either underlying pool asset is
// frozen for the holder.
type LPTokenFreezeStatus int

const (
	LPTokenIssuerNotAMM LPTokenFreezeStatus = iota
	LPTokenNotFrozen
	LPTokenFrozen
	LPTokenAMMUnresolvable
)

// LPTokenFrozenForIssuer determines whether an AMM-issued LP token is frozen
// for accountID because either pool asset is frozen. Callers gate this helper on
// the fixFrozenLPTokenTransfer amendment.
func LPTokenFrozenForIssuer(view state.ReadOnlyLedgerView, accountID, issuerID [20]byte) LPTokenFreezeStatus {
	issuer, err := tx.ReadAccountRoot(view, issuerID)
	if err != nil {
		return LPTokenIssuerNotAMM
	}
	return LPTokenFrozenOf(view, accountID, issuer)
}

// LPTokenFrozenOf is LPTokenFrozenForIssuer for a caller that already read the
// token issuer's AccountRoot from view (nil when it does not exist).
func LPTokenFrozenOf(view state.ReadOnlyLedgerView, accountID [20]byte, issuer *state.AccountRoot) LPTokenFreezeStatus {
	if issuer == nil || !issuer.HasAMMID() {
		return LPTokenIssuerNotAMM
	}
	ammData, err := view.Read(keylet.AMMByID(issuer.AMMID))
	if err != nil || ammData == nil {
		return LPTokenAMMUnresolvable
	}
	var amm entry.AMM
	if err := amm.Decode(ammData); err != nil {
		return LPTokenAMMUnresolvable
	}
	asset, asset2, ok := ammPoolAssets(&amm)
	if !ok {
		return LPTokenAMMUnresolvable
	}
	if IsAssetFrozen(view, asset, accountID) || IsAssetFrozen(view, asset2, accountID) {
		return LPTokenFrozen
	}
	return LPTokenNotFrozen
}

// CheckLPTokenAuthorization checks both assets only when the issue is the pool's LP token.
func CheckLPTokenAuthorization(view state.ReadOnlyLedgerView, holder, issuerID [20]byte, currency string, parentCloseTime uint32) ter.Result {
	issuer, err := state.ReadAccountRoot(view, issuerID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if issuer == nil || !issuer.HasAMMID() {
		return ter.TesSUCCESS
	}
	raw, err := view.Read(keylet.AMMByID(issuer.AMMID))
	var amm entry.AMM
	if err != nil || amm.Decode(raw) != nil {
		return ter.TecINTERNAL
	}
	balance, err := amm.GetLPTokenBalance()
	if err != nil {
		return ter.TecINTERNAL
	}
	if balance.Currency != currency || balance.Issuer != issuer.Account {
		return ter.TesSUCCESS
	}
	first, second, ok := ammPoolAssets(&amm)
	if !ok {
		return ter.TecINTERNAL
	}
	for _, asset := range [...]tx.Asset{first, second} {
		if !asset.IsNative() && !asset.IsMPT() {
			id, err := state.DecodeAccountID(asset.Issuer)
			if err != nil {
				return ter.TecINTERNAL
			}
			exists, err := view.Exists(keylet.Account(id))
			if err != nil {
				return ter.TefINTERNAL
			}
			if !exists {
				return ter.TecNO_ISSUER
			}
		}
		if result := RequireAssetAuthAt(view, asset, holder, WeakAuth, parentCloseTime); result != ter.TesSUCCESS {
			return result
		}
	}
	return ter.TesSUCCESS
}

func ammPoolAssets(amm *entry.AMM) (tx.Asset, tx.Asset, bool) {
	assetValue, err := amm.GetAsset()
	if err != nil {
		return tx.Asset{}, tx.Asset{}, false
	}
	asset2Value, err := amm.GetAsset2()
	if err != nil {
		return tx.Asset{}, tx.Asset{}, false
	}
	asset, ok1 := issueFromField(assetValue)
	asset2, ok2 := issueFromField(asset2Value)
	if !ok1 || !ok2 {
		return tx.Asset{}, tx.Asset{}, false
	}
	return asset, asset2, true
}

func issueFromField(field entry.IssueValue) (tx.Asset, bool) {
	if field.MPTIssuanceID != "" {
		return tx.Asset{MPTIssuanceID: field.MPTIssuanceID}, true
	}
	if field.Currency == "" {
		return tx.Asset{}, false
	}
	return tx.Asset{Currency: field.Currency, Issuer: field.Issuer}, true
}

// AccountFunds returns the amount of funds an account has available.
// If fhZeroIfFrozen is true, returns zero if the asset is frozen.
// For XRP, returns balance minus reserve (xrpLiquid). reserveBase and
// reserveIncrement are required for XRP reserve calculation.
// Reference: rippled ledger/View.h accountFunds()
func AccountFunds(view tx.ReadOnlyLedgerView, accountID [20]byte, amount tx.Amount, fhZeroIfFrozen bool, fees drops.Fees) tx.Amount {
	if amount.IsNative() {
		return tx.XRPLiquid(view, accountID, 0, fees)
	}
	return issuedFunds(view, accountID, amount, fhZeroIfFrozen, true)
}

// AccountFundsSigned is AccountFunds for an issued amount that keeps a
// negative trust-line balance instead of clamping it to zero, as rippled's
// accountFunds does. Callers use its sign to detect a holder left owing.
func AccountFundsSigned(view tx.ReadOnlyLedgerView, accountID [20]byte, amount tx.Amount, fhZeroIfFrozen bool) tx.Amount {
	return issuedFunds(view, accountID, amount, fhZeroIfFrozen, false)
}

func issuedFunds(view tx.ReadOnlyLedgerView, accountID [20]byte, amount tx.Amount, fhZeroIfFrozen, clampNegative bool) tx.Amount {
	issuerID, err := state.DecodeAccountID(amount.Issuer)
	if err != nil {
		return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
	}
	if accountID == issuerID {
		return amount
	}

	var (
		line     *state.RippleState
		lineErr  error
		lineRead bool
	)
	if fhZeroIfFrozen {
		// Reference: rippled View.cpp accountHolds() — checks isFrozen || isDeepFrozen.
		issuer, issuerErr := tx.ReadAccountRoot(view, issuerID)
		if tx.IsAccountGlobalFrozen(issuer) {
			return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
		}
		if amount.Currency != "" && amount.Currency != "XRP" {
			line, lineErr = tx.ReadRippleState(view, accountID, issuerID, amount.Currency)
			lineRead = true
			if lineErr == nil && (tx.IsRippleStateFrozenBy(line, issuerID, accountID) || tx.IsRippleStateDeepFrozen(line)) {
				return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
			}
		}
		// LP tokens count as zero funds when the underlying AMM assets are frozen.
		// An unresolvable AMM SLE also zeroes funds here, mirroring rippled's
		// `!sleAmm || isLPTokenFrozen(...)` → return false.
		// Reference: rippled View.cpp accountHolds() lines 415-439.
		if rules := view.Rules(); rules != nil && rules.Enabled(amendment.FeatureFixFrozenLPTokenTransfer) {
			switch LPTokenFrozenOf(view, accountID, issuer) {
			case LPTokenFrozen, LPTokenAMMUnresolvable:
				return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
			}
		}
		if issuerErr != nil || CanTransferLPTokenOf(view, accountID, accountID, issuer) != ter.TesSUCCESS {
			return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
		}
	}

	if !lineRead {
		line, lineErr = tx.ReadRippleState(view, accountID, issuerID, amount.Currency)
	}
	if lineErr != nil || line == nil {
		return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
	}
	balance := line.Balance
	if state.CompareAccountIDs(accountID, issuerID) >= 0 {
		balance = balance.Negate()
	}
	if sign := balance.Signum(); sign == 0 || (clampNegative && sign < 0) {
		return tx.NewIssuedAmount(0, 0, amount.Currency, amount.Issuer)
	}
	return state.NewIssuedAmountFromValue(balance.IOU().Mantissa(), balance.IOU().Exponent(), amount.Currency, amount.Issuer)
}
