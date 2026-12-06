package engine

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/batch"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

const (
	proposalEngineAccount     = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	proposalEngineDestination = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
)

func proposalEngine(networkID uint32) *Engine {
	return NewEngine(newMockBaseView(), tx.EngineConfig{
		BaseFee:                   10,
		Rules:                     amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Enable(amendment.FeatureCosign).Build(),
		NetworkID:                 networkID,
		SkipSignatureVerification: true,
	})
}

func proposalForEngine(payload map[string]any) *proposal.TransactionProposalCreate {
	created := proposal.NewTransactionProposalCreate(proposalEngineAccount, payload, 100)
	created.Fee = "10"
	sequence := uint32(1)
	created.Sequence = &sequence
	return created
}

func proposedPaymentForEngine() map[string]any {
	return map[string]any{
		"TransactionType": "Payment",
		"Account":         proposalEngineAccount,
		"Destination":     proposalEngineDestination,
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        uint32(0),
		"TicketSequence":  uint32(1),
		"SigningPubKey":   "",
	}
}

func TestProposalPreflightUsesEngineNetworkIDAndPropagatesTel(t *testing.T) {
	networkID := uint32(2000)
	created := proposalForEngine(proposedPaymentForEngine())
	created.NetworkID = &networkID

	if got := proposalEngine(networkID).Preflight(created); got != ter.TelREQUIRES_NETWORK_ID {
		t.Fatalf("Preflight() = %s, want %s", got, ter.TelREQUIRES_NETWORK_ID)
	}
}

func TestProposalPreflightRunsPostSignatureChecks(t *testing.T) {
	payload := proposedPaymentForEngine()
	delete(payload, "Destination")
	delete(payload, "Amount")
	payload["TransactionType"] = "EscrowFinish"
	payload["Owner"] = proposalEngineDestination
	payload["OfferSequence"] = uint32(1)
	engine := proposalEngine(0)
	if got := engine.Preflight(proposalForEngine(payload)); got != ter.TesSUCCESS {
		t.Fatalf("preflight of valid EscrowFinish proposal = %s", got)
	}
	payload["Condition"] = "00"
	payload["Fulfillment"] = "00"
	if got := engine.Preflight(proposalForEngine(payload)); got != ter.TemMALFORMED {
		t.Fatalf("Preflight() = %s, want %s", got, ter.TemMALFORMED)
	}
}

func TestProposalPreflightCarriesTapProposalIntoBatchInners(t *testing.T) {
	inner := func(sequence uint32) map[string]any {
		return map[string]any{
			"TransactionType": "SponsorshipTransfer",
			"Account":         proposalEngineAccount,
			"Fee":             "0",
			"Sequence":        sequence,
			"SigningPubKey":   "",
			"Flags":           uint32(tx.TfInnerBatchTxn) | sponsor.SponsorshipTransferFlagCreate,
			"Sponsor":         proposalEngineDestination,
			"SponsorFlags":    uint32(tx.SpfSponsorReserve),
		}
	}
	payload := map[string]any{
		"TransactionType": "Batch",
		"Account":         proposalEngineAccount,
		"Fee":             "10",
		"Sequence":        uint32(0),
		"TicketSequence":  uint32(1),
		"SigningPubKey":   "",
		"Flags":           uint32(batch.BatchFlagAllOrNothing),
		"RawTransactions": []map[string]any{
			{"RawTransaction": inner(1)},
			{"RawTransaction": inner(2)},
		},
	}

	if got := proposalEngine(0).Preflight(proposalForEngine(payload)); got != ter.TesSUCCESS {
		t.Fatalf("Preflight() = %s, want %s", got, ter.TesSUCCESS)
	}
}
