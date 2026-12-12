package nftoken

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// NFTokenModify modifies an existing NFToken.
type NFTokenModify struct {
	tx.BaseTx

	// NFTokenID is the ID of the token to modify (required)
	NFTokenID string `json:"NFTokenID" xrpl:"NFTokenID"`

	// Owner is the owner of the token (optional)
	Owner string `json:"Owner,omitempty" xrpl:"Owner,omitempty"`

	// URI is the new URI for the token (optional)
	URI string `json:"URI,omitempty" xrpl:"URI,omitempty"`
}

// NewNFTokenModify creates a new NFTokenModify transaction
func NewNFTokenModify(account, nftokenID string) *NFTokenModify {
	return &NFTokenModify{
		BaseTx:    *tx.NewBaseTx(tx.TypeNFTokenModify, account),
		NFTokenID: nftokenID,
	}
}

func (n *NFTokenModify) TxType() tx.Type {
	return tx.TypeNFTokenModify
}

// Reference: rippled NFTokenModify.cpp preflight
// GetFlagsMask adopts the engine FlagsMasker seam. NFTokenModify defines no
// type-specific flags, so it uses the base universal mask, checked at preflight0.
func (n *NFTokenModify) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (n *NFTokenModify) Validate() error {
	if err := n.BaseTx.Validate(); err != nil {
		return err
	}

	if n.NFTokenID == "" {
		return ter.Errorf(ter.TemMALFORMED, "NFTokenID is required")
	}

	// Owner cannot be the same as Account
	// Reference: rippled NFTokenModify.cpp:41 - if (auto owner = ctx.tx[~sfOwner]; owner == ctx.tx[sfAccount])
	if n.Owner != "" && n.Owner == n.Account {
		return ter.Errorf(ter.TemMALFORMED, "Owner cannot be the same as Account")
	}

	// URI validation: if present, must not be empty and not exceed maxTokenURILength
	// Reference: rippled NFTokenModify.cpp:44-47 - if (auto uri = ctx.tx[~sfURI])
	if n.URI != "" || n.HasField("URI") {
		// URI in transactions is hex-encoded, so actual byte length is len/2
		uriBytes := len(n.URI) / 2
		if uriBytes == 0 {
			return ter.Errorf(ter.TemMALFORMED, "URI cannot be empty")
		}
		if uriBytes > maxTokenURILength {
			return ter.Errorf(ter.TemMALFORMED, "URI too long")
		}
	}

	return nil
}

func (n *NFTokenModify) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(n)
}

// Reference: rippled NFTokenModify.cpp — gated on DynamicNFT.
func (n *NFTokenModify) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeatureDynamicNFT}
}

func (n *NFTokenModify) preclaim(
	view tx.ReadOnlyLedgerView,
	accountID [20]byte,
	tokenID [32]byte,
	ownerID [20]byte,
) ter.Result {
	// --- Preclaim checks ---

	// Verify the token exists
	// Reference: rippled NFTokenModify.cpp preclaim:60
	if _, _, _, found := findToken(view, ownerID, tokenID); !found {
		return ter.TecNO_ENTRY
	}

	// Reference: rippled NFTokenModify.cpp preclaim:64
	if getNFTFlagsFromID(tokenID)&NFTokenFlagMutable == 0 {
		return ter.TecNO_PERMISSION
	}

	// Verify permissions: account must be the issuer or the issuer's authorized minter
	// Reference: rippled NFTokenModify.cpp preclaim:68-76
	issuerID := getNFTIssuer(tokenID)
	if issuerID != accountID {
		issuerKey := keylet.Account(issuerID)
		issuerData, err := view.Read(issuerKey)
		if err != nil || issuerData == nil {
			return ter.TecINTERNAL
		}
		issuerAccount, err := state.ParseAccountRoot(issuerData)
		if err != nil {
			return ter.TecINTERNAL
		}
		if issuerAccount.NFTokenMinter != n.Account {
			return ter.TecNO_PERMISSION
		}
	}
	return ter.TesSUCCESS
}

func (n *NFTokenModify) Preclaim(view tx.ReadOnlyLedgerView, _ tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(n.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	tokenID, ownerID, err := resolveTokenAndOwner(&n.BaseTx, n.NFTokenID, n.Owner, accountID)
	if err != nil {
		return ter.TemINVALID
	}
	return n.preclaim(view, accountID, tokenID, ownerID)
}

// Reference: rippled NFTokenModify.cpp doApply
func (n *NFTokenModify) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("nftoken modify apply",
		"account", n.Account,
		"tokenID", n.NFTokenID,
	)

	accountID := ctx.AccountID
	tokenID, ownerID, err := resolveTokenAndOwner(&n.BaseTx, n.NFTokenID, n.Owner, accountID)
	if err != nil {
		return ter.TemINVALID
	}
	if ctx.PreclaimView == nil {
		if result := n.preclaim(ctx.View, accountID, tokenID, ownerID); result != ter.TesSUCCESS {
			return result
		}
	}

	// --- doApply: changeTokenURI ---
	// Reference: rippled NFTokenUtils.cpp changeTokenURI

	// Locate the page containing the token
	kl, page, locateErr := locatePage(ctx.View, ownerID, tokenID)
	if locateErr != nil || page == nil {
		return ter.TecINTERNAL
	}

	// Find the token in the page
	tokenIdx := -1
	for i, t := range page.NFTokens {
		if t.NFTokenID == tokenID {
			tokenIdx = i
			break
		}
	}
	if tokenIdx == -1 {
		return ter.TecINTERNAL
	}

	// Reference: rippled NFTokenModify.cpp doApply:88 — ctx_.tx[~sfURI]
	// If URI is present in the tx, set it on the token.
	// If URI is absent, remove the existing URI from the token.
	if n.HasField("URI") || n.URI != "" {
		// URI is present — set it
		page.NFTokens[tokenIdx].URI = n.URI
		page.NFTokens[tokenIdx].HasURI = true
	} else {
		// URI is absent — remove it
		page.NFTokens[tokenIdx].URI = ""
		page.NFTokens[tokenIdx].HasURI = false
	}

	// Serialize and update the page
	pageBytes, err := serializeNFTokenPage(page)
	if err != nil {
		return ter.TecINTERNAL
	}
	if err := ctx.View.Update(kl, pageBytes); err != nil {
		return ter.TecINTERNAL
	}

	return ter.TesSUCCESS
}
