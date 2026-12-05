package nftoken

import (
	"fmt"

	"github.com/LeJamon/go-xrpl/amendment"
	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// checkNFTTrustlineAuthorized checks if an account is authorized for an IOU currency.
// Returns tesSUCCESS if authorized, or tecNO_LINE/tecNO_AUTH if not.
// Reference: rippled NFTokenUtils.cpp checkTrustlineAuthorized
func checkNFTTrustlineAuthorized(view tx.ReadOnlyLedgerView, accountID [20]byte, currency string, issuerID [20]byte, config tx.EngineConfig) ter.Result {
	// Read issuer account to check RequireAuth flag
	issuerKey := keylet.Account(issuerID)
	issuerData, err := view.Read(issuerKey)
	if err != nil || issuerData == nil {
		return ter.TecNO_ISSUER
	}
	issuerAccount, err := state.ParseAccountRoot(issuerData)
	if err != nil {
		return ter.TefINTERNAL
	}

	// Issuer is always authorized for their own currency
	if accountID == issuerID {
		return ter.TesSUCCESS
	}

	if issuerAccount.Flags&state.LsfRequireAuth != 0 {
		trustLineKey := keylet.Line(accountID, issuerID, currency)
		trustLineData, err := view.Read(trustLineKey)
		if err != nil || trustLineData == nil {
			return ter.TecNO_LINE
		}

		rs, err := state.ParseRippleState(trustLineData)
		if err != nil {
			return ter.TefINTERNAL
		}

		// Check authorization flag based on account ordering
		// Reference: rippled — if (id > issue.account) check lsfLowAuth else lsfHighAuth
		// When id > issuer: issuer is the LOW account → check LsfLowAuth (issuer's auth flag)
		// When id < issuer: issuer is the HIGH account → check LsfHighAuth (issuer's auth flag)
		if state.CompareAccountIDs(accountID, issuerID) > 0 {
			if rs.Flags&state.LsfLowAuth == 0 {
				return ter.TecNO_AUTH
			}
		} else {
			if rs.Flags&state.LsfHighAuth == 0 {
				return ter.TecNO_AUTH
			}
		}

	}
	if issuerAccount.HasAMMID() && config.RequireRules().Enabled(amendment.FeatureFixCleanup3_5_0) {
		return mptutil.CheckLPTokenAuthorization(view, accountID, issuerID, currency, config.ParentCloseTime)
	}
	return ter.TesSUCCESS
}

// checkNFTTrustlineDeepFrozen checks if the trust line between account and
// the asset issuer is deep-frozen. Returns tecFROZEN if either side has set
// deep freeze. Gated behind featureDeepFreeze.
// Reference: rippled NFTokenUtils.cpp nft::checkTrustlineDeepFrozen()
func checkNFTTrustlineDeepFrozen(view tx.LedgerView, accountID [20]byte, currency string, issuerID [20]byte, rules *amendment.Rules) ter.Result {
	if rules == nil || !rules.DeepFreezeEnabled() {
		return ter.TesSUCCESS
	}

	issuerKey := keylet.Account(issuerID)
	issuerData, err := view.Read(issuerKey)
	if err != nil || issuerData == nil {
		return ter.TecNO_ISSUER
	}

	// An account can not create a trustline to itself
	if accountID == issuerID {
		return ter.TesSUCCESS
	}

	trustLineKey := keylet.Line(accountID, issuerID, currency)
	trustLineData, err := view.Read(trustLineKey)
	if err != nil || trustLineData == nil {
		// No trust line — not frozen
		return ter.TesSUCCESS
	}

	rs, err := state.ParseRippleState(trustLineData)
	if err != nil {
		return ter.TefINTERNAL
	}

	// Either side having deep freeze set blocks the operation
	if (rs.Flags & (state.LsfLowDeepFreeze | state.LsfHighDeepFreeze)) != 0 {
		return ter.TecFROZEN
	}

	return ter.TesSUCCESS
}

// offerIOUToAmount converts an NFTokenOfferData's IOU amount to a tx.Amount.
// If the offer has no IOU amount, returns an XRP amount from the offer's Amount field.
func offerIOUToAmount(offer *state.NFTokenOfferData) (tx.Amount, error) {
	if offer.AmountIOU == nil {
		return tx.NewXRPAmount(int64(offer.Amount)), nil
	}
	issuerAddr, err := addresscodec.EncodeAccountIDToClassicAddress(offer.AmountIOU.Issuer[:])
	if err != nil {
		return tx.Amount{}, fmt.Errorf("failed to encode NFTokenOffer IOU issuer: %w", err)
	}
	return state.NewIssuedAmountFromDecimalString(offer.AmountIOU.Value, offer.AmountIOU.Currency, issuerAddr)
}

// accountSendIOU transfers IOU between accounts via trust lines, applying the
// issuer's transfer rate to the sender's leg on a third-party transfer.
//
// Reference: rippled View.cpp accountSend → rippleSendIOU → rippleCreditIOU
func accountSendIOU(
	view tx.LedgerView,
	from, to [20]byte,
	amount tx.Amount,
	numberContext state.NumberContext,
) ter.Result {
	return tx.RippleSendIOUWithNumberContext(
		view,
		from,
		to,
		amount,
		false,
		numberContext,
	)
}

// payIOU sends amount, then fails with tecINSUFFICIENT_FUNDS if either party's
// funds went negative, which catches a payer unable to cover the transfer rate.
// Funds read zero on a frozen line, so a frozen negative balance passes.
func payIOU(ctx *tx.ApplyContext, from, to [20]byte, amount tx.Amount) ter.Result {
	if amount.IsZero() {
		return ter.TesSUCCESS
	}

	if result := accountSendIOU(ctx.View, from, to, amount, ctx.NumberContext()); result != ter.TesSUCCESS {
		return result
	}

	for _, account := range [...][20]byte{from, to} {
		if mptutil.AccountFundsSigned(ctx.View, account, amount, true).Signum() < 0 {
			return ter.TecINSUFFICIENT_FUNDS
		}
	}
	return ter.TesSUCCESS
}

// checkIssuerTrustLineForAccept checks that the NFT issuer has a trust line for the
// IOU currency. Used by NFTokenAcceptOffer doApply path — gated on fixEnforceNFTokenTrustline.
// Reference: rippled NFTokenAcceptOffer.cpp doApply lines 373-377
func checkIssuerTrustLineForAccept(ctx *tx.ApplyContext, nftIssuerID [20]byte, amount tx.Amount, nftFlags uint16) ter.Result {
	if !ctx.Rules().Enabled(amendment.FeatureFixEnforceNFTokenTrustline) {
		return ter.TesSUCCESS
	}
	if nftFlags&NFTokenFlagTrustLine != 0 {
		return ter.TesSUCCESS
	}

	iouIssuerID, err := state.DecodeAccountID(amount.Issuer)
	if err != nil {
		return ter.TefINTERNAL
	}

	// NFT issuer == IOU issuer: issuer doesn't need trust line for own currency
	if nftIssuerID == iouIssuerID {
		return ter.TesSUCCESS
	}

	trustLineKey := keylet.Line(nftIssuerID, iouIssuerID, amount.Currency)
	trustLineData, err := ctx.View.Read(trustLineKey)
	if err != nil || trustLineData == nil {
		return ter.TecNO_LINE
	}

	return ter.TesSUCCESS
}
