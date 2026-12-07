package nftoken

import (
	"math"

	"github.com/LeJamon/go-xrpl/amendment"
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
func checkNFTTrustlineDeepFrozen(view tx.ReadOnlyLedgerView, accountID [20]byte, currency string, issuerID [20]byte, rules *amendment.Rules) ter.Result {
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

func offerAmountIssuer(amount tx.Amount) ([20]byte, error) {
	if amount.IsMPT() {
		id, err := mptutil.DecodeID(amount.MPTIssuanceID())
		return mptutil.Issuer(id), err
	}
	return state.DecodeAccountID(amount.Issuer)
}

func offerTrustLineIssuer(amount tx.Amount) ([20]byte, ter.Result) {
	if amount.IsMPT() {
		return [20]byte{}, ter.TefEXCEPTION
	}
	issuer, err := state.DecodeAccountID(amount.Issuer)
	if err != nil {
		return [20]byte{}, ter.TefEXCEPTION
	}
	return issuer, ter.TesSUCCESS
}

// The NFT funds check allows an issuer to fund its own price. For other
// accounts it looks up an XRP or trust-line balance, which requires an Issue.
func offerAccountFunds(view tx.ReadOnlyLedgerView, config tx.EngineConfig, account [20]byte, amount tx.Amount) (tx.Amount, ter.Result) {
	if amount.IsMPT() {
		issuer, err := offerAmountIssuer(amount)
		if err != nil || issuer != account {
			return tx.Amount{}, ter.TefEXCEPTION
		}
		return amount, ter.TesSUCCESS
	}
	return mptutil.AccountFunds(view, account, amount, true, config.Fees()), ter.TesSUCCESS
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

// payIssuedAmount sends amount, then fails with tecINSUFFICIENT_FUNDS if either party's
// funds went negative, which catches a payer unable to cover the transfer rate.
// Funds read zero on a frozen line, so a frozen negative balance passes.
func payIssuedAmount(ctx *tx.ApplyContext, from, to [20]byte, amount tx.Amount) ter.Result {
	if amount.Signum() < 0 {
		return ter.TecINTERNAL
	}
	if amount.IsMPT() {
		id, err := mptutil.DecodeID(amount.MPTIssuanceID())
		if err != nil {
			return ter.TefEXCEPTION
		}
		units, ok := amount.MPTRaw()
		if !ok {
			raw, hasRaw := amount.RawMPTValue()
			if !hasRaw || raw.Negative || from != mptutil.Issuer(id) {
				return ter.TefEXCEPTION
			}
			issuance, _, result := mptutil.ReadIssuance(ctx.View, id)
			if result != ter.TesSUCCESS {
				return result
			}

			// Rippled narrows the historical wire value to int64 before its
			// issuer-side MaximumAmount check.
			sendAmount := int64(raw.Magnitude)
			maximum := int64(mptutil.MaximumAmount(issuance))
			if sendAmount > maximum || issuance.OutstandingAmount > uint64(maximum)-uint64(sendAmount) {
				return ter.TecPATH_DRY
			}
			rules := ctx.View.Rules()
			mptokensV2 := rules != nil && rules.MPTokensV2Enabled()
			if mptokensV2 && issuance.OutstandingAmount > math.MaxUint64-uint64(sendAmount) {
				return ter.TecPATH_DRY
			}

			holding, _, result := mptutil.ReadHolding(ctx.View, id, to)
			if result != ter.TesSUCCESS {
				return result
			}
			if mptokensV2 && holding.MPTAmount > math.MaxUint64-uint64(sendAmount) {
				return ter.TecINTERNAL
			}
			return ter.TefEXCEPTION
		}
		if _, result := mptutil.Send(ctx.View, id, from, to, units, false, false); result != ter.TesSUCCESS {
			return result
		}
		// The post-payment funds check requires an Issue for the non-issuer
		// endpoint. The transaction engine discards the staged send.
		return ter.TefEXCEPTION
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
