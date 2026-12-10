package nftoken

import (
	"encoding/hex"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// NFTokenBurn burns an NFToken.
type NFTokenBurn struct {
	tx.BaseTx

	// NFTokenID is the ID of the token to burn (required)
	NFTokenID string `json:"NFTokenID" xrpl:"NFTokenID"`

	// Owner is the owner of the token (optional, for authorized burns)
	Owner string `json:"Owner,omitempty" xrpl:"Owner,omitempty"`
}

// NewNFTokenBurn creates a new NFTokenBurn transaction
func NewNFTokenBurn(account, nftokenID string) *NFTokenBurn {
	return &NFTokenBurn{
		BaseTx:    *tx.NewBaseTx(tx.TypeNFTokenBurn, account),
		NFTokenID: nftokenID,
	}
}

func (n *NFTokenBurn) TxType() tx.Type {
	return tx.TypeNFTokenBurn
}

// Reference: rippled NFTokenBurn.cpp preflight
// GetFlagsMask adopts the engine FlagsMasker seam. NFTokenBurn defines no
// type-specific flags, so it uses the base universal mask, checked at preflight0.
func (n *NFTokenBurn) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (n *NFTokenBurn) Validate() error {
	if err := n.BaseTx.Validate(); err != nil {
		return err
	}

	if n.NFTokenID == "" {
		return ter.Errorf(ter.TemMALFORMED, "NFTokenID is required")
	}

	return nil
}

func (n *NFTokenBurn) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(n)
}

func (n *NFTokenBurn) RequiredAmendments() [][32]byte {
	return nil
}

func (n *NFTokenBurn) tokenID() ([32]byte, error) {
	tokenIDBytes, err := hex.DecodeString(n.NFTokenID)
	if err != nil || len(tokenIDBytes) != 32 {
		return [32]byte{}, ter.Errorf(ter.TemINVALID, "invalid NFTokenID")
	}

	var tokenID [32]byte
	copy(tokenID[:], tokenIDBytes)
	return tokenID, nil
}

func (n *NFTokenBurn) ownerID(accountID [20]byte) ([20]byte, error) {
	if n.FieldPresent("Owner", n.Owner != "") {
		return tx.DecodeAccountIDField(n.Owner, true)
	}
	return accountID, nil
}

func (n *NFTokenBurn) preclaim(
	view tx.ReadOnlyLedgerView,
	accountID [20]byte,
	tokenID [32]byte,
) ([20]byte, ter.Result) {
	ownerID, err := n.ownerID(accountID)
	if err != nil {
		return [20]byte{}, ter.TemINVALID
	}

	// Find the NFToken using proper page traversal
	if _, _, _, found := findToken(view, ownerID, tokenID); !found {
		return ownerID, ter.TecNO_ENTRY
	}

	// Verify burn authorization before any other preclaim check. The owner can
	// always burn its token; the issuer (or the issuer's authorized minter) may
	// burn only a token marked burnable.
	// Reference: rippled NFTokenBurn.cpp preclaim — authorization precedes the
	// offer-count check.
	if ownerID != accountID {
		nftFlags := getNFTFlagsFromID(tokenID)
		if nftFlags&NFTokenFlagBurnable == 0 {
			return ownerID, ter.TecNO_PERMISSION
		}

		issuerID := getNFTIssuer(tokenID)
		if issuerID != accountID {
			issuerKey := keylet.Account(issuerID)
			issuerData, err := view.Read(issuerKey)
			if err != nil {
				return ownerID, ter.TefINTERNAL
			}
			// A missing issuer account cannot designate a minter, so the burn
			// proceeds; only an existing issuer's minter restriction applies.
			if issuerData != nil {
				issuerAccount, err := state.ParseAccountRoot(issuerData)
				if err != nil {
					return ownerID, ter.TefINTERNAL
				}
				if issuerAccount.NFTokenMinter != n.Account {
					return ownerID, ter.TecNO_PERMISSION
				}
			}
		}
	}
	return ownerID, ter.TesSUCCESS
}

func (n *NFTokenBurn) Preclaim(view tx.ReadOnlyLedgerView, _ tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(n.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	tokenID, err := n.tokenID()
	if err != nil {
		return ter.TemINVALID
	}
	_, result := n.preclaim(view, accountID, tokenID)
	return result
}

// Reference: rippled NFTokenBurn.cpp doApply
func (n *NFTokenBurn) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("nftoken burn apply",
		"account", n.Account,
		"tokenID", n.NFTokenID,
	)

	accountID := ctx.AccountID
	tokenID, err := n.tokenID()
	if err != nil {
		return ter.TemINVALID
	}
	ownerID, result := n.preclaim(ctx.View, accountID, tokenID)
	if result != ter.TesSUCCESS {
		if result == ter.TecNO_ENTRY {
			ctx.Log.Warn("nftoken burn: token not found",
				"tokenID", n.NFTokenID,
			)
		}
		return result
	}

	// Remove the token using proper page management (handles merging)
	fixPageLinks := ctx.Rules().Enabled(amendment.FeatureFixNFTokenPageLinks)
	result, pagesRemoved := removeToken(ctx.View, ownerID, tokenID, fixPageLinks)
	if result != ter.TesSUCCESS {
		return result
	}

	if ownerID != accountID {
		ownerKey := keylet.Account(ownerID)
		ownerData, err := ctx.View.Read(ownerKey)
		if err != nil || ownerData == nil {
			return ter.TefINTERNAL
		}
		ownerAccount, err := state.ParseAccountRoot(ownerData)
		if err != nil {
			return ter.TefINTERNAL
		}
		ownerAccount.OwnerCount = clampedSub(ownerAccount.OwnerCount, pagesRemoved)
		if result := ctx.UpdateAccountRoot(ownerID, ownerAccount); result != ter.TesSUCCESS {
			return result
		}
	} else {
		ctx.Account.OwnerCount = clampedSub(ctx.Account.OwnerCount, pagesRemoved)
	}

	// Update BurnedNFTokens on the issuer
	// When issuer == sender, modify ctx.Account directly (engine writes it back).
	// Otherwise, read/update via view.
	issuerID := getNFTIssuer(tokenID)
	if issuerID == ctx.AccountID {
		ctx.Account.BurnedNFTokens++
	} else {
		issuerKey := keylet.Account(issuerID)
		issuerData, err := ctx.View.Read(issuerKey)
		if err == nil {
			issuerAccount, err := state.ParseAccountRoot(issuerData)
			if err == nil {
				issuerAccount.BurnedNFTokens++
				issuerUpdatedData, err := state.SerializeAccountRoot(issuerAccount)
				if err == nil {
					ctx.View.Update(issuerKey, issuerUpdatedData)
				}
			}
		}
	}

	// Delete up to 500 offers in total, prioritizing sell offers (typically
	// fewer) so the sell directory is cleaned up first.
	// Reference: rippled NFTokenBurn.cpp doApply.
	r1, res := deleteNFTokenOffers(tokenID, true, maxDeletableTokenOfferEntries, ctx.View, ctx.AccountID)
	if res != ter.TesSUCCESS {
		return res
	}
	remaining := maxDeletableTokenOfferEntries - r1.TotalDeleted
	r2, res := deleteNFTokenOffers(tokenID, false, remaining, ctx.View, ctx.AccountID)
	if res != ter.TesSUCCESS {
		return res
	}
	selfDeleted := r1.SelfDeleted + r2.SelfDeleted

	// Adjust ctx.Account for offers owned by the burner
	// (view changes to ctx.Account are overwritten by the engine)
	ctx.Account.OwnerCount = clampedSub(ctx.Account.OwnerCount, selfDeleted)

	return ter.TesSUCCESS
}
