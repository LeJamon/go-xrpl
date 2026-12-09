package invariants

import (
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

const proposalInvariantAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

type proposalInvariantView struct {
	stubView
	existing map[[32]byte]bool
}

func (v proposalInvariantView) Exists(k keylet.Keylet) (bool, error) {
	return v.existing[k.Key], nil
}

func proposalInvariantRules() *amendment.Rules {
	return amendment.NewRules([][32]byte{amendment.FeatureCosign})
}

func proposalInvariantPayload() map[string]any {
	return map[string]any{
		"TransactionType": "Payment",
		"Account":         proposalInvariantAccount,
		"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        uint32(0),
		"TicketSequence":  uint32(1),
		"SigningPubKey":   "",
	}
}

func mustSerializeProposalInvariant(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	proposal := &entry.TransactionProposal{}
	proposal.SetPreviousTxnID(strings.Repeat("0", 64))
	proposal.SetPreviousTxnLgrSeq(0)
	proposal.SetOwner(proposalInvariantAccount)
	proposal.SetProposedTransaction(payload)
	proposal.SetExpiration(10)
	proposal.SetOwnerNodeValue(0)
	proposal.SetFlags(0)
	data, err := proposal.Encode()
	if err != nil {
		t.Fatalf("TransactionProposal.Encode() = %v", err)
	}
	return data
}

func mustSerializeProposalTicket(t *testing.T) []byte {
	t.Helper()
	account, err := state.DecodeAccountID(proposalInvariantAccount)
	if err != nil {
		t.Fatalf("DecodeAccountID() = %v", err)
	}
	data, err := state.SerializeTicket(account, 1, 0)
	if err != nil {
		t.Fatalf("SerializeTicket() = %v", err)
	}
	return data
}

func proposalInvariantEntry(data []byte, deleted bool) InvariantEntry {
	return InvariantEntry{
		EntryType: entry.TypeTransactionProposal,
		Before:    data,
		After:     data,
		IsDelete:  deleted,
	}
}

func proposalInvariantTicketEntry(data []byte) InvariantEntry {
	return InvariantEntry{EntryType: entry.TypeTicket, Before: data, IsDelete: true}
}

func TestValidTransactionProposalLifecycleInvariant(t *testing.T) {
	proposalData := mustSerializeProposalInvariant(t, proposalInvariantPayload())
	ticketData := mustSerializeProposalTicket(t)
	rules := proposalInvariantRules()

	if violation := checkValidTransactionProposal(
		stubTx{txType: protocol.TxTypeTransactionProposalCreate},
		TesSUCCESS,
		[]InvariantEntry{{EntryType: entry.TypeTransactionProposal, After: proposalData}},
		stubView{}, rules,
	); violation != nil {
		t.Fatalf("proposal create invariant: %v", violation)
	}

	if violation := checkValidTransactionProposal(
		stubTx{txType: protocol.TxTypeTransactionProposalCancel},
		TesSUCCESS,
		[]InvariantEntry{proposalInvariantEntry(proposalData, true)},
		stubView{}, rules,
	); violation != nil {
		t.Fatalf("proposal cancel invariant: %v", violation)
	}

	if violation := checkValidTransactionProposal(
		stubTx{txType: protocol.TxTypePayment},
		TesSUCCESS,
		[]InvariantEntry{
			proposalInvariantTicketEntry(ticketData),
			proposalInvariantEntry(proposalData, true),
		},
		stubView{}, rules,
	); violation != nil {
		t.Fatalf("ticket consumption invariant: %v", violation)
	}
}

func TestValidTransactionProposalInvariantRejectsMismatchedEffects(t *testing.T) {
	proposalData := mustSerializeProposalInvariant(t, proposalInvariantPayload())
	ticketData := mustSerializeProposalTicket(t)
	rules := proposalInvariantRules()

	if violation := checkValidTransactionProposal(
		stubTx{txType: protocol.TxTypePayment},
		TesSUCCESS,
		[]InvariantEntry{proposalInvariantEntry(proposalData, true)},
		stubView{}, rules,
	); violation == nil {
		t.Fatal("proposal deletion without Ticket deletion passed the invariant")
	}

	if violation := checkValidTransactionProposal(
		stubTx{txType: protocol.TxTypeTransactionProposalCancel},
		TesSUCCESS,
		[]InvariantEntry{
			proposalInvariantTicketEntry(ticketData),
			proposalInvariantEntry(proposalData, true),
		},
		stubView{}, rules,
	); violation == nil {
		t.Fatal("Cancel deleting a Ticket-reserved proposal passed the invariant")
	}
}

func TestValidTransactionProposalInvariantRejectsOrphanedProposal(t *testing.T) {
	ticketData := mustSerializeProposalTicket(t)
	account, err := state.DecodeAccountID(proposalInvariantAccount)
	if err != nil {
		t.Fatalf("DecodeAccountID() = %v", err)
	}
	proposalKey := keylet.TransactionProposal(account, 1).Key

	view := proposalInvariantView{existing: map[[32]byte]bool{proposalKey: true}}
	if violation := checkValidTransactionProposal(
		stubTx{txType: protocol.TxTypePayment},
		TesSUCCESS,
		[]InvariantEntry{proposalInvariantTicketEntry(ticketData)},
		view, proposalInvariantRules(),
	); violation == nil {
		t.Fatal("proposal surviving deletion of its Ticket passed the invariant")
	}
}
