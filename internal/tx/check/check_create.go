package check

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

type CheckCreate struct {
	tx.BaseTx

	// Destination is the account that can cash the check (required)
	Destination string `json:"Destination" xrpl:"Destination"`

	// SendMax is the maximum amount that can be debited from the sender (required)
	SendMax tx.Amount `json:"SendMax" xrpl:"SendMax,amount"`

	// DestinationTag is an arbitrary tag for the destination (optional)
	DestinationTag *uint32 `json:"DestinationTag,omitempty" xrpl:"DestinationTag,omitempty"`

	// Expiration is the time when the check expires (optional)
	Expiration *uint32 `json:"Expiration,omitempty" xrpl:"Expiration,omitempty"`

	// InvoiceID is a 256-bit hash for identifying this check (optional)
	InvoiceID string `json:"InvoiceID,omitempty" xrpl:"InvoiceID,omitempty"`
}

// NewCheckCreate creates a new CheckCreate transaction
func NewCheckCreate(account, destination string, sendMax tx.Amount) *CheckCreate {
	return &CheckCreate{
		BaseTx:      *tx.NewBaseTx(tx.TypeCheckCreate, account),
		Destination: destination,
		SendMax:     sendMax,
	}
}

func (c *CheckCreate) TxType() tx.Type {
	return tx.TypeCheckCreate
}

// Validate implements preflight validation matching rippled's CreateCheck::preflight().
// GetFlagsMask adopts the engine FlagsMasker seam. CreateCheck defines no
// type-specific flags, so it uses the base universal mask, checked at preflight0.
func (c *CheckCreate) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (c *CheckCreate) hasDestination() bool {
	return c.FieldPresent("Destination", c.Destination != "")
}

func (c *CheckCreate) Validate() error {
	if err := c.BaseTx.Validate(); err != nil {
		return err
	}

	if !c.hasDestination() {
		return tx.CheckDestRequired(c.Destination)
	}

	// Cannot create check to self
	// Reference: CreateCheck.cpp L47-52
	if c.Account == c.Destination {
		return ter.Errorf(ter.TemREDUNDANT, "cannot create check to self")
	}

	// SendMax must be positive
	// Reference: CreateCheck.cpp L55-61
	if !tx.IsLegalNetAmount(c.SendMax) || c.SendMax.Signum() <= 0 {
		return ter.Errorf(ter.TemBAD_AMOUNT, "SendMax must be positive")
	}

	if badMPTAsset(c.SendMax) {
		return ter.Errorf(ter.TemBAD_CURRENCY, "invalid MPT issuance")
	}

	// Cannot use bad currency (XRP as IOU or null currency)
	// Reference: CreateCheck.cpp L63-67
	if !c.SendMax.IsNative() && !c.SendMax.IsMPT() {
		if tx.IsBadCurrency(c.SendMax.Currency) || c.SendMax.Currency == "\x00\x00\x00" || c.SendMax.Currency == "" {
			return ter.Errorf(ter.TemBAD_CURRENCY, "invalid currency")
		}
	}

	// Expiration must not be zero if provided
	// Reference: CreateCheck.cpp L70-77
	if c.Expiration != nil && *c.Expiration == 0 {
		return ter.Errorf(ter.TemBAD_EXPIRATION, "expiration must not be zero")
	}

	return nil
}

func badMPTAsset(amount tx.Amount) bool {
	if !amount.IsMPT() {
		return false
	}
	id, err := mptutil.DecodeID(amount.MPTIssuanceID())
	return err != nil || mptutil.Issuer(id) == ([20]byte{})
}

func (c *CheckCreate) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(c)
}

func (c *CheckCreate) RequiredAmendments() [][32]byte {
	return nil
}

// CheckExtraFeatures gates an MPT-denominated SendMax on the MPTokensV2
// amendment, mirroring rippled CheckCreate::checkExtraFeatures. Runs before the
// common preflight, so an MPT SendMax without the amendment surfaces temDISABLED.
func (c *CheckCreate) CheckExtraFeatures(rules *amendment.Rules) error {
	if !rules.MPTokensV2Enabled() && c.SendMax.IsMPT() {
		return ter.Errorf(ter.TemDISABLED, "MPT SendMax requires MPTokensV2 amendment")
	}
	return nil
}

// Preclaim runs CheckCreate's ledger-aware checks, so a tecEXPIRED from an
// already expired check is deferred on a retry pass instead of being committed
// from Apply.
func (c *CheckCreate) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(c.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	destID, err := tx.DecodeAccountIDField(c.Destination, c.hasDestination())
	if err != nil {
		return ter.TemINVALID
	}
	destAccount, err := tx.ReadAccountRoot(view, destID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if destAccount == nil {
		return ter.TecNO_DST
	}
	if destAccount.Flags&state.LsfDisallowIncomingCheck != 0 || destAccount.IsPseudoAccount() {
		return ter.TecNO_PERMISSION
	}
	if destAccount.Flags&state.LsfRequireDestTag != 0 && c.DestinationTag == nil {
		return ter.TecDST_TAG_NEEDED
	}

	if c.SendMax.IsMPT() {
		mptID, err := mptutil.DecodeID(c.SendMax.MPTIssuanceID())
		if err != nil {
			return ter.TecOBJECT_NOT_FOUND
		}
		issuerID := mptutil.Issuer(mptID)

		for _, holderID := range [][20]byte{accountID, destID} {
			if holderID == issuerID {
				continue
			}
			if _, _, result := mptutil.ReadHolding(view, mptID, holderID); result != ter.TesSUCCESS && result != ter.TecNO_AUTH {
				return result
			}
		}
		if mptutil.IsGlobalFrozen(view, mptID) ||
			(accountID != issuerID && mptutil.IsFrozen(view, mptID, accountID)) ||
			(destID != issuerID && mptutil.IsFrozen(view, mptID, destID)) {
			return ter.TecLOCKED
		}
		if result := mptutil.CanTransfer(view, mptID, accountID, destID); result != ter.TesSUCCESS {
			return result
		}
	} else if !c.SendMax.IsNative() {
		issuerID, err := state.DecodeAccountID(c.SendMax.Issuer)
		if err != nil {
			return ter.TefINTERNAL
		}

		frozen, err := tx.IsIOUFrozen(view, accountID, issuerID, c.SendMax.Currency)
		if err != nil {
			return ter.TefINTERNAL
		}
		if frozen {
			return ter.TecFROZEN
		}

		// The destination may have frozen its own side of the line.
		frozen, err = tx.IsTrustlineFrozenBy(view, destID, issuerID, c.SendMax.Currency)
		if err != nil {
			return ter.TefINTERNAL
		}
		if frozen {
			return ter.TecFROZEN
		}
	}

	if tx.HasExpired(c.Expiration, config.ParentCloseTime) {
		return ter.TecEXPIRED
	}
	return ter.TesSUCCESS
}

func (c *CheckCreate) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("check create apply",
		"account", c.Account,
		"destination", c.Destination,
		"sendMax", c.SendMax,
	)

	destID, err := tx.DecodeAccountIDField(c.Destination, c.hasDestination())
	if err != nil {
		return ter.TemINVALID
	}

	// Reserve check: account must afford owner count + 1
	// Reference: CreateCheck.cpp L181-186
	if result := ctx.CheckReserveFor(ctx.AccountID, ctx.Account, ctx.PriorBalance(), 1, 0, ter.TecINSUFFICIENT_RESERVE); result != ter.TesSUCCESS {
		return result
	}

	// Create the check entry
	accountID := ctx.AccountID
	sequence := c.GetCommon().SeqProxy()

	checkKey := keylet.Check(accountID, sequence)

	// Build the check SLE and insert its initial (pre-directory) form; the
	// directory page fields are filled in and the entry re-serialized below.
	checkSLE := newCheckData(c, accountID, destID, sequence, c.SendMax)
	checkData, err := state.SerializeCheckFromData(checkSLE)
	if err != nil {
		return ctx.Internal("SerializeCheckFromData", err)
	}

	// Insert check
	if err := ctx.View.Insert(checkKey, checkData); err != nil {
		return ctx.Internal("insert check", err)
	}

	// Insert check into destination's owner directory (not self-send).
	// Reference: CreateCheck.cpp L213-228
	if destID != accountID {
		destDirKey := keylet.OwnerDir(destID)
		destResult, err := state.DirInsert(ctx.View, destDirKey, checkKey.Key, false, func(dir *state.DirectoryNode) {
			dir.Owner = destID
		})
		if err != nil {
			ctx.Log.Error("check create: destination directory full", "error", err)
			return ter.TecDIR_FULL
		}
		checkSLE.DestinationNode = destResult.Page
		checkSLE.HasDestNode = true
	}

	// Insert check into owner's owner directory.
	// Reference: CreateCheck.cpp L230-244
	ownerDirKey := keylet.OwnerDir(accountID)
	ownerResult, err := state.DirInsert(ctx.View, ownerDirKey, checkKey.Key, false, func(dir *state.DirectoryNode) {
		dir.Owner = accountID
	})
	if err != nil {
		ctx.Log.Error("check create: owner directory full", "error", err)
		return ter.TecDIR_FULL
	}
	checkSLE.OwnerNode = ownerResult.Page

	sponsorAddress, result := tx.IncreaseOwnerCount(ctx, accountID, ctx.Account, 1)
	if result != ter.TesSUCCESS {
		return result
	}

	// Re-serialize check with updated OwnerNode/DestinationNode
	updatedData, err := state.SerializeCheckFromData(checkSLE)
	if err != nil {
		return ctx.Internal("SerializeCheckFromData", err)
	}
	if sponsorAddress != "" {
		updatedData, err = tx.SetLedgerEntrySponsor(updatedData, "Sponsor", sponsorAddress)
		if err != nil {
			return ctx.Internal("set check sponsor", err)
		}
	}
	if err := ctx.View.Update(checkKey, updatedData); err != nil {
		return ctx.Internal("update check", err)
	}

	return ter.TesSUCCESS
}
