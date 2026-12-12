package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

const (
	signingKeysWeakEd25519 = "EDECFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF7F"
	signingKeysRegular     = "ED9434799226374926EDA3B54B1B461B4ABF7237962EAE18528FEA67595397FA32"
)

var signingKeysNotAKey = "04" + strings.Repeat("11", 32)

func signingKeysSigners(keys ...string) []txcore.SignerWrapper {
	signers := make([]txcore.SignerWrapper, len(keys))
	for i, key := range keys {
		signers[i] = txcore.SignerWrapper{Signer: txcore.Signer{Account: precedenceGenesisAddr, SigningPubKey: key}}
	}
	return signers
}

func presentKeySponsorSignature(signers []txcore.SignerWrapper) txcore.SponsorSignature {
	sig := txcore.SponsorSignature{Signers: signers}
	sig.MarkFieldPresent("SigningPubKey")
	return sig
}

// Reference: rippled Transactor.cpp preflightCheckSigningKeys (lines 126-175)
// for the transaction, its Signers and its SponsorSignature.
func TestPreflightSigningKeys(t *testing.T) {
	sponsored := func(common *txcore.Common, sig txcore.SponsorSignature) {
		flags := txcore.SpfSponsorFee
		common.Sponsor = precedenceGenesisAddr
		common.SponsorFlags = &flags
		common.SponsorSignature = &sig
	}
	tests := []struct {
		name    string
		mutate  func(*txcore.Common)
		before  ter.Result
		cleanup ter.Result
	}{
		{"regular key", func(c *txcore.Common) { c.SigningPubKey = signingKeysRegular }, ter.TesSUCCESS, ter.TesSUCCESS},
		{"weak key", func(c *txcore.Common) { c.SigningPubKey = signingKeysWeakEd25519 }, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"invalid key", func(c *txcore.Common) { c.SigningPubKey = signingKeysNotAKey }, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"empty signer key", func(c *txcore.Common) {
			c.SigningPubKey = ""
			c.Signers = signingKeysSigners("")
		}, ter.TesSUCCESS, ter.TesSUCCESS},
		{"invalid signer key", func(c *txcore.Common) {
			c.SigningPubKey = ""
			c.Signers = signingKeysSigners(signingKeysRegular, signingKeysNotAKey)
		}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"weak signer key", func(c *txcore.Common) {
			c.SigningPubKey = ""
			c.Signers = signingKeysSigners(signingKeysRegular, signingKeysWeakEd25519)
		}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"invalid signer key beats ticket with AccountTxnID", func(c *txcore.Common) {
			c.SigningPubKey = ""
			c.Signers = signingKeysSigners(signingKeysNotAKey)
			c.TicketSequence = u32(7)
			c.Sequence = u32(0)
			c.AccountTxnID = strings.Repeat("AB", 32)
		}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"weak sponsor key", func(c *txcore.Common) {
			sponsored(c, txcore.SponsorSignature{SigningPubKey: signingKeysWeakEd25519})
		}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"invalid sponsor key", func(c *txcore.Common) {
			sponsored(c, txcore.SponsorSignature{SigningPubKey: signingKeysNotAKey})
		}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"invalid sponsor signer key", func(c *txcore.Common) {
			sponsored(c, txcore.SponsorSignature{Signers: signingKeysSigners(signingKeysNotAKey)})
		}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"weak sponsor signer key", func(c *txcore.Common) {
			sponsored(c, txcore.SponsorSignature{Signers: signingKeysSigners(signingKeysWeakEd25519)})
		}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"sponsor empty key with signers", func(c *txcore.Common) {
			sponsored(c, presentKeySponsorSignature(signingKeysSigners(signingKeysRegular)))
		}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"sponsor empty key with empty signers", func(c *txcore.Common) {
			sig := presentKeySponsorSignature(nil)
			sig.MarkFieldPresent("Signers")
			sponsored(c, sig)
		}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"sponsor absent key with signers", func(c *txcore.Common) {
			sponsored(c, txcore.SponsorSignature{Signers: signingKeysSigners(signingKeysRegular)})
		}, ter.TesSUCCESS, ter.TesSUCCESS},
		{"sponsor empty key without signers", func(c *txcore.Common) {
			sponsored(c, presentKeySponsorSignature(nil))
		}, ter.TesSUCCESS, ter.TesSUCCESS},
		{"top-level empty key with signers", func(c *txcore.Common) {
			c.SigningPubKey = ""
			c.Signers = signingKeysSigners(signingKeysRegular)
		}, ter.TesSUCCESS, ter.TesSUCCESS},
		{"sponsor equal to account beats sponsor key", func(c *txcore.Common) {
			sponsored(c, txcore.SponsorSignature{SigningPubKey: signingKeysNotAKey})
			c.Sponsor = c.Account
		}, ter.TemMALFORMED, ter.TemMALFORMED},
	}
	for _, cleanup := range []bool{false, true} {
		rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Enable(amendment.FeatureSponsor)
		if !cleanup {
			rules.Disable(amendment.FeatureFixCleanup3_5_0)
		}
		for _, test := range tests {
			t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, test.name), func(t *testing.T) {
				txn := newAccountSet(precedenceSourceAddr)
				test.mutate(txn.GetCommon())
				want := test.before
				if cleanup {
					want = test.cleanup
				}
				if got := preflightEngine(rules.Build()).preflight(txn); got != want {
					t.Fatalf("preflight = %v, want %v", got, want)
				}
			})
		}
	}
}

// An inner Batch transaction does not treat its SponsorSignature as an inner
// signature object, so an empty key with Signers passes.
// Reference: rippled Transactor.cpp:271-273.
func TestPreflightInnerBatchSponsorEmptyKey(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Enable(amendment.FeatureSponsor)
			if !cleanup {
				rules.Disable(amendment.FeatureFixCleanup3_5_0)
			}
			txn := newAccountSet(precedenceSourceAddr)
			common := txn.GetCommon()
			flags := txcore.SpfSponsorFee
			sig := presentKeySponsorSignature(signingKeysSigners(signingKeysRegular))
			common.Sponsor = precedenceGenesisAddr
			common.SponsorFlags = &flags
			common.SponsorSignature = &sig
			common.Flags = u32(txcore.TfInnerBatchTxn)
			common.Fee = "0"
			if got := preflightEngine(rules.Build()).preflight1(txn, common, rules.Build(), true); got != ter.TesSUCCESS {
				t.Fatalf("preflight1 = %v, want tesSUCCESS", got)
			}
		})
	}
}
