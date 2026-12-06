package proposal_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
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

func preflightProposal(create *proposal.TransactionProposalCreate, rules *amendment.Rules) ter.Result {
	create.Fee = "10"
	create.Sequence = new(uint32(1))
	cfg := tx.EngineConfig{
		BaseFee:                   10,
		Rules:                     amendment.NewRules(append(rules.EnabledIDs(), amendment.FeatureCosign)),
		SkipSignatureVerification: true,
	}
	return engine.NewEngine(nil, cfg).Preflight(create)
}

func TestTransactionProposalCreatePreflight(t *testing.T) {
	all.RegisterAll()
	rules := amendment.NewRules([][32]byte{amendment.FeatureCosign})

	create := proposal.NewTransactionProposalCreate(proposalTestAccount, validProposedPayment(), 10)
	if err := create.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	if got := preflightProposal(create, rules); got != ter.TesSUCCESS {
		t.Fatalf("Preflight() = %s", got)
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

	if got := preflightProposal(create, amendment.EmptyRules()); got != ter.TemINVALID {
		t.Fatalf("Preflight() = %s, want temINVALID", got)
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
			if got := preflightProposal(create, rules); got != ter.TesSUCCESS {
				t.Fatalf("Preflight() = %s, want unsigned proposal accepted", got)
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

	if got := preflightProposal(create, amendment.EmptyRules()); got != ter.TemMALFORMED {
		t.Fatalf("Preflight() = %s, want temMALFORMED", got)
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
