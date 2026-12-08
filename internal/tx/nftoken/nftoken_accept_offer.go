package nftoken

import (
	"encoding/hex"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	xrpllog "github.com/LeJamon/go-xrpl/log"
)

// NFTokenAcceptOffer accepts an NFToken offer.
type NFTokenAcceptOffer struct {
	tx.BaseTx

	// NFTokenSellOffer is the sell offer to accept (optional)
	NFTokenSellOffer string `json:"NFTokenSellOffer,omitempty" xrpl:"NFTokenSellOffer,omitempty"`

	// NFTokenBuyOffer is the buy offer to accept (optional)
	NFTokenBuyOffer string `json:"NFTokenBuyOffer,omitempty" xrpl:"NFTokenBuyOffer,omitempty"`

	// NFTokenBrokerFee is the broker fee for brokered sales (optional)
	NFTokenBrokerFee *tx.Amount `json:"NFTokenBrokerFee,omitempty" xrpl:"NFTokenBrokerFee,omitempty,amount"`
}

// NewNFTokenAcceptOffer creates a new NFTokenAcceptOffer transaction
func NewNFTokenAcceptOffer(account string) *NFTokenAcceptOffer {
	return &NFTokenAcceptOffer{
		BaseTx: *tx.NewBaseTx(tx.TypeNFTokenAcceptOffer, account),
	}
}

func (n *NFTokenAcceptOffer) TxType() tx.Type {
	return tx.TypeNFTokenAcceptOffer
}

// GetFlagsMask matches rippled tfNFTokenAcceptOfferMask = ~tfUniversal (no
// type-specific flags). The engine enforces it at preflight0, ahead of the
// account/fee/signing-key checks.
func (n *NFTokenAcceptOffer) GetFlagsMask(*amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

// Reference: rippled NFTokenAcceptOffer.cpp preflight
func (n *NFTokenAcceptOffer) Validate() error {
	if err := n.BaseTx.Validate(); err != nil {
		return err
	}

	// Flag mask is enforced by the engine at preflight0 via GetFlagsMask.

	// Must have at least one offer
	if n.NFTokenSellOffer == "" && n.NFTokenBuyOffer == "" {
		return ter.Errorf(ter.TemMALFORMED, "must specify NFTokenSellOffer or NFTokenBuyOffer")
	}

	// BrokerFee only valid for brokered mode (both offers)
	if n.NFTokenBrokerFee != nil {
		if n.NFTokenSellOffer == "" || n.NFTokenBuyOffer == "" {
			return ter.Errorf(ter.TemMALFORMED, "NFTokenBrokerFee requires both sell and buy offers")
		}
		// BrokerFee must be strictly positive: rippled rejects both zero and
		// negative fees (*bf <= beast::zero → temMALFORMED). A negative IOU fee
		// is wire-representable, so the sign check is not redundant.
		// Reference: rippled NFTokenAcceptOffer.cpp preflight.
		if n.NFTokenBrokerFee.IsZero() || n.NFTokenBrokerFee.IsNegative() {
			return ter.Errorf(ter.TemMALFORMED, "NFTokenBrokerFee must be greater than zero")
		}
	}

	// Validate offer IDs are valid hex strings (64 characters = 32 bytes)
	if n.NFTokenSellOffer != "" && len(n.NFTokenSellOffer) != 64 {
		return ter.Errorf(ter.TemMALFORMED, "invalid NFTokenSellOffer format")
	}
	if n.NFTokenBuyOffer != "" && len(n.NFTokenBuyOffer) != 64 {
		return ter.Errorf(ter.TemMALFORMED, "invalid NFTokenBuyOffer format")
	}

	return nil
}

func (n *NFTokenAcceptOffer) PreflightRules(rules *amendment.Rules) error {
	if n.NFTokenBrokerFee != nil && rules.Enabled(amendment.FeatureFixCleanup3_4_0) && isFakeXRP(*n.NFTokenBrokerFee) {
		return ter.Errorf(ter.TemBAD_CURRENCY, "issued broker fee cannot use XRP")
	}
	return nil
}

func (n *NFTokenAcceptOffer) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(n)
}

// SetSellOffer sets the sell offer to accept
func (n *NFTokenAcceptOffer) SetSellOffer(offerID string) {
	n.NFTokenSellOffer = offerID
}

// SetBuyOffer sets the buy offer to accept
func (n *NFTokenAcceptOffer) SetBuyOffer(offerID string) {
	n.NFTokenBuyOffer = offerID
}

func (n *NFTokenAcceptOffer) RequiredAmendments() [][32]byte {
	return nil
}

// Preclaim validates the complete ordered read-only portion of acceptance.
// This must run before the engine's TapRETRY gate so trustline/LP authorization
// failures are not deferred until Apply.
func (n *NFTokenAcceptOffer) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(n.Account)
	if err != nil {
		return ter.TemINVALID
	}
	_, result := n.validateAcceptOffer(
		view,
		view,
		config,
		accountID,
		func() (*state.AccountRoot, ter.Result) {
			account, err := tx.ReadAccountRoot(view, accountID)
			if err != nil || account == nil {
				return nil, ter.TefINTERNAL
			}
			return account, ter.TesSUCCESS
		},
		nil,
	)
	return result
}

// loadAcceptOffer reads an offer named by the transaction. Before
// fixCleanup3_1_3 an expired offer fails with tecEXPIRED; afterwards it is
// returned with expired set so that Apply deletes it.
func loadAcceptOffer(view state.ReadOnlyLedgerView, offerID string, closeTime uint32, rules *amendment.Rules) (*state.NFTokenOfferData, keylet.Keylet, bool, ter.Result) {
	idBytes, err := hex.DecodeString(offerID)
	if err != nil || len(idBytes) != 32 {
		return nil, keylet.Keylet{}, false, ter.TemINVALID
	}
	key := keylet.Keylet{Type: entry.TypeNFTokenOffer, Key: [32]byte(idBytes)}
	if key.Key == ([32]byte{}) {
		return nil, key, false, ter.TecOBJECT_NOT_FOUND
	}
	data, err := view.Read(key)
	if err != nil || data == nil {
		return nil, key, false, ter.TecOBJECT_NOT_FOUND
	}
	offer, err := state.ParseNFTokenOffer(data)
	if err != nil {
		return nil, key, false, ter.TefINTERNAL
	}
	expired := tx.HasExpiredField(offer.Expiration, closeTime)
	if expired && !rules.Enabled(amendment.FeatureFixCleanup3_1_3) {
		return nil, key, false, ter.TecEXPIRED
	}
	if offer.Negative {
		return nil, key, false, ter.TemBAD_OFFER
	}
	return offer, key, expired, ter.TesSUCCESS
}

type acceptOfferValidation struct {
	buyOffer            *state.NFTokenOfferData
	sellOffer           *state.NFTokenOfferData
	buyOfferKey         keylet.Keylet
	sellOfferKey        keylet.Keylet
	buyOfferExpired     bool
	sellOfferExpired    bool
	normalizedBrokerFee *tx.Amount
}

func (n *NFTokenAcceptOffer) loadAcceptOffers(view tx.ReadOnlyLedgerView, config tx.EngineConfig) (acceptOfferValidation, ter.Result) {
	validated := acceptOfferValidation{}
	rules := config.RequireRules()
	if n.NFTokenBuyOffer != "" {
		var result ter.Result
		validated.buyOffer, validated.buyOfferKey, validated.buyOfferExpired, result = loadAcceptOffer(
			view, n.NFTokenBuyOffer, config.ParentCloseTime, rules,
		)
		if result != ter.TesSUCCESS {
			return acceptOfferValidation{}, result
		}
	}
	if n.NFTokenSellOffer != "" {
		var result ter.Result
		validated.sellOffer, validated.sellOfferKey, validated.sellOfferExpired, result = loadAcceptOffer(
			view, n.NFTokenSellOffer, config.ParentCloseTime, rules,
		)
		if result != ter.TesSUCCESS {
			return acceptOfferValidation{}, result
		}
	}
	return validated, ter.TesSUCCESS
}

// validateAcceptOffer contains the ordered read-only checks from
// NFTokenAcceptOffer::preclaim. Apply calls it only for direct callers that did
// not run through engine preclaim; normal engine application reuses its result
// and only performs the state-changing cleanup/settlement phase.
func (n *NFTokenAcceptOffer) validateAcceptOffer(
	view tx.ReadOnlyLedgerView,
	preclaimView tx.ReadOnlyLedgerView,
	config tx.EngineConfig,
	accountID [20]byte,
	preclaimAccount func() (*state.AccountRoot, ter.Result),
	log xrpllog.Logger,
) (acceptOfferValidation, ter.Result) {
	validated, result := n.loadAcceptOffers(view, config)
	if result != ter.TesSUCCESS {
		return acceptOfferValidation{}, result
	}
	rules := config.RequireRules()
	buyOffer := validated.buyOffer
	sellOffer := validated.sellOffer

	// --- Step 2: Brokered mode header checks ---
	if buyOffer != nil && sellOffer != nil {
		if buyOffer.NFTokenID != sellOffer.NFTokenID {
			return acceptOfferValidation{}, ter.TecNFTOKEN_BUY_SELL_MISMATCH
		}

		buyIsXRP := buyOffer.AmountIOU == nil
		sellIsXRP := sellOffer.AmountIOU == nil
		if buyIsXRP != sellIsXRP {
			return acceptOfferValidation{}, ter.TecNFTOKEN_BUY_SELL_MISMATCH
		}
		if !buyIsXRP && !sellIsXRP {
			if buyOffer.AmountIOU.Currency != sellOffer.AmountIOU.Currency ||
				buyOffer.AmountIOU.Issuer != sellOffer.AmountIOU.Issuer {
				return acceptOfferValidation{}, ter.TecNFTOKEN_BUY_SELL_MISMATCH
			}
		}

		if buyOffer.Owner == sellOffer.Owner {
			return acceptOfferValidation{}, ter.TecCANT_ACCEPT_OWN_NFTOKEN_OFFER
		}

		if buyIsXRP {
			if sellOffer.Amount > buyOffer.Amount {
				return acceptOfferValidation{}, ter.TecINSUFFICIENT_PAYMENT
			}
		} else {
			buyAmount, err := offerIOUToAmount(buyOffer)
			if err != nil {
				return acceptOfferValidation{}, ter.TecINTERNAL
			}
			sellAmount, err := offerIOUToAmount(sellOffer)
			if err != nil {
				return acceptOfferValidation{}, ter.TecINTERNAL
			}
			if sellAmount.Compare(buyAmount) > 0 {
				return acceptOfferValidation{}, ter.TecINSUFFICIENT_PAYMENT
			}
		}

		if buyOffer.HasDestination && buyOffer.Destination != accountID {
			return acceptOfferValidation{}, ter.TecNO_PERMISSION
		}
		if sellOffer.HasDestination && sellOffer.Destination != accountID {
			return acceptOfferValidation{}, ter.TecNO_PERMISSION
		}

		if n.NFTokenBrokerFee != nil {
			brokerFeeIsXRP := n.NFTokenBrokerFee.Currency == ""
			if brokerFeeIsXRP != buyIsXRP {
				return acceptOfferValidation{}, ter.TecNFTOKEN_BUY_SELL_MISMATCH
			}

			if buyIsXRP {
				brokerFee := uint64(n.NFTokenBrokerFee.Drops())
				if brokerFee >= buyOffer.Amount {
					return acceptOfferValidation{}, ter.TecINSUFFICIENT_PAYMENT
				}
				if sellOffer.Amount > buyOffer.Amount-brokerFee {
					return acceptOfferValidation{}, ter.TecINSUFFICIENT_PAYMENT
				}
			} else {
				brokerFeeIOU := *n.NFTokenBrokerFee
				buyAmount, err := offerIOUToAmount(buyOffer)
				if err != nil {
					return acceptOfferValidation{}, ter.TecINTERNAL
				}
				if keylet.CurrencyBytes(brokerFeeIOU.Currency) != keylet.CurrencyBytes(buyAmount.Currency) ||
					brokerFeeIOU.Issuer != buyAmount.Issuer {
					return acceptOfferValidation{}, ter.TecNFTOKEN_BUY_SELL_MISMATCH
				}
				brokerFeeIOU.Currency = buyAmount.Currency
				validated.normalizedBrokerFee = &brokerFeeIOU
				sellAmount, err := offerIOUToAmount(sellOffer)
				if err != nil {
					return acceptOfferValidation{}, ter.TecINTERNAL
				}
				if brokerFeeIOU.Compare(buyAmount) >= 0 {
					return acceptOfferValidation{}, ter.TecINSUFFICIENT_PAYMENT
				}
				remainder, _ := buyAmount.SubWithNumberContext(
					brokerFeeIOU,
					config.NumberContext(),
					state.RoundToNearest,
				)
				if sellAmount.Compare(remainder) > 0 {
					return acceptOfferValidation{}, ter.TecINSUFFICIENT_PAYMENT
				}
			}

			if !n.NFTokenBrokerFee.IsNative() && rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
				brokerFeeIssuerID, err := state.DecodeAccountID(n.NFTokenBrokerFee.Issuer)
				if err == nil {
					if r := checkNFTTrustlineAuthorized(view, accountID, n.NFTokenBrokerFee.Currency, brokerFeeIssuerID, config); r != ter.TesSUCCESS {
						return acceptOfferValidation{}, r
					}
					if r := checkNFTTrustlineDeepFrozen(view, accountID, n.NFTokenBrokerFee.Currency, brokerFeeIssuerID, rules); r != ter.TesSUCCESS {
						return acceptOfferValidation{}, r
					}
				}
			}
		}
	}

	// --- Step 3: Buy offer individual checks ---
	if buyOffer != nil {
		if buyOffer.Flags&lsfSellNFToken != 0 {
			return acceptOfferValidation{}, ter.TecNFTOKEN_OFFER_TYPE_MISMATCH
		}
		if buyOffer.Owner == accountID {
			return acceptOfferValidation{}, ter.TecCANT_ACCEPT_OWN_NFTOKEN_OFFER
		}
		if sellOffer == nil {
			if _, _, _, found := findToken(view, accountID, buyOffer.NFTokenID); !found {
				return acceptOfferValidation{}, ter.TecNO_PERMISSION
			}
			if buyOffer.HasDestination && buyOffer.Destination != accountID {
				return acceptOfferValidation{}, ter.TecNO_PERMISSION
			}
		}

		needed, err := offerIOUToAmount(buyOffer)
		if err != nil {
			return acceptOfferValidation{}, ter.TecINTERNAL
		}
		funds := mptutil.AccountFunds(preclaimView, buyOffer.Owner, needed, true, config.Fees())
		if funds.Compare(needed) < 0 {
			return acceptOfferValidation{}, ter.TecINSUFFICIENT_FUNDS
		}

		if buyOffer.AmountIOU != nil && rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
			currency := buyOffer.AmountIOU.Currency
			issuerID := buyOffer.AmountIOU.Issuer
			if r := checkNFTTrustlineAuthorized(view, buyOffer.Owner, currency, issuerID, config); r != ter.TesSUCCESS {
				return acceptOfferValidation{}, r
			}
			if sellOffer == nil {
				if r := checkNFTTrustlineAuthorized(view, accountID, currency, issuerID, config); r != ter.TesSUCCESS {
					return acceptOfferValidation{}, r
				}
				if r := checkNFTTrustlineDeepFrozen(view, accountID, currency, issuerID, rules); r != ter.TesSUCCESS {
					return acceptOfferValidation{}, r
				}
			}
		}
	}

	// --- Step 4: Sell offer individual checks ---
	if sellOffer != nil {
		if sellOffer.Flags&lsfSellNFToken == 0 {
			if log != nil {
				log.Warn("nftoken accept offer: sell offer is actually a buy offer")
			}
			return acceptOfferValidation{}, ter.TecNFTOKEN_OFFER_TYPE_MISMATCH
		}
		if sellOffer.Owner == accountID {
			if log != nil {
				log.Warn("nftoken accept offer: cannot accept own sell offer")
			}
			return acceptOfferValidation{}, ter.TecCANT_ACCEPT_OWN_NFTOKEN_OFFER
		}
		if _, _, _, found := findToken(view, sellOffer.Owner, sellOffer.NFTokenID); !found {
			return acceptOfferValidation{}, ter.TecNO_PERMISSION
		}
		if buyOffer == nil && sellOffer.HasDestination && sellOffer.Destination != accountID {
			return acceptOfferValidation{}, ter.TecNO_PERMISSION
		}

		if sellOffer.AmountIOU != nil {
			if buyOffer == nil {
				sellAmount, err := offerIOUToAmount(sellOffer)
				if err != nil {
					return acceptOfferValidation{}, ter.TecINTERNAL
				}
				funds := mptutil.AccountFunds(preclaimView, accountID, sellAmount, true, config.Fees())
				if funds.Compare(sellAmount) < 0 {
					return acceptOfferValidation{}, ter.TecINSUFFICIENT_FUNDS
				}
			}
		} else if buyOffer == nil {
			needed := tx.NewXRPAmount(int64(sellOffer.Amount))
			account, accountResult := preclaimAccount()
			if accountResult != ter.TesSUCCESS {
				return acceptOfferValidation{}, accountResult
			}
			reserve, ok := tx.AccountReserveAmountForView(preclaimView, config, account, account.OwnerCount)
			if !ok {
				return acceptOfferValidation{}, ter.TefINTERNAL
			}
			liquid, ok := tx.LiquidXRP(account.Balance, reserve)
			if !ok {
				return acceptOfferValidation{}, ter.TefINTERNAL
			}
			if liquid < uint64(needed.Drops()) {
				return acceptOfferValidation{}, ter.TecINSUFFICIENT_FUNDS
			}
		}

		if sellOffer.AmountIOU != nil && rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
			currency := sellOffer.AmountIOU.Currency
			issuerID := sellOffer.AmountIOU.Issuer
			if r := checkNFTTrustlineAuthorized(view, sellOffer.Owner, currency, issuerID, config); r != ter.TesSUCCESS {
				return acceptOfferValidation{}, r
			}
			if buyOffer == nil {
				if r := checkNFTTrustlineAuthorized(view, accountID, currency, issuerID, config); r != ter.TesSUCCESS {
					return acceptOfferValidation{}, r
				}
			}
		}

		if sellOffer.AmountIOU != nil {
			currency := sellOffer.AmountIOU.Currency
			issuerID := sellOffer.AmountIOU.Issuer
			if r := checkNFTTrustlineDeepFrozen(view, sellOffer.Owner, currency, issuerID, rules); r != ter.TesSUCCESS {
				return acceptOfferValidation{}, r
			}
		}
	}

	// --- Step 5: Transfer fee issuer checks ---
	var tokenID [32]byte
	if buyOffer != nil {
		tokenID = buyOffer.NFTokenID
	} else if sellOffer != nil {
		tokenID = sellOffer.NFTokenID
	}

	transferFee := getNFTTransferFee(tokenID)
	if transferFee != 0 {
		nftMinterID := getNFTIssuer(tokenID)
		var offerAmount *tx.Amount
		if buyOffer != nil && buyOffer.AmountIOU != nil {
			amt, err := offerIOUToAmount(buyOffer)
			if err != nil {
				return acceptOfferValidation{}, ter.TecINTERNAL
			}
			offerAmount = &amt
		} else if sellOffer != nil && sellOffer.AmountIOU != nil {
			amt, err := offerIOUToAmount(sellOffer)
			if err != nil {
				return acceptOfferValidation{}, ter.TecINTERNAL
			}
			offerAmount = &amt
		}

		if offerAmount != nil && !offerAmount.IsNative() {
			if rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustline) {
				nftFlags := getNFTFlagsFromID(tokenID)
				if nftFlags&NFTokenFlagTrustLine == 0 {
					iouIssuerID, err := state.DecodeAccountID(offerAmount.Issuer)
					if err == nil && nftMinterID != iouIssuerID {
						trustLineKey := keylet.Line(nftMinterID, iouIssuerID, offerAmount.Currency)
						trustLineData, _ := view.Read(trustLineKey)
						if trustLineData == nil {
							return acceptOfferValidation{}, ter.TecNO_LINE
						}
					}
				}
			}

			if rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
				iouIssuerID, err := state.DecodeAccountID(offerAmount.Issuer)
				if err == nil {
					if r := checkNFTTrustlineAuthorized(view, nftMinterID, offerAmount.Currency, iouIssuerID, config); r != ter.TesSUCCESS {
						return acceptOfferValidation{}, r
					}
					if r := checkNFTTrustlineDeepFrozen(view, nftMinterID, offerAmount.Currency, iouIssuerID, rules); r != ter.TesSUCCESS {
						return acceptOfferValidation{}, r
					}
				}
			}
		}
	}

	return validated, ter.TesSUCCESS
}

// Reference: rippled NFTokenAcceptOffer.cpp preclaim + doApply
// IMPORTANT: Check order must match rippled's preclaim exactly:
//  1. Load offers (existence, expiration, negative amount)
//  2. Brokered mode header checks (tokenID/issue match, sell>buy, destinations, broker fee)
//  3. Buy offer checks (type, own offer, ownership, fund, auth)
//  4. Sell offer checks (type, own offer, ownership, fund, auth)
//  5. Transfer fee issuer checks
func (n *NFTokenAcceptOffer) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("nftoken accept offer apply",
		"account", n.Account,
		"buyOffer", n.NFTokenBuyOffer,
		"sellOffer", n.NFTokenSellOffer,
		"brokerFee", n.NFTokenBrokerFee,
	)

	accountID := ctx.AccountID
	var validated acceptOfferValidation
	var result ter.Result
	if ctx.PreclaimView == nil {
		validated, result = n.validateAcceptOffer(
			ctx.View,
			ctx.PreclaimLedger(),
			ctx.Config,
			accountID,
			ctx.PreclaimAccount,
			ctx.Log,
		)
		if result != ter.TesSUCCESS {
			return result
		}
	} else {
		validated, result = n.loadAcceptOffers(ctx.View, ctx.Config)
		if result != ter.TesSUCCESS {
			return result
		}
		if validated.buyOffer != nil && validated.sellOffer != nil && n.NFTokenBrokerFee != nil &&
			validated.buyOffer.AmountIOU != nil && !n.NFTokenBrokerFee.IsNative() {
			normalizedBrokerFee := *n.NFTokenBrokerFee
			normalizedBrokerFee.Currency = validated.buyOffer.AmountIOU.Currency
			validated.normalizedBrokerFee = &normalizedBrokerFee
		}
	}
	buyOffer := validated.buyOffer
	sellOffer := validated.sellOffer
	buyOfferKey := validated.buyOfferKey
	sellOfferKey := validated.sellOfferKey
	buyOfferExpired := validated.buyOfferExpired
	sellOfferExpired := validated.sellOfferExpired
	normalizedBrokerFee := validated.normalizedBrokerFee

	// --- fixCleanup3_1_3: delete any expired offers and fail with tecEXPIRED ---
	// Reaching here means every other preclaim check passed; an expired offer
	// would otherwise have been consumed, so instead delete it from the ledger
	// and return tecEXPIRED. The engine's tec-recovery re-applies these erasures
	// as DeletedNodes. Only offers that are actually expired are removed.
	if buyOfferExpired || sellOfferExpired {
		if buyOfferExpired {
			if err := deleteTokenOffer(ctx.View, buyOfferKey); err != nil {
				return ter.TecINTERNAL
			}
		}
		if sellOfferExpired {
			if err := deleteTokenOffer(ctx.View, sellOfferKey); err != nil {
				return ter.TecINTERNAL
			}
		}
		return ter.TecEXPIRED
	}

	// --- Dispatch to mode-specific doApply ---
	// Brokered mode (both offers)
	if buyOffer != nil && sellOffer != nil {
		return n.executeBrokeredMode(ctx, accountID, buyOffer, sellOffer, buyOfferKey, sellOfferKey,
			normalizedBrokerFee)
	}

	// Direct mode - sell offer only
	if sellOffer != nil {
		return n.acceptNFTokenSellOfferDirect(ctx, accountID, sellOffer, sellOfferKey)
	}

	// Direct mode - buy offer only
	if buyOffer != nil {
		return n.acceptNFTokenBuyOfferDirect(ctx, accountID, buyOffer, buyOfferKey)
	}

	return ter.TemINVALID
}
