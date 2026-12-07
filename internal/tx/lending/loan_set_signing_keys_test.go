package lending

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// Reference: rippled Transactor.cpp preflightCheckSigningKeys (lines 126-175) as
// called from LoanSet.cpp preflight for the CounterpartySignature.
func TestLoanSetCounterpartySigningKeys(t *testing.T) {
	const (
		account = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
		weak    = "ED0100000000000000000000000000000000000000000000000000000000000080"
		regular = "ED9434799226374926EDA3B54B1B461B4ABF7237962EAE18528FEA67595397FA32"
	)
	notAKey := "04" + strings.Repeat("11", 32)
	signers := func(keys ...string) []tx.SignerWrapper {
		out := make([]tx.SignerWrapper, len(keys))
		for i, key := range keys {
			out[i] = tx.SignerWrapper{Signer: tx.Signer{Account: account, SigningPubKey: key}}
		}
		return out
	}
	longData := strings.Repeat("AB", maxDataPayloadLength+1)
	tests := []struct {
		name    string
		sig     tx.CounterpartySignature
		present []string
		inner   bool
		data    *string
		before  ter.Result
		cleanup ter.Result
	}{
		{name: "regular key", sig: tx.CounterpartySignature{SigningPubKey: regular}, before: ter.TesSUCCESS, cleanup: ter.TesSUCCESS},
		{name: "weak key", sig: tx.CounterpartySignature{SigningPubKey: weak}, before: ter.TesSUCCESS, cleanup: ter.TemBAD_SIGNATURE},
		{name: "invalid key", sig: tx.CounterpartySignature{SigningPubKey: notAKey}, before: ter.TemBAD_SIGNATURE, cleanup: ter.TemBAD_SIGNATURE},
		{name: "invalid signer key", sig: tx.CounterpartySignature{Signers: signers(regular, notAKey)}, before: ter.TemBAD_SIGNATURE, cleanup: ter.TemBAD_SIGNATURE},
		{name: "weak signer key", sig: tx.CounterpartySignature{Signers: signers(weak)}, before: ter.TesSUCCESS, cleanup: ter.TemBAD_SIGNATURE},
		{name: "empty key with signers", sig: tx.CounterpartySignature{Signers: signers(regular)}, present: []string{"SigningPubKey"}, before: ter.TesSUCCESS, cleanup: ter.TemBAD_SIGNATURE},
		{name: "empty key with empty signers", present: []string{"SigningPubKey", "Signers"}, before: ter.TesSUCCESS, cleanup: ter.TemBAD_SIGNATURE},
		{name: "absent key with signers", sig: tx.CounterpartySignature{Signers: signers(regular)}, before: ter.TesSUCCESS, cleanup: ter.TesSUCCESS},
		{name: "empty key without signers", present: []string{"SigningPubKey"}, before: ter.TesSUCCESS, cleanup: ter.TesSUCCESS},
		{name: "inner empty key with signers", sig: tx.CounterpartySignature{Signers: signers(regular)}, present: []string{"SigningPubKey"}, inner: true, before: ter.TesSUCCESS, cleanup: ter.TesSUCCESS},
		{name: "empty key beats long data", sig: tx.CounterpartySignature{Signers: signers(regular)}, present: []string{"SigningPubKey"}, data: &longData, before: ter.TemINVALID, cleanup: ter.TemBAD_SIGNATURE},
		{name: "weak key beats long data", sig: tx.CounterpartySignature{SigningPubKey: weak}, data: &longData, before: ter.TemINVALID, cleanup: ter.TemBAD_SIGNATURE},
	}
	for _, cleanup := range []bool{false, true} {
		rules := amendment.AllSupportedRules()
		if !cleanup {
			rules = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Disable(amendment.FeatureFixCleanup3_5_0).Build()
		}
		for _, test := range tests {
			t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, test.name), func(t *testing.T) {
				loan := NewLoanSet(account, strings.Repeat("11", 32), "100")
				sig := test.sig
				for _, name := range test.present {
					sig.MarkFieldPresent(name)
				}
				loan.CounterpartySignature = &sig
				if test.inner {
					loan.SetFlags(tx.TfInnerBatchTxn)
					loan.Counterparty = account
				}
				loan.Data = test.data
				want := test.before
				if cleanup {
					want = test.cleanup
				}
				err := loan.PreflightWithFlags(rules, tx.TapNONE)
				if want == ter.TesSUCCESS {
					if err != nil {
						t.Fatalf("PreflightWithFlags = %v, want success", err)
					}
					return
				}
				var re *ter.ResultError
				if !errors.As(err, &re) || re.Code != want {
					t.Fatalf("PreflightWithFlags = %v, want %v", err, want)
				}
			})
		}
	}
}
