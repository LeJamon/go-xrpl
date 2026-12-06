// Package proposal implements the TransactionProposalCreate and
// TransactionProposalCancel transactions introduced by Cosign.
package proposal

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerfields "github.com/LeJamon/go-xrpl/ledger/entry"
)

// TransactionProposalCreate reserves a target account's Ticket for an
// unsigned transaction payload and collects the proposal owner's reserve.
type TransactionProposalCreate struct {
	tx.BaseTx
	ProposedTransaction map[string]any `json:"ProposedTransaction" xrpl:"ProposedTransaction"`
	Expiration          uint32         `json:"Expiration" xrpl:"Expiration"`
}

// NewTransactionProposalCreate constructs a proposal for a ticketed payload.
func NewTransactionProposalCreate(account string, proposed map[string]any, expiration uint32) *TransactionProposalCreate {
	return &TransactionProposalCreate{
		BaseTx:              *tx.NewBaseTx(tx.TypeTransactionProposalCreate, account),
		ProposedTransaction: proposed,
		Expiration:          expiration,
	}
}

func (p *TransactionProposalCreate) TxType() tx.Type { return tx.TypeTransactionProposalCreate }

func (p *TransactionProposalCreate) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeatureCosign}
}

func (p *TransactionProposalCreate) GetFlagsMask(*amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (p *TransactionProposalCreate) Validate() error {
	if err := p.BaseTx.Validate(); err != nil {
		return err
	}
	if p.Expiration == 0 {
		return ter.Errorf(ter.TemBAD_EXPIRATION, "Expiration must be non-zero")
	}
	if p.ProposedTransaction == nil {
		return ter.Errorf(ter.TemMALFORMED, "ProposedTransaction is required")
	}
	return nil
}

// PreflightWith runs TransactionProposalCreate's type-specific preflight with
// the same engine callback used for a directly submitted transaction. The
// callback is required because proposed transactions inherit the node's
// network ID, fee limits, amendment rules, and post-signature preflight hooks.
func (p *TransactionProposalCreate) PreflightWith(rules *amendment.Rules, preflight PreflightFunc) error {
	if preflight == nil {
		return ter.Errorf(ter.TefEXCEPTION, "proposal preflight callback is required")
	}
	return p.preflightRules(preflight)
}

func (p *TransactionProposalCreate) preflightRules(preflight PreflightFunc) error {
	if err := validateProposed(p.ProposedTransaction, preflight); err != nil {
		return err
	}
	if !isValidProposalType(p.ProposedTransaction) {
		return ter.Errorf(ter.TemINVALID, "proposed transaction type is not independently submittable")
	}
	if hasSignatureField(p.ProposedTransaction) {
		return ter.Errorf(ter.TemBAD_SIGNER, "proposed transaction carries signature fields")
	}
	if !hasEmptySigningPubKey(p.ProposedTransaction) {
		return ter.Errorf(ter.TemBAD_SIGNER, "proposed transaction SigningPubKey must be present and empty")
	}
	if _, present := sequenceValue(p.ProposedTransaction); !present {
		return ter.Errorf(ter.TemMALFORMED, "proposed transaction Sequence is required")
	}
	if sequence, ok := sequenceValue(p.ProposedTransaction); !ok || sequence != 0 {
		return ter.Errorf(ter.TemSEQ_AND_TICKET, "proposed transaction must use a Ticket")
	}
	if _, err := ticketValue(p.ProposedTransaction); err != nil {
		return ter.Errorf(ter.TemSEQ_AND_TICKET, "%v", err)
	}
	if _, err := accountValue(p.ProposedTransaction, "Account"); err != nil {
		return ter.Errorf(ter.TemMALFORMED, "proposed transaction Account is invalid")
	}
	if common := p.GetCommon(); common.TicketSequence != nil {
		target, _ := accountValue(p.ProposedTransaction, "Account")
		proposedTicket, _ := ticketValue(p.ProposedTransaction)
		if target == mustAccountID(common.Account) && proposedTicket == *common.TicketSequence {
			return ter.Errorf(ter.TemMALFORMED, "proposal reuses the Ticket consumed by this transaction")
		}
	}
	return nil
}

func (p *TransactionProposalCreate) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(p)
}

func (p *TransactionProposalCreate) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	if tx.HasExpiredField(p.Expiration, config.ParentCloseTime) {
		return ter.TecEXPIRED
	}
	last, present := proposedLastLedgerSequence(p.ProposedTransaction)
	if present && last <= view.LedgerSeq() {
		return ter.TecEXPIRED
	}
	target, err := accountValue(p.ProposedTransaction, "Account")
	if err != nil {
		return ter.TefINTERNAL
	}
	targetAccount, err := tx.ReadAccountRoot(view, target)
	if err != nil {
		return ter.TefINTERNAL
	}
	if targetAccount == nil {
		return ter.TecNO_TARGET
	}
	if targetAccount.IsPseudoAccount() {
		return ter.TecNO_PERMISSION
	}
	proposer, err := state.DecodeAccountID(p.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	proposed, parseErr := parseProposed(p.ProposedTransaction)
	if parseErr != nil {
		return ter.TefINTERNAL
	}
	authorized, result := targetAuthorized(view, config.Rules, target, proposer, proposed, p.ProposedTransaction)
	if !authorized {
		return result
	}
	ticket, err := ticketValue(p.ProposedTransaction)
	if err != nil {
		return ter.TefINTERNAL
	}
	exists, err := view.Exists(keylet.Ticket(target, ticket))
	if err != nil {
		return ter.TefINTERNAL
	}
	if !exists {
		return ter.TefNO_TICKET
	}
	exists, err = view.Exists(keylet.TransactionProposal(target, ticket))
	if err != nil {
		return ter.TefINTERNAL
	}
	if exists {
		return ter.TecDUPLICATE
	}
	return ter.TesSUCCESS
}

func (p *TransactionProposalCreate) Apply(ctx *tx.ApplyContext) ter.Result {
	ownerCount := proposalOwnerCountFor(p.ProposedTransaction)
	if result := ctx.CheckReserveFor(ctx.AccountID, ctx.Account, ctx.PriorBalance(), int(ownerCount), 0, ter.TecINSUFFICIENT_RESERVE); result != ter.TesSUCCESS {
		return result
	}
	target, err := accountValue(p.ProposedTransaction, "Account")
	if err != nil {
		return ter.TefINTERNAL
	}
	ticket, err := ticketValue(p.ProposedTransaction)
	if err != nil {
		return ter.TefINTERNAL
	}
	proposalKey := keylet.TransactionProposal(target, ticket)
	owner, err := state.EncodeAccountID(ctx.AccountID)
	if err != nil {
		return ter.TefINTERNAL
	}
	proposal := new(ledgerfields.TransactionProposal)
	proposal.SetOwner(owner)
	proposal.SetProposedTransaction(cloneMap(p.ProposedTransaction))
	proposal.SetExpiration(p.Expiration)
	proposal.SetOwnerNodeValue(0)
	proposal.SetFlags(0)
	data, err := proposal.Encode()
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Insert(proposalKey, data); err != nil {
		return ter.TefINTERNAL
	}
	directory, err := state.DirInsert(ctx.View, keylet.OwnerDir(ctx.AccountID), proposalKey.Key, false, func(node *state.DirectoryNode) {
		node.Owner = ctx.AccountID
	})
	if err != nil {
		return ter.TecDIR_FULL
	}
	proposal.SetOwnerNodeValue(directory.Page)
	sponsor, result := tx.IncreaseOwnerCount(ctx, ctx.AccountID, ctx.Account, ownerCount)
	if result != ter.TesSUCCESS {
		return result
	}
	if sponsor != "" {
		proposal.SetSponsor(sponsor)
	}
	data, err = proposal.Encode()
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Update(proposalKey, data); err != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

// TransactionProposalCancel removes a proposal by ledger index.
type TransactionProposalCancel struct {
	tx.BaseTx
	ProposalID string `json:"ProposalID" xrpl:"ProposalID"`
}

// NewTransactionProposalCancel constructs a cancellation by proposal index.
func NewTransactionProposalCancel(account, proposalID string) *TransactionProposalCancel {
	return &TransactionProposalCancel{
		BaseTx:     *tx.NewBaseTx(tx.TypeTransactionProposalCancel, account),
		ProposalID: proposalID,
	}
}

func (p *TransactionProposalCancel) TxType() tx.Type { return tx.TypeTransactionProposalCancel }

func (p *TransactionProposalCancel) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeatureCosign}
}

func (p *TransactionProposalCancel) GetFlagsMask(*amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (p *TransactionProposalCancel) Validate() error {
	if err := p.BaseTx.Validate(); err != nil {
		return err
	}
	if _, err := tx.ParseHash256NonZero(p.ProposalID); err != nil {
		return err
	}
	return nil
}

func (p *TransactionProposalCancel) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(p)
}

func (p *TransactionProposalCancel) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	proposalID, err := tx.ParseHash256NonZero(p.ProposalID)
	if err != nil {
		return ter.TefINTERNAL
	}
	proposal, err := readProposal(view, keylet.TransactionProposalByID(proposalID))
	if err != nil {
		return ter.TefINTERNAL
	}
	if proposal == nil {
		return ter.TecNO_ENTRY
	}
	if tx.HasExpiredField(proposal.Expiration, config.ParentCloseTime) || proposalTerminalAt(view, proposal, config.ParentCloseTime) {
		return ter.TesSUCCESS
	}
	proposer, err := state.DecodeAccountID(p.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	owner, err := proposal.GetOwner()
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	target, err := accountValue(proposal.ProposedTransaction, "Account")
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if proposer == owner || proposer == target {
		return ter.TesSUCCESS
	}
	if delegate, ok := proposal.ProposedTransaction["Delegate"].(string); ok && delegate != "" {
		delegateID, decodeErr := state.DecodeAccountID(delegate)
		if decodeErr != nil {
			return ter.TefBAD_LEDGER
		}
		if proposer == delegateID {
			return ter.TesSUCCESS
		}
	}
	return ter.TecNO_PERMISSION
}

func (p *TransactionProposalCancel) Apply(ctx *tx.ApplyContext) ter.Result {
	proposalID, err := tx.ParseHash256NonZero(p.ProposalID)
	if err != nil {
		return ter.TefINTERNAL
	}
	result := DeleteProposal(ctx.View, keylet.TransactionProposalByID(proposalID))
	if result == ter.TesSUCCESS {
		ctx.SyncSenderOwnerCount()
	}
	return result
}

func proposalTerminalAt(view tx.ReadOnlyLedgerView, proposal *ledgerfields.TransactionProposal, parentCloseTime uint32) bool {
	if tx.HasExpiredField(proposal.Expiration, parentCloseTime) {
		return true
	}
	last, present := proposedLastLedgerSequence(proposal.ProposedTransaction)
	return present && view.LedgerSeq() > last
}

func mustAccountID(address string) [20]byte {
	account, _ := state.DecodeAccountID(address)
	return account
}
