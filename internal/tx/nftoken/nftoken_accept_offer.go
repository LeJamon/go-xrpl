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

// loadAcceptOffer reads an offer named by the transaction. Before
// fixCleanup3_1_3 an expired offer fails with tecEXPIRED; afterwards it is
// returned with expired set so that Apply deletes it.
func loadAcceptOffer(view state.ReadOnlyLedgerView, offerID string, closeTime uint32, rules *amendment.Rules) (*state.NFTokenOfferData, keylet.Keylet, bool, ter.Result) {
	if offerID == "" {
		return nil, keylet.Keylet{}, false, ter.TesSUCCESS
	}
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

func (n *NFTokenAcceptOffer) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	rules := config.RequireRules()
	buyOffer, _, _, result := loadAcceptOffer(view, n.NFTokenBuyOffer, config.ParentCloseTime, rules)
	if result != ter.TesSUCCESS {
		return result
	}
	sellOffer, _, _, result := loadAcceptOffer(view, n.NFTokenSellOffer, config.ParentCloseTime, rules)
	if result != ter.TesSUCCESS {
		return result
	}
	accountID, err := state.DecodeAccountID(n.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}

	// --- Step 2: Brokered mode header checks ---
	// Reference: rippled NFTokenAcceptOffer.cpp preclaim lines 99-184
	if buyOffer != nil && sellOffer != nil {
		// Token IDs must match
		if buyOffer.NFTokenID != sellOffer.NFTokenID {
			return ter.TecNFTOKEN_BUY_SELL_MISMATCH
		}

		// Asset type must match
		buyIsXRP := buyOffer.AmountIOU == nil
		sellIsXRP := sellOffer.AmountIOU == nil
		if buyIsXRP != sellIsXRP {
			return ter.TecNFTOKEN_BUY_SELL_MISMATCH
		}
		if !buyIsXRP && !sellIsXRP {
			if buyOffer.AmountIOU.Currency != sellOffer.AmountIOU.Currency ||
				buyOffer.AmountIOU.Issuer != sellOffer.AmountIOU.Issuer {
				return ter.TecNFTOKEN_BUY_SELL_MISMATCH
			}
		}

		// The two offers may not form a loop: a broker may not sell the token to
		// its current owner.
		if buyOffer.Owner == sellOffer.Owner {
			return ter.TecCANT_ACCEPT_OWN_NFTOKEN_OFFER
		}

		// Sell amount must not exceed buy amount.
		if buyIsXRP {
			if sellOffer.Amount > buyOffer.Amount {
				return ter.TecINSUFFICIENT_PAYMENT
			}
		} else {
			buyAmount, err := offerIOUToAmount(buyOffer)
			if err != nil {
				return ter.TecINTERNAL
			}
			sellAmount, err := offerIOUToAmount(sellOffer)
			if err != nil {
				return ter.TecINTERNAL
			}
			if sellAmount.Compare(buyAmount) > 0 {
				return ter.TecINSUFFICIENT_PAYMENT
			}
		}

		// A specified destination must be whoever is submitting the tx.
		if buyOffer.HasDestination && buyOffer.Destination != accountID {
			return ter.TecNO_PERMISSION
		}
		if sellOffer.HasDestination && sellOffer.Destination != accountID {
			return ter.TecNO_PERMISSION
		}

		if n.NFTokenBrokerFee != nil {
			brokerFeeIsXRP := n.NFTokenBrokerFee.Currency == ""
			if brokerFeeIsXRP != buyIsXRP {
				return ter.TecNFTOKEN_BUY_SELL_MISMATCH
			}

			if buyIsXRP {
				brokerFee := uint64(n.NFTokenBrokerFee.Drops())
				if brokerFee >= buyOffer.Amount {
					return ter.TecINSUFFICIENT_PAYMENT
				}
				if sellOffer.Amount > buyOffer.Amount-brokerFee {
					return ter.TecINSUFFICIENT_PAYMENT
				}
			} else {
				brokerFeeIOU := *n.NFTokenBrokerFee
				buyAmount, err := offerIOUToAmount(buyOffer)
				if err != nil {
					return ter.TecINTERNAL
				}
				if keylet.CurrencyBytes(brokerFeeIOU.Currency) != keylet.CurrencyBytes(buyAmount.Currency) ||
					brokerFeeIOU.Issuer != buyAmount.Issuer {
					return ter.TecNFTOKEN_BUY_SELL_MISMATCH
				}
				brokerFeeIOU.Currency = buyAmount.Currency
				sellAmount, err := offerIOUToAmount(sellOffer)
				if err != nil {
					return ter.TecINTERNAL
				}
				if brokerFeeIOU.Compare(buyAmount) >= 0 {
					return ter.TecINSUFFICIENT_PAYMENT
				}
				remainder, _ := buyAmount.SubWithNumberContext(
					brokerFeeIOU,
					config.NumberContext(),
					state.RoundToNearest,
				)
				if sellAmount.Compare(remainder) > 0 {
					return ter.TecINSUFFICIENT_PAYMENT
				}
			}

			// Broker trustline authorization + deep freeze check (fixEnforceNFTokenTrustlineV2)
			if !n.NFTokenBrokerFee.IsNative() && rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
				brokerFeeIssuerID, err := state.DecodeAccountID(n.NFTokenBrokerFee.Issuer)
				if err == nil {
					if r := checkNFTTrustlineAuthorized(view, accountID, n.NFTokenBrokerFee.Currency, brokerFeeIssuerID); r != ter.TesSUCCESS {
						return r
					}
					// Reference: rippled NFTokenAcceptOffer.cpp preclaim lines 176-182
					if r := checkNFTTrustlineDeepFrozen(view, accountID, n.NFTokenBrokerFee.Currency, brokerFeeIssuerID, rules); r != ter.TesSUCCESS {
						return r
					}
				}
			}
		}
	}

	// --- Step 3: Buy offer individual checks ---
	// Reference: rippled NFTokenAcceptOffer.cpp preclaim lines 187-263
	if buyOffer != nil {
		// Type check
		if buyOffer.Flags&lsfSellNFToken != 0 {
			return ter.TecNFTOKEN_OFFER_TYPE_MISMATCH
		}

		// Cannot accept your own offer
		if buyOffer.Owner == accountID {
			return ter.TecCANT_ACCEPT_OWN_NFTOKEN_OFFER
		}

		// Ownership check (non-brokered only)
		if sellOffer == nil {
			if _, _, _, found := findToken(view, accountID, buyOffer.NFTokenID); !found {
				return ter.TecNO_PERMISSION
			}
		}

		// Destination check (non-brokered only)
		if sellOffer == nil {
			if buyOffer.HasDestination && buyOffer.Destination != accountID {
				return ter.TecNO_PERMISSION
			}
		}

		// The buyer's funds are read before the fee is charged: a delegate or
		// sponsor paying the fee may be the buy-offer owner.
		needed, err := offerIOUToAmount(buyOffer)
		if err != nil {
			return ter.TecINTERNAL
		}
		funds := mptutil.AccountFunds(view, buyOffer.Owner, needed, true, config.Fees())
		if funds.Compare(needed) < 0 {
			return ter.TecINSUFFICIENT_FUNDS
		}

		// Trust line authorization checks (fixEnforceNFTokenTrustlineV2)
		if buyOffer.AmountIOU != nil && rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
			currency := buyOffer.AmountIOU.Currency
			issuerID := buyOffer.AmountIOU.Issuer
			if r := checkNFTTrustlineAuthorized(view, buyOffer.Owner, currency, issuerID); r != ter.TesSUCCESS {
				return r
			}
			// Direct buy offer: seller (acceptor) must be authorized + deep freeze check
			if sellOffer == nil {
				if r := checkNFTTrustlineAuthorized(view, accountID, currency, issuerID); r != ter.TesSUCCESS {
					return r
				}
				// Reference: rippled NFTokenAcceptOffer.cpp preclaim lines 255-261
				if r := checkNFTTrustlineDeepFrozen(view, accountID, currency, issuerID, rules); r != ter.TesSUCCESS {
					return r
				}
			}
		}
	}

	// --- Step 4: Sell offer individual checks ---
	// Reference: rippled NFTokenAcceptOffer.cpp preclaim lines 266-355
	if sellOffer != nil {
		// Type check
		if sellOffer.Flags&lsfSellNFToken == 0 {
			return ter.TecNFTOKEN_OFFER_TYPE_MISMATCH
		}

		// Cannot accept your own offer
		if sellOffer.Owner == accountID {
			return ter.TecCANT_ACCEPT_OWN_NFTOKEN_OFFER
		}

		// Seller must own the token
		if _, _, _, found := findToken(view, sellOffer.Owner, sellOffer.NFTokenID); !found {
			return ter.TecNO_PERMISSION
		}

		// Destination check (non-brokered only)
		if buyOffer == nil {
			if sellOffer.HasDestination && sellOffer.Destination != accountID {
				return ter.TecNO_PERMISSION
			}
		}

		if buyOffer == nil {
			needed, err := offerIOUToAmount(sellOffer)
			if err != nil {
				return ter.TecINTERNAL
			}
			funds := mptutil.AccountFunds(view, accountID, needed, true, config.Fees())
			if funds.Compare(needed) < 0 {
				return ter.TecINSUFFICIENT_FUNDS
			}
		}

		// Trust line authorization checks (fixEnforceNFTokenTrustlineV2)
		if sellOffer.AmountIOU != nil && rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
			currency := sellOffer.AmountIOU.Currency
			issuerID := sellOffer.AmountIOU.Issuer
			if r := checkNFTTrustlineAuthorized(view, sellOffer.Owner, currency, issuerID); r != ter.TesSUCCESS {
				return r
			}
			if buyOffer == nil {
				if r := checkNFTTrustlineAuthorized(view, accountID, currency, issuerID); r != ter.TesSUCCESS {
					return r
				}
			}
		}

		// Deep freeze check on sell offer owner (outside fixEnforceNFTokenTrustlineV2 gate)
		// Reference: rippled NFTokenAcceptOffer.cpp preclaim lines 350-353
		if sellOffer.AmountIOU != nil {
			currency := sellOffer.AmountIOU.Currency
			issuerID := sellOffer.AmountIOU.Issuer
			if r := checkNFTTrustlineDeepFrozen(view, sellOffer.Owner, currency, issuerID, rules); r != ter.TesSUCCESS {
				return r
			}
		}
	}

	offer := buyOffer
	if offer == nil {
		offer = sellOffer
	}
	if offer == nil {
		return ter.TecINTERNAL
	}
	amount := offer.AmountIOU
	if amount == nil || getNFTTransferFee(offer.NFTokenID) == 0 {
		return ter.TesSUCCESS
	}
	minter := getNFTIssuer(offer.NFTokenID)
	if rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustline) &&
		getNFTFlagsFromID(offer.NFTokenID)&NFTokenFlagTrustLine == 0 && minter != amount.Issuer {
		line, _ := view.Read(keylet.Line(minter, amount.Issuer, amount.Currency))
		if line == nil {
			return ter.TecNO_LINE
		}
	}
	if rules.Enabled(amendment.FeatureFixEnforceNFTokenTrustlineV2) {
		if result := checkNFTTrustlineAuthorized(view, minter, amount.Currency, amount.Issuer); result != ter.TesSUCCESS {
			return result
		}
		return checkNFTTrustlineDeepFrozen(view, minter, amount.Currency, amount.Issuer, rules)
	}
	return ter.TesSUCCESS
}

func (n *NFTokenAcceptOffer) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("nftoken accept offer apply",
		"account", n.Account,
		"buyOffer", n.NFTokenBuyOffer,
		"sellOffer", n.NFTokenSellOffer,
		"brokerFee", n.NFTokenBrokerFee,
	)

	accountID := ctx.AccountID

	buyOffer, buyOfferKey, buyOfferExpired, result := loadAcceptOffer(ctx.View, n.NFTokenBuyOffer, ctx.Config.ParentCloseTime, ctx.Rules())
	if result != ter.TesSUCCESS {
		return result
	}
	sellOffer, sellOfferKey, sellOfferExpired, result := loadAcceptOffer(ctx.View, n.NFTokenSellOffer, ctx.Config.ParentCloseTime, ctx.Rules())
	if result != ter.TesSUCCESS {
		return result
	}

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
		return n.executeBrokeredMode(ctx, accountID, buyOffer, sellOffer, buyOfferKey, sellOfferKey)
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
