package nftoken

import (
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestNFTokenAcceptOfferPreclaimChecksAMMLPAuthorization(t *testing.T) {
	issuer := [20]byte{1}
	acceptor := [20]byte{2}
	seller := [20]byte{3}
	assetIssuer := [20]byte{4}
	ammID := [32]byte{5}
	tokenID := [32]byte{6}
	var offerID [32]byte
	offerID[31] = 7
	ammAddress := state.EncodeAccountIDSafe(issuer)
	assetIssuerAddress := state.EncodeAccountIDSafe(assetIssuer)
	lpCurrency := "LPT"

	rules := amendment.NewRules([][32]byte{
		amendment.FeatureNonFungibleTokensV1,
		amendment.FeatureFixCleanup3_5_0,
		amendment.FeatureFixEnforceNFTokenTrustlineV2,
	})
	view := newMockView()
	putAccount := func(id [20]byte, flags uint32, amm [32]byte) {
		raw, err := state.SerializeAccountRoot(&state.AccountRoot{
			Account: state.EncodeAccountIDSafe(id),
			Balance: 1_000_000,
			Flags:   flags,
			AMMID:   amm,
		})
		if err != nil {
			t.Fatalf("SerializeAccountRoot: %v", err)
		}
		view.store[keylet.Account(id).Key] = raw
	}
	putAccount(issuer, 0, ammID)
	putAccount(assetIssuer, state.LsfRequireAuth, [32]byte{})
	putAccount(acceptor, 0, [32]byte{})

	line := func(holder, lineIssuer [20]byte, currency string, balance int64, flags uint32) []byte {
		low, high := holder, lineIssuer
		if state.CompareAccountIDs(low, high) > 0 {
			low, high = high, low
		}
		lowAddress := state.EncodeAccountIDSafe(low)
		highAddress := state.EncodeAccountIDSafe(high)
		issuerAddress := state.EncodeAccountIDSafe(lineIssuer)
		raw, err := state.SerializeRippleState(&state.RippleState{
			Balance:   state.NewIssuedAmountFromValue(balance, 0, currency, issuerAddress),
			LowLimit:  state.NewIssuedAmountFromValue(100, 0, currency, lowAddress),
			HighLimit: state.NewIssuedAmountFromValue(100, 0, currency, highAddress),
			Flags:     flags,
		})
		if err != nil {
			t.Fatalf("SerializeRippleState: %v", err)
		}
		return raw
	}

	// The acceptor holds enough of the LP token to pass the ordinary offer-funds
	// check. The seller's underlying USD trust line deliberately lacks auth.
	view.store[keylet.Line(acceptor, issuer, lpCurrency).Key] = line(acceptor, issuer, lpCurrency, -100, 0)
	view.store[keylet.Line(seller, assetIssuer, "USD").Key] = line(seller, assetIssuer, "USD", 0, 0)

	ammHex, err := binarycodec.Encode(map[string]any{
		"LedgerEntryType": "AMM",
		"Account":         ammAddress,
		"LPTokenBalance": map[string]any{
			"value": "100", "currency": lpCurrency, "issuer": ammAddress,
		},
		"Asset":     map[string]any{"currency": "XRP"},
		"Asset2":    map[string]any{"currency": "USD", "issuer": assetIssuerAddress},
		"OwnerNode": "0",
		"Flags":     uint32(0),
	})
	if err != nil {
		t.Fatalf("binarycodec.Encode AMM: %v", err)
	}
	ammRaw, err := hex.DecodeString(ammHex)
	if err != nil {
		t.Fatalf("DecodeString AMM: %v", err)
	}
	view.store[keylet.AMMByID(ammID).Key] = ammRaw

	pageRaw, err := state.SerializeNFTokenPage(&state.NFTokenPageData{
		NFTokens: []state.NFTokenData{{NFTokenID: tokenID}},
	})
	if err != nil {
		t.Fatalf("SerializeNFTokenPage: %v", err)
	}
	view.store[keylet.NFTokenPageMax(seller).Key] = pageRaw

	amount, err := state.NewIssuedAmountFromDecimalString("1", lpCurrency, ammAddress)
	if err != nil {
		t.Fatalf("NewIssuedAmountFromDecimalString: %v", err)
	}
	offerRaw, err := state.SerializeNFTokenOffer(
		seller,
		tokenID,
		amount.LedgerValue(),
		lsfSellNFToken,
		0,
		0,
		"",
		nil,
	)
	if err != nil {
		t.Fatalf("SerializeNFTokenOffer: %v", err)
	}
	view.store[offerID] = offerRaw

	offer := NewNFTokenAcceptOffer(state.EncodeAccountIDSafe(acceptor))
	offer.SetSellOffer(hex.EncodeToString(offerID[:]))
	result := offer.Preclaim(view, tx.EngineConfig{Rules: rules})
	if result != ter.TecNO_AUTH {
		t.Fatalf("NFTokenAcceptOffer.Preclaim = %s, want %s", result, ter.TecNO_AUTH)
	}
}
