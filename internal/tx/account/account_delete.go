package account

import (
	"errors"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/credential"
	"github.com/LeJamon/go-xrpl/internal/tx/delegate"
	"github.com/LeJamon/go-xrpl/internal/tx/oracle"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

type AccountDelete struct {
	tx.BaseTx
	Destination    string   `json:"Destination" xrpl:"Destination"`
	DestinationTag *uint32  `json:"DestinationTag,omitempty" xrpl:"DestinationTag,omitempty"`
	CredentialIDs  []string `json:"CredentialIDs,omitempty" xrpl:"CredentialIDs,omitempty"`
}

func NewAccountDelete(account, destination string) *AccountDelete {
	return &AccountDelete{BaseTx: *tx.NewBaseTx(tx.TypeAccountDelete, account), Destination: destination}
}

func (a *AccountDelete) TxType() tx.Type { return tx.TypeAccountDelete }

func (a *AccountDelete) RequiredAmendments() [][32]byte {
	return nil
}

// GetFlagsMask adopts the engine FlagsMasker seam. AccountDelete defines no
// type-specific flags, so it uses the base universal mask.
// Reference: rippled Transactor.cpp getFlagsMask() = tfUniversalMask.
func (a *AccountDelete) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (a *AccountDelete) credentialIDsPresent() bool {
	return a.CredentialIDs != nil || a.GetCommon().HasField("CredentialIDs")
}

// CheckExtraFeatures gates CredentialIDs behind featureCredentials. rippled runs
// this in checkExtraFeatures — before preflight1 and DeleteAccount::preflight —
// so the temDISABLED wins over temDST_IS_SRC, the credential shape check, and
// every ledger-state TER.
// Reference: rippled DeleteAccount.cpp checkExtraFeatures().
func (a *AccountDelete) CheckExtraFeatures(rules *amendment.Rules) error {
	if a.credentialIDsPresent() && !rules.Enabled(amendment.FeatureCredentials) {
		return ter.Errorf(ter.TemDISABLED, "CredentialIDs requires the Credentials amendment")
	}
	return nil
}

func (a *AccountDelete) hasDestination() bool {
	return a.FieldPresent("Destination", a.Destination != "")
}

func (a *AccountDelete) Validate() error {
	return a.validate(nil)
}

func (a *AccountDelete) PreflightWithRules(rules *amendment.Rules) error {
	return a.validate(rules)
}

func (a *AccountDelete) validate(rules *amendment.Rules) error {
	if err := a.BaseTx.Validate(); err != nil {
		return err
	}
	if !a.hasDestination() {
		return tx.CheckDestRequired(a.Destination)
	}
	if a.Account == a.Destination {
		return ter.Errorf(ter.TemDST_IS_SRC, "cannot delete account to self")
	}
	if err := credential.CheckFieldsWithRules(a.CredentialIDs, a.credentialIDsPresent(), "Duplicate credential ID", rules); err != nil {
		return err
	}
	return nil
}

func (a *AccountDelete) CalculateBaseFee(_ tx.ReadOnlyLedgerView, config tx.EngineConfig) (uint64, error) {
	increment := config.Fees().Increment
	if increment <= 0 {
		return 0, nil
	}
	return uint64(increment), nil
}

func (a *AccountDelete) Flatten() (map[string]any, error) { return tx.ReflectFlatten(a) }

func (a *AccountDelete) destinationAccount(view tx.ReadOnlyLedgerView) (*state.AccountRoot, [20]byte, ter.Result) {
	destID, err := tx.DecodeAccountIDField(a.Destination, a.hasDestination())
	if err != nil {
		return nil, destID, ter.TemINVALID
	}
	destination, err := tx.ReadAccountRoot(view, destID)
	if err != nil {
		return nil, destID, ter.TefINTERNAL
	}
	if destination == nil {
		return nil, destID, ter.TecNO_DST
	}
	return destination, destID, ter.TesSUCCESS
}

func (a *AccountDelete) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(a.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	destAccount, destID, result := a.destinationAccount(view)
	if result != ter.TesSUCCESS {
		return result
	}
	rules := config.RequireRules()
	if (destAccount.Flags&state.LsfRequireDestTag) != 0 && a.DestinationTag == nil {
		return ter.TecDST_TAG_NEEDED
	}
	if a.credentialIDsPresent() && rules.Enabled(amendment.FeatureCredentials) {
		if result := credential.ValidCredentials(view, accountID, a.CredentialIDs, rules); result != ter.TesSUCCESS {
			return result
		}
	}
	if !a.credentialIDsPresent() && destAccount.Flags&state.LsfDepositAuth != 0 {
		exists, err := view.Exists(keylet.DepositPreauth(destID, accountID))
		if err != nil {
			return ter.TefINTERNAL
		}
		if !exists {
			return ter.TecNO_PERMISSION
		}
	}
	account, err := tx.ReadAccountRoot(view, accountID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if account == nil {
		return ter.TerNO_ACCOUNT
	}
	// NFToken obligations check — must come BEFORE the sequence too-soon check
	// to match rippled's DeleteAccount::preclaim() order.
	if rules.Enabled(amendment.FeatureNonFungibleTokensV1) {
		if account.MintedNFTokens != account.BurnedNFTokens {
			return ter.TecHAS_OBLIGATIONS
		}
		first := keylet.NFTokenPageMin(accountID)
		last := keylet.NFTokenPageMax(accountID)
		succKey, data, found, err := view.Succ(first.Key)
		if err != nil {
			return ter.TefINTERNAL
		}
		if found && keyLessEqual(succKey, last.Key) {
			entryType, err := state.DecodeType(data)
			if err != nil {
				return ter.TefBAD_LEDGER
			}
			if entryType == entry.TypeNFTokenPage {
				return ter.TecHAS_OBLIGATIONS
			}
		}
	}
	if rules.Enabled(amendment.FeatureSponsor) {
		if account.HasSponsor {
			sponsorID, err := state.DecodeAccountID(account.Sponsor)
			if err != nil {
				return ter.TefBAD_LEDGER
			}
			if destID != sponsorID {
				return ter.TecNO_SPONSOR_PERMISSION
			}
		}
		if account.SponsoringOwnerCount != 0 || account.SponsoringAccountCount != 0 {
			return ter.TecHAS_OBLIGATIONS
		}
	}
	const seqDelta uint32 = 255
	if account.Sequence+seqDelta > config.LedgerSequence {
		return ter.TecTOO_SOON
	}
	firstNFTSeq := uint32(0)
	if account.HasFirstNFTSeq {
		firstNFTSeq = account.FirstNFTokenSequence
	}
	if firstNFTSeq+account.MintedNFTokens+seqDelta > config.LedgerSequence {
		return ter.TecTOO_SOON
	}
	const maxDeletableDirEntries = 1000
	ownerDirKey := keylet.OwnerDir(accountID)
	deletableCount := 0
	if err := state.DirForEach(view, ownerDirKey, func(itemKey [32]byte) error {
		data, err := view.Read(keylet.Keylet{Key: itemKey})
		if err != nil || data == nil {
			return ter.Errorf(ter.TefBAD_LEDGER, "owner directory entry is missing")
		}
		et, err := state.DecodeType(data)
		if err != nil || nonObligationDeleter(et) == nil {
			return ter.Errorf(ter.TecHAS_OBLIGATIONS, "owner directory entry cannot be deleted")
		}
		deletableCount++
		if deletableCount > maxDeletableDirEntries {
			return ter.Errorf(ter.TefTOO_BIG, "too many owner directory entries")
		}
		return nil
	}); err != nil {
		if resultErr, ok := ter.AsResultError(err); ok {
			return resultErr.Code
		}
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

func (a *AccountDelete) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("account delete apply",
		"account", a.Account,
		"destination", a.Destination,
	)

	if ctx.PreclaimView == nil {
		if result := a.Preclaim(ctx.View, ctx.Config); result != ter.TesSUCCESS {
			return result
		}
	}
	rules := ctx.Rules()
	destAccount, destID, result := a.destinationAccount(ctx.View)
	if result != ter.TesSUCCESS {
		return result
	}
	ownerDirKey := keylet.OwnerDir(ctx.AccountID)
	destKey := keylet.Account(destID)
	if a.credentialIDsPresent() {
		if r := credential.VerifyDepositPreauth(ctx, a.CredentialIDs, ctx.AccountID, destID, destAccount); r != ter.TesSUCCESS {
			return r
		}
	}
	var entryKeys [][32]byte
	if err := state.DirForEach(ctx.View, ownerDirKey, func(itemKey [32]byte) error {
		entryKeys = append(entryKeys, itemKey)
		return nil
	}); err != nil {
		return ter.TefINTERNAL
	}
	for _, itemKey := range entryKeys {
		ik := keylet.Keylet{Key: itemKey}
		data, err := ctx.View.Read(ik)
		if err != nil || data == nil {
			return ter.TefBAD_LEDGER
		}
		et, err := state.DecodeType(data)
		if err != nil {
			return ter.TecHAS_OBLIGATIONS
		}
		deleter := nonObligationDeleter(et)
		if deleter == nil {
			return ter.TecHAS_OBLIGATIONS
		}
		if r := deleter(ctx, ownerDirKey, ik, data); r != ter.TesSUCCESS {
			return r
		}
	}
	destData, err := ctx.View.Read(destKey)
	if err != nil {
		ctx.Log.Error("account delete: failed to re-read destination account")
		return ter.TefINTERNAL
	}
	destAccount, err = state.ParseAccountRoot(destData)
	if err != nil {
		ctx.Log.Error("account delete: failed to parse destination account")
		return ter.TefINTERNAL
	}
	sourceBalance := ctx.Account.Balance
	destAccount.Balance += sourceBalance
	ctx.Account.Balance -= sourceBalance
	if rules.Enabled(amendment.FeatureSponsor) && ctx.Account.HasSponsor {
		if destAccount.SponsoringAccountCount == 0 {
			return ter.TefINTERNAL
		}
		destAccount.SponsoringAccountCount--
		ctx.Account.Sponsor = ""
		ctx.Account.HasSponsor = false
	}
	// Record the transferred balance as the delivered amount, matching rippled's
	// ctx_.deliver(mSourceBalance) in DeleteAccount::doApply — it is emitted in
	// the metadata (sfDeliveredAmount) for every successful AccountDelete.
	xrpDelivered := tx.NewXRPAmount(int64(sourceBalance))
	ctx.Metadata.DeliveredAmount = &xrpDelivered
	dirExists, err := ctx.View.Exists(ownerDirKey)
	if err != nil {
		return ctx.Internal("AccountDelete.OwnerDirExists", err)
	}
	if dirExists {
		deleted, err := state.EmptyDirDelete(ctx.View, ownerDirKey)
		if errors.Is(err, state.ErrMalformedDirectory) {
			return ter.TefEXCEPTION
		}
		if err != nil {
			return ctx.Internal("AccountDelete.EmptyOwnerDirDelete", err)
		}
		if !deleted {
			return ter.TecHAS_OBLIGATIONS
		}
	}
	if sourceBalance > 0 && (destAccount.Flags&state.LsfPasswordSpent) != 0 {
		destAccount.Flags &^= state.LsfPasswordSpent
	}
	if r := ctx.UpdateAccountRoot(destID, destAccount); r != ter.TesSUCCESS {
		return r
	}
	if r := ctx.UpdateAccountRoot(ctx.AccountID, ctx.Account); r != ter.TesSUCCESS {
		return r
	}
	if err := ctx.View.Erase(keylet.Account(ctx.AccountID)); err != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

// entryDeleter removes one account-owned object during AccountDelete cleanup.
// It removes the object from every directory it lives in, erases the SLE and
// adjusts owner counts. Every directory-removal, parse or erase failure is
// reported uniformly as tefBAD_LEDGER, matching rippled's per-type deleters
// (offerDelete, removeTicketFromLedger, removeNFTokenOfferFromLedger, ...),
// all of which propagate ledger corruption as tef.
// Reference: rippled DeleteAccount.cpp nonObligationDeleter and its deleters.
type entryDeleter func(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result

// nonObligationDeleter returns the deleter for a non-obligation ledger entry
// type, or nil if the type is an obligation that blocks account deletion.
// Reference: rippled DeleteAccount.cpp nonObligationDeleter().
func nonObligationDeleter(t entry.Type) entryDeleter {
	switch t {
	case entry.TypeOffer:
		return deleteOffer
	case entry.TypeSignerList:
		return deleteSignerList
	case entry.TypeTicket:
		return deleteTicket
	case entry.TypeDepositPreauth:
		return deleteDepositPreauth
	case entry.TypeNFTokenOffer:
		return deleteNFTokenOffer
	case entry.TypeDID:
		return deleteDID
	case entry.TypeOracle:
		return deleteOracle
	case entry.TypeCredential:
		return deleteCredential
	case entry.TypeDelegate:
		return deleteDelegate
	default:
		return nil
	}
}

// removeFromDir removes itemKey from the directory page hinted at by hint,
// reporting both lookup errors and a not-found item as failure — a directory
// entry that cannot be removed is ledger corruption.
func removeFromDir(ctx *tx.ApplyContext, dir keylet.Keylet, hint uint64, itemKey [32]byte, keepRoot bool) bool {
	res, err := state.DirRemove(ctx.View, dir, hint, itemKey, keepRoot)
	return err == nil && res.Success
}

func deleteOffer(ctx *tx.ApplyContext, _ keylet.Keylet, ik keylet.Keylet, data []byte) ter.Result {
	offer, err := state.ParseLedgerOffer(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	removed, err := state.DeleteOffer(ctx.View, ik, offer)
	if err != nil || !removed {
		return ter.TefBAD_LEDGER
	}
	return tx.DecreaseOwnerCountFor(ctx, ctx.AccountID, offer.Sponsor, 1)
}

func deleteTicket(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result {
	ownerNode, err := state.GetOwnerNode(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if !removeFromDir(ctx, ownerDirKey, ownerNode, ik.Key, true) {
		return ter.TefBAD_LEDGER
	}
	if err := ctx.View.Erase(ik); err != nil {
		return ter.TefBAD_LEDGER
	}
	if ctx.Rules().Enabled(amendment.FeatureCosign) {
		var ticket entry.Ticket
		if err := ticket.Decode(data); err != nil {
			return ter.TefBAD_LEDGER
		}
		proposalKey := keylet.TransactionProposal(ctx.AccountID, ticket.TicketSequence)
		exists, err := ctx.View.Exists(proposalKey)
		if err != nil {
			return ter.TefBAD_LEDGER
		}
		if exists {
			if result := proposal.DeleteProposal(ctx.View, proposalKey); result != ter.TesSUCCESS {
				return result
			}
		}
	}
	decrementOwnerCount(ctx)
	if ctx.Account.TicketCount > 0 {
		ctx.Account.TicketCount--
	}
	return ter.TesSUCCESS
}

func deleteNFTokenOffer(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result {
	nftOffer, err := state.ParseNFTokenOffer(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if !removeFromDir(ctx, ownerDirKey, nftOffer.OwnerNode, ik.Key, false) {
		return ter.TefBAD_LEDGER
	}
	var tdk keylet.Keylet
	if nftOffer.Flags&entry.LsfSellNFToken != 0 {
		tdk = keylet.NFTSells(nftOffer.NFTokenID)
	} else {
		tdk = keylet.NFTBuys(nftOffer.NFTokenID)
	}
	if !removeFromDir(ctx, tdk, nftOffer.NFTokenOfferNode, ik.Key, false) {
		return ter.TefBAD_LEDGER
	}
	if err := ctx.View.Erase(ik); err != nil {
		return ter.TefBAD_LEDGER
	}
	decrementOwnerCount(ctx)
	return ter.TesSUCCESS
}

func deleteDepositPreauth(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result {
	pe, err := state.ParseDepositPreauth(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if !removeFromDir(ctx, ownerDirKey, pe.OwnerNode, ik.Key, false) {
		return ter.TefBAD_LEDGER
	}
	sponsorAddress, err := tx.LedgerEntrySponsor(data, "Sponsor")
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if err := tx.DecreaseOwnerCount(ctx.View, ctx.Account, sponsorAddress, 1); err != nil {
		return ter.TefBAD_LEDGER
	}
	if err := ctx.View.Erase(ik); err != nil {
		return ter.TefBAD_LEDGER
	}
	return ter.TesSUCCESS
}

func deleteDID(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result {
	dd, err := state.ParseDID(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if !removeFromDir(ctx, ownerDirKey, dd.OwnerNode, ik.Key, false) {
		return ter.TefBAD_LEDGER
	}
	if err := ctx.View.Erase(ik); err != nil {
		return ter.TefBAD_LEDGER
	}
	decrementOwnerCount(ctx)
	return ter.TesSUCCESS
}

func deleteSignerList(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result {
	signerList, err := state.ParseSignerList(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if !removeFromDir(ctx, ownerDirKey, signerList.OwnerNode, ik.Key, false) {
		return ter.TefBAD_LEDGER
	}
	// A post-MultiSignReserve list (lsfOneOwnerCount) costs a single owner unit;
	// a legacy list costs 2 plus one per signer entry.
	removeCount := uint32(1)
	if signerList.Flags&state.LsfOneOwnerCount == 0 {
		removeCount = 2 + uint32(len(signerList.SignerEntries))
	}
	sponsorAddress, err := tx.LedgerEntrySponsor(data, "Sponsor")
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if err := tx.DecreaseOwnerCount(ctx.View, ctx.Account, sponsorAddress, removeCount); err != nil {
		return ter.TefBAD_LEDGER
	}
	if err := ctx.View.Erase(ik); err != nil {
		return ter.TefBAD_LEDGER
	}
	return ter.TesSUCCESS
}

func deleteDelegate(ctx *tx.ApplyContext, _ keylet.Keylet, ik keylet.Keylet, data []byte) ter.Result {
	return delegate.DeleteDelegate(ctx, ik, data)
}

// deleteCredential and deleteOracle delegate to helpers that own their full
// deletion (directory removal, owner-count adjustment through the view, and
// erase), so the deleter only maps a non-nil error to tefBAD_LEDGER.
func deleteCredential(ctx *tx.ApplyContext, ownerDirKey, ik keylet.Keylet, data []byte) ter.Result {
	cred, err := credential.ParseCredentialEntry(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if result := ctx.UpdateAccountRoot(ctx.AccountID, ctx.Account); result != ter.TesSUCCESS {
		return result
	}
	return credential.DeleteSLE(ctx, ik, cred)
}

func deleteOracle(ctx *tx.ApplyContext, _ keylet.Keylet, ik keylet.Keylet, data []byte) ter.Result {
	od, err := state.ParseOracle(data)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if r := oracle.DeleteOracleFromView(ctx.View, ik, od, ctx.AccountID, &ctx.Account.OwnerCount); r != ter.TesSUCCESS {
		return ter.TefBAD_LEDGER
	}
	return ter.TesSUCCESS
}

func decrementOwnerCount(ctx *tx.ApplyContext) {
	decrementOwnerCountBy(ctx, 1)
}

func decrementOwnerCountBy(ctx *tx.ApplyContext, n uint32) {
	if ctx.Account.OwnerCount >= n {
		ctx.Account.OwnerCount -= n
	} else {
		ctx.Account.OwnerCount = 0
	}
}

func keyLessEqual(a, b [32]byte) bool {
	for i := range 32 {
		if a[i] < b[i] {
			return true
		}
		if a[i] > b[i] {
			return false
		}
	}
	return true
}
