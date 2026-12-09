package invariants

import (
	"fmt"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerfields "github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

func checkValidTransactionProposal(txn Transaction, result Result, entries []InvariantEntry, view ReadView, rules *amendment.Rules) *InvariantViolation {
	if rules == nil || !rules.Enabled(amendment.FeatureCosign) {
		return nil
	}
	var created, modified, deleted uint32
	var deletedWithTicket uint32
	deletedTickets := make(map[[32]byte]struct{})
	proposalsOfDeletedTickets := make([]keylet.Keylet, 0)
	ticketsOfDeletedProposals := make([]keylet.Keylet, 0)
	for _, change := range entries {
		if change.EntryType == ledgerfields.TypeTicket {
			if !change.IsDelete {
				continue
			}
			data := change.finalImage()
			if data == nil {
				return proposalInvariantViolation("deleted Ticket has no final image")
			}
			var ticketEntry ledgerfields.Ticket
			if err := ticketEntry.Decode(data); err != nil {
				return proposalInvariantViolation("deleted Ticket is malformed: %v", err)
			}
			account, err := ticketEntry.GetAccount()
			if err != nil {
				return proposalInvariantViolation("deleted Ticket account is malformed: %v", err)
			}
			deletedTickets[keylet.Ticket(account, ticketEntry.TicketSequence).Key] = struct{}{}
			proposalsOfDeletedTickets = append(proposalsOfDeletedTickets, keylet.TransactionProposal(account, ticketEntry.TicketSequence))
			continue
		}
		if change.EntryType != ledgerfields.TypeTransactionProposal {
			continue
		}
		if change.Before == nil && !change.IsDelete {
			created++
		} else if change.IsDelete {
			deleted++
			data := change.finalImage()
			if data == nil {
				return proposalInvariantViolation("deleted TransactionProposal has no final image")
			}
			var proposalEntry ledgerfields.TransactionProposal
			if err := proposalEntry.Decode(data); err != nil {
				return proposalInvariantViolation("deleted TransactionProposal is malformed: %v", err)
			}
			ticketKey, err := proposal.ProposalTicketKey(&proposalEntry)
			if err != nil {
				return proposalInvariantViolation("deleted TransactionProposal payload is malformed: %v", err)
			}
			ticketsOfDeletedProposals = append(ticketsOfDeletedProposals, ticketKey)
		} else {
			modified++
		}
		if !change.IsDelete {
			data := change.finalImage()
			if data == nil {
				return proposalInvariantViolation("live TransactionProposal has no final image")
			}
			var proposalEntry ledgerfields.TransactionProposal
			if err := proposalEntry.Decode(data); err != nil {
				return proposalInvariantViolation("live TransactionProposal is malformed: %v", err)
			}
			if !proposal.ValidSignerArrays(proposalEntry.ProposedTransaction) {
				return proposalInvariantViolation("TransactionProposal signer arrays are not canonical")
			}
		}
	}
	for _, ticketKey := range ticketsOfDeletedProposals {
		if _, ok := deletedTickets[ticketKey.Key]; ok {
			deletedWithTicket++
		}
	}
	succeeded := result == TesSUCCESS
	var effectsMatch bool
	switch txn.TxType() {
	case protocol.TxTypeTransactionProposalCreate:
		effectsMatch = created == boolCount(succeeded) && modified == 0 && deleted == 0
	case protocol.TxTypeTransactionProposalCancel:
		effectsMatch = created == 0 && modified == 0 && deletedWithTicket == 0 && deleted == boolCount(succeeded)
	default:
		modifiable := uint32(0)
		if txn.TxType() == protocol.TxTypeSponsorshipTransfer && succeeded {
			modifiable = 1
		}
		effectsMatch = created == 0 && modified <= modifiable && deleted == deletedWithTicket
	}
	if !effectsMatch {
		return proposalInvariantViolation("TransactionProposal changes do not match transaction result")
	}
	for _, proposalKey := range proposalsOfDeletedTickets {
		exists, err := view.Exists(proposalKey)
		if err != nil {
			return proposalInvariantViolation("could not inspect proposal keyed to deleted Ticket: %v", err)
		}
		if exists {
			return proposalInvariantViolation("TransactionProposal outlived its Ticket")
		}
	}
	return nil
}

func boolCount(value bool) uint32 {
	if value {
		return 1
	}
	return 0
}

func proposalInvariantViolation(format string, args ...any) *InvariantViolation {
	return &InvariantViolation{Name: "ValidTransactionProposal", Message: fmt.Sprintf(format, args...)}
}
