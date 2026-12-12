package nftoken

import (
	"encoding/hex"
	"os"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

const wirePresenceAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func TestMain(m *testing.M) {
	Register()
	os.Exit(m.Run())
}

func parseWireNFToken(t *testing.T, fields map[string]any) tx.Transaction {
	t.Helper()
	base := map[string]any{
		"Account":       wirePresenceAccount,
		"Sequence":      uint32(1),
		"Fee":           "10",
		"SigningPubKey": "",
	}
	for name, value := range fields {
		base[name] = value
	}
	wire, err := binarycodec.EncodeDecodedFields(base)
	if err != nil {
		t.Fatalf("encode transaction: %v", err)
	}
	parsed, err := tx.ParseFromBinary(wire)
	if err != nil {
		t.Fatalf("parse transaction: %v", err)
	}
	return parsed
}

func TestNFTokenWirePresenceDefaults(t *testing.T) {
	t.Run("mint destination requires offer amount and amendment", func(t *testing.T) {
		parsed := parseWireNFToken(t, map[string]any{
			"TransactionType": "NFTokenMint",
			"NFTokenTaxon":    uint32(0),
			"Destination":     "",
		})
		mint := parsed.(*NFTokenMint)
		if !mint.HasField("Destination") {
			t.Fatal("wire destination field presence was lost")
		}
		wantTER(t, mint.Validate(), ter.TemMALFORMED)
		if got := mint.RequiredAmendments(); len(got) != 1 || got[0] != amendment.FeatureNFTokenMintOffer {
			t.Fatalf("RequiredAmendments() = %v, want NFTokenMintOffer", got)
		}

		omitted := NewNFTokenMint(wirePresenceAccount, 0)
		if err := omitted.Validate(); err != nil {
			t.Fatalf("omitted destination Validate() = %v", err)
		}
		if got := omitted.RequiredAmendments(); len(got) != 0 {
			t.Fatalf("omitted destination RequiredAmendments() = %v, want none", got)
		}

		parsedOffer := parseWireNFToken(t, map[string]any{
			"TransactionType": "NFTokenMint",
			"NFTokenTaxon":    uint32(0),
			"Amount":          "1",
			"Destination":     "",
		})
		mintOffer := parsedOffer.(*NFTokenMint)
		if err := mintOffer.PreflightRules(mainnetRules()); err != nil {
			t.Fatalf("mint amount with present default destination PreflightRules() = %v", err)
		}
		if got := mintOffer.Preclaim(newMockView(), tx.EngineConfig{Rules: mainnetRules()}); got != ter.TecNO_DST {
			t.Fatalf("mint amount with present default destination Preclaim() = %v, want tecNO_DST", got)
		}
	})

	t.Run("mint issuer default is not omitted", func(t *testing.T) {
		parsed := parseWireNFToken(t, map[string]any{
			"TransactionType": "NFTokenMint",
			"NFTokenTaxon":    uint32(0),
			"Issuer":          "",
		})
		mint := parsed.(*NFTokenMint)
		if !mint.HasField("Issuer") {
			t.Fatal("wire issuer field presence was lost")
		}
		if got := mint.Preclaim(newMockView(), tx.EngineConfig{}); got != ter.TecNO_ISSUER {
			t.Fatalf("present default issuer Preclaim() = %v, want tecNO_ISSUER", got)
		}

		omitted := NewNFTokenMint(wirePresenceAccount, 0)
		if got := omitted.Preclaim(newMockView(), tx.EngineConfig{}); got != ter.TesSUCCESS {
			t.Fatalf("omitted issuer Preclaim() = %v, want tesSUCCESS", got)
		}
	})

	t.Run("create offer destination default reaches ledger lookup", func(t *testing.T) {
		ownerID, err := state.DecodeAccountID(wirePresenceAccount)
		if err != nil {
			t.Fatal(err)
		}
		tokenBytes, err := hex.DecodeString(validNFTokenID)
		if err != nil {
			t.Fatal(err)
		}
		var tokenID [32]byte
		copy(tokenID[:], tokenBytes)
		view := newMockView()
		if result := insertNFToken(ownerID, state.NFTokenData{NFTokenID: tokenID}, view, true); result.Result != ter.TesSUCCESS {
			t.Fatalf("insert token: %v", result.Result)
		}

		parsed := parseWireNFToken(t, map[string]any{
			"TransactionType": "NFTokenCreateOffer",
			"NFTokenID":       validNFTokenID,
			"Amount":          "1",
			"Flags":           NFTokenCreateOfferFlagSellNFToken,
			"Destination":     "",
		})
		offer := parsed.(*NFTokenCreateOffer)
		if !offer.HasField("Destination") {
			t.Fatal("wire destination field presence was lost")
		}
		if err := offer.PreflightRules(mainnetRules()); err != nil {
			t.Fatalf("present default destination PreflightRules() = %v", err)
		}
		if got := offer.Preclaim(view, tx.EngineConfig{Rules: mainnetRules()}); got != ter.TecNO_DST {
			t.Fatalf("present default destination Preclaim() = %v, want tecNO_DST", got)
		}

		omitted := NewNFTokenCreateOffer(wirePresenceAccount, validNFTokenID, tx.NewXRPAmount(1))
		omitted.SetSellOffer()
		if err := omitted.PreflightRules(mainnetRules()); err != nil {
			t.Fatalf("omitted destination PreflightRules() = %v", err)
		}
		if got := omitted.Preclaim(view, tx.EngineConfig{Rules: mainnetRules()}); got != ter.TesSUCCESS {
			t.Fatalf("omitted destination Preclaim() = %v, want tesSUCCESS", got)
		}
	})

	t.Run("create sell offer rejects present default owner", func(t *testing.T) {
		parsed := parseWireNFToken(t, map[string]any{
			"TransactionType": "NFTokenCreateOffer",
			"NFTokenID":       validNFTokenID,
			"Amount":          "1",
			"Flags":           NFTokenCreateOfferFlagSellNFToken,
			"Owner":           "",
		})
		offer := parsed.(*NFTokenCreateOffer)
		if !offer.HasField("Owner") {
			t.Fatal("wire owner field presence was lost")
		}
		wantTER(t, offer.PreflightRules(mainnetRules()), ter.TemMALFORMED)

		omitted := NewNFTokenCreateOffer(wirePresenceAccount, validNFTokenID, tx.NewXRPAmount(1))
		omitted.SetSellOffer()
		if err := omitted.PreflightRules(mainnetRules()); err != nil {
			t.Fatalf("omitted owner PreflightRules() = %v", err)
		}
	})
}
