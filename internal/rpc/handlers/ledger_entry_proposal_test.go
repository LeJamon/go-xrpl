package handlers

import (
	"encoding/json"
	"testing"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestParseTransactionProposalKeylet(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	_, rawID, err := addresscodec.DecodeClassicAddressToAccountID(account)
	if err != nil {
		t.Fatalf("DecodeClassicAddressToAccountID() = %v", err)
	}
	var accountID [20]byte
	copy(accountID[:], rawID)

	raw := json.RawMessage(`{"account":"` + account + `","ticket_seq":17}`)
	got, rpcErr := parseTransactionProposalKeylet(raw)
	if rpcErr != nil {
		t.Fatalf("parseTransactionProposalKeylet() = %v", rpcErr)
	}
	want := keylet.TransactionProposal(accountID, 17).Key
	if got != want {
		t.Fatalf("proposal key = %x, want %x", got, want)
	}
}

func TestParseTransactionProposalKeyletRejectsMalformedObject(t *testing.T) {
	raw := json.RawMessage(`{"account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`)
	if _, rpcErr := parseTransactionProposalKeylet(raw); rpcErr == nil {
		t.Fatal("parseTransactionProposalKeylet() accepted an object without ticket_seq")
	}
}
