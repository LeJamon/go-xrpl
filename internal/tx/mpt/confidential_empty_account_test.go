package mpt

import (
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/mptcrypto"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestConfidentialMPTPresentEmptyAccountFieldIsZeroAccount(t *testing.T) {
	const account = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	accountID, err := state.DecodeAccountID(account)
	if err != nil {
		t.Fatal(err)
	}
	issuanceID := keylet.MakeMPTID(1, accountID)
	otherIssuance := keylet.MakeMPTID(1, [20]byte{9})

	for _, test := range []struct {
		name   string
		fields map[string]any
	}{
		{name: "ConfidentialMPTSend Destination", fields: map[string]any{
			"TransactionType":            "ConfidentialMPTSend",
			"MPTokenIssuanceID":          hex.EncodeToString(otherIssuance[:]),
			"Destination":                "",
			"SenderEncryptedAmount":      makeHex(mptcrypto.CiphertextSize, 0x11),
			"DestinationEncryptedAmount": makeHex(mptcrypto.CiphertextSize, 0x22),
			"IssuerEncryptedAmount":      makeHex(mptcrypto.CiphertextSize, 0x33),
			"ZKProof":                    makeHex(mptcrypto.SendProofSize, 0x44),
			"AmountCommitment":           makeHex(mptcrypto.CommitmentSize, 0x55),
			"BalanceCommitment":          makeHex(mptcrypto.CommitmentSize, 0x66),
		}},
		{name: "ConfidentialMPTClawback Holder", fields: map[string]any{
			"TransactionType":   "ConfidentialMPTClawback",
			"MPTokenIssuanceID": hex.EncodeToString(issuanceID[:]),
			"Holder":            "",
			"MPTAmount":         "1",
			"ZKProof":           makeHex(mptcrypto.ClawbackProofSize, 0x11),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fields := map[string]any{"Account": account, "Sequence": uint32(1), "Fee": "100", "SigningPubKey": ""}
			for name, value := range test.fields {
				fields[name] = value
			}
			wire, err := binarycodec.EncodeDecodedFields(fields)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := binarycodec.DecodeBytes(wire)
			if err != nil {
				t.Fatal(err)
			}
			var parsed tx.Transaction = &ConfidentialMPTSend{}
			if decoded["TransactionType"] == "ConfidentialMPTClawback" {
				parsed = &ConfidentialMPTClawback{}
			}
			raw, err := json.Marshal(decoded)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, parsed); err != nil {
				t.Fatal(err)
			}
			present := make(map[string]bool, len(decoded))
			for name := range decoded {
				present[name] = true
			}
			parsed.GetCommon().SetPresentFields(present)

			if clawback, ok := parsed.(*ConfidentialMPTClawback); ok {
				if err := clawback.Validate(); err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
			}
			accountData, err := state.SerializeAccountRoot(&state.AccountRoot{Account: account, Balance: 1_000_000, Sequence: 1})
			if err != nil {
				t.Fatal(err)
			}
			view := &confidentialAuthorizeView{
				entries: map[[32]byte][]byte{keylet.Account(accountID).Key: accountData},
				rules:   amendment.AllSupportedRules(),
			}
			preclaimer := parsed.(interface {
				Preclaim(tx.ReadOnlyLedgerView, tx.EngineConfig) ter.Result
			})
			if got := preclaimer.Preclaim(view, tx.EngineConfig{Rules: view.rules}); got != ter.TecNO_TARGET {
				t.Fatalf("Preclaim() = %v, want tecNO_TARGET", got)
			}
		})
	}
}
