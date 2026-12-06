package proposal_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

const (
	proposalTestAccount     = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	proposalTestDestination = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
)

func validProposedPayment() map[string]any {
	return map[string]any{
		"TransactionType": "Payment",
		"Account":         proposalTestAccount,
		"Destination":     proposalTestDestination,
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        uint32(0),
		"TicketSequence":  uint32(1),
		"SigningPubKey":   "",
	}
}

func validProposedLoanSet() map[string]any {
	return map[string]any{
		"TransactionType":    "LoanSet",
		"Account":            proposalTestAccount,
		"LoanBrokerID":       "1111111111111111111111111111111111111111111111111111111111111111",
		"PrincipalRequested": "1",
		"Fee":                "10",
		"Sequence":           uint32(0),
		"TicketSequence":     uint32(1),
		"SigningPubKey":      "",
	}
}

func validProposedAccountSponsorshipTransfer() map[string]any {
	return map[string]any{
		"TransactionType": "SponsorshipTransfer",
		"Account":         proposalTestAccount,
		"Sponsor":         proposalTestDestination,
		"SponsorFlags":    tx.SpfSponsorReserve,
		"Flags":           sponsor.SponsorshipTransferFlagCreate,
		"Fee":             "10",
		"Sequence":        uint32(0),
		"TicketSequence":  uint32(1),
		"SigningPubKey":   "",
	}
}

func resultCode(t *testing.T, err error) ter.Result {
	t.Helper()
	result, ok := ter.AsResultError(err)
	if !ok {
		t.Fatalf("error %v does not carry a TER", err)
	}
	return result.Code
}

func proposalTestPreflight(tx.Transaction) ter.Result {
	return ter.TesSUCCESS
}

func TestTransactionProposalCreatePreflight(t *testing.T) {
	all.RegisterAll()
	rules := amendment.NewRules([][32]byte{amendment.FeatureCosign})

	create := proposal.NewTransactionProposalCreate(proposalTestAccount, validProposedPayment(), 10)
	if err := create.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	if err := create.PreflightWith(rules, proposalTestPreflight); err != nil {
		t.Fatalf("PreflightWith() = %v", err)
	}

	if got := create.RequiredAmendments(); len(got) != 1 || got[0] != amendment.FeatureCosign {
		t.Fatalf("RequiredAmendments() = %v, want Cosign", got)
	}
}

func TestTransactionProposalCreateRejectsSignedPayload(t *testing.T) {
	all.RegisterAll()
	proposed := validProposedPayment()
	proposed["TxnSignature"] = "AA"
	create := proposal.NewTransactionProposalCreate(proposalTestAccount, proposed, 10)

	if got := resultCode(t, create.PreflightWith(amendment.EmptyRules(), proposalTestPreflight)); got != ter.TemINVALID {
		t.Fatalf("PreflightWith() = %s, want temINVALID", got)
	}
}

func TestTransactionProposalCreateDefersAuxiliarySignatures(t *testing.T) {
	all.RegisterAll()
	rules := amendment.AllSupportedRules()

	for name, proposed := range map[string]map[string]any{
		"LoanSet counterparty":                validProposedLoanSet(),
		"account SponsorshipTransfer sponsor": validProposedAccountSponsorshipTransfer(),
	} {
		t.Run(name, func(t *testing.T) {
			create := proposal.NewTransactionProposalCreate(proposalTestAccount, proposed, 10)
			if err := create.PreflightWith(rules, proposalTestPreflight); err != nil {
				t.Fatalf("PreflightWith() = %v, want unsigned proposal accepted", err)
			}
		})
	}
}

func TestPayloadMatchesAddsRequiredTicketFields(t *testing.T) {
	all.RegisterAll()
	current := payment.NewPayment(proposalTestAccount, proposalTestDestination, tx.NewXRPAmount(1))
	current.Fee = "10"
	current.SigningPubKey = "ED0000000000000000000000000000000000000000000000000000000000000001"
	ticket := uint32(1)
	current.TicketSequence = &ticket

	if !proposal.PayloadMatches(validProposedPayment(), current) {
		t.Fatal("PayloadMatches rejected an equivalent ticketed payload with omitted in-memory Sequence")
	}
}

func TestTransactionProposalCreateRequiresExplicitEmptySigningPubKey(t *testing.T) {
	all.RegisterAll()
	proposed := validProposedPayment()
	delete(proposed, "SigningPubKey")
	create := proposal.NewTransactionProposalCreate(proposalTestAccount, proposed, 10)

	if got := resultCode(t, create.PreflightWith(amendment.EmptyRules(), proposalTestPreflight)); got != ter.TemMALFORMED {
		t.Fatalf("PreflightWith() = %s, want temMALFORMED", got)
	}
}

func TestTransactionProposalValidation(t *testing.T) {
	all.RegisterAll()
	create := proposal.NewTransactionProposalCreate(proposalTestAccount, validProposedPayment(), 0)
	if got := resultCode(t, create.Validate()); got != ter.TemBAD_EXPIRATION {
		t.Fatalf("Validate() = %s, want temBAD_EXPIRATION", got)
	}

	cancel := proposal.NewTransactionProposalCancel(proposalTestAccount, "")
	if _, ok := ter.AsResultError(cancel.Validate()); !ok {
		t.Fatal("Cancel.Validate() did not return a structured malformed error")
	}
}
