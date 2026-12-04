package nftoken

import (
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestAcceptOfferMPTBuyPrice(t *testing.T) {
	seller, buyer := [20]byte{1}, [20]byte{2}
	tokenID := [32]byte{3}
	view := newMockView()
	page, err := state.SerializeNFTokenPage(&state.NFTokenPageData{NFTokens: []state.NFTokenData{{NFTokenID: tokenID}}})
	require.NoError(t, err)
	view.store[keylet.NFTokenPageMax(seller).Key] = page

	offerKey := keylet.NFTokenOffer(buyer, 1)
	accept := NewNFTokenAcceptOffer(state.EncodeAccountIDSafe(seller))
	accept.SetBuyOffer(hex.EncodeToString(offerKey.Key[:]))
	for _, tc := range []struct {
		name        string
		issuer      [20]byte
		trustlineV2 bool
		want        ter.Result
	}{
		{"holder", seller, false, ter.TefEXCEPTION},
		{"own issuance", buyer, false, ter.TesSUCCESS},
		{"own issuance with trustline V2", buyer, true, ter.TefEXCEPTION},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := keylet.MakeMPTID(1, tc.issuer)
			price := state.NewMPTAmountWithIssuanceID(17, "", mptutil.EncodeID(id))
			raw, err := state.SerializeNFTokenOffer(buyer, tokenID, price.LedgerValue(), 0, 0, 0, "", nil)
			require.NoError(t, err)
			view.store[offerKey.Key] = raw
			rules := amendment.NewRulesBuilder()
			if tc.trustlineV2 {
				rules.Enable(amendment.FeatureFixEnforceNFTokenTrustlineV2)
			}
			require.Equal(t, tc.want, accept.Preclaim(view, tx.EngineConfig{Rules: rules.Build()}))
			require.Equal(t, raw, view.store[offerKey.Key])
		})
	}
}

func TestNFTokenMPTPaymentResult(t *testing.T) {
	issuer, seller := [20]byte{1}, [20]byte{2}
	id := keylet.MakeMPTID(1, issuer)
	price := state.NewMPTAmountWithIssuanceID(17, "", mptutil.EncodeID(id))
	view := newMockView()
	ctx := &tx.ApplyContext{View: view}

	require.Equal(t, ter.TecOBJECT_NOT_FOUND, payIssuedAmount(ctx, issuer, seller, price))
	raw, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{Issuer: issuer, Sequence: 1})
	require.NoError(t, err)
	view.store[keylet.MPTIssuance(id).Key] = raw
	require.Equal(t, ter.TecNO_AUTH, payIssuedAmount(ctx, issuer, seller, price))
	holding, err := state.SerializeMPToken(&state.MPTokenData{Account: seller, MPTokenIssuanceID: id})
	require.NoError(t, err)
	view.store[keylet.MPTokenByID(id, seller).Key] = holding
	require.Equal(t, ter.TefEXCEPTION, payIssuedAmount(ctx, issuer, seller, price))
}
