package nftoken

import (
	"encoding/hex"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type mptRulesMockView struct {
	*mockView
	rules *amendment.Rules
}

func (m *mptRulesMockView) Rules() *amendment.Rules { return m.rules }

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
	wide := price.WithRawMPTValue(binarytypes.RawMPTValue{Magnitude: math.MaxUint64})
	view := newMockView()
	ctx := &tx.ApplyContext{View: view}

	negative := state.NewMPTAmountWithIssuanceID(-1, "", mptutil.EncodeID(id))
	require.Equal(t, ter.TecINTERNAL, payIssuedAmount(ctx, issuer, seller, negative))
	royaltyWide := price.WithRawMPTValue(binarytypes.RawMPTValue{Magnitude: uint64(1) << 63})
	royaltyCut := nftIssuerCut(royaltyWide, 1, state.NewNumberContext(state.MantissaScaleLarge, true))
	require.True(t, royaltyCut.IsNegative())
	require.Equal(t, ter.TecINTERNAL, payIssuedAmount(ctx, issuer, seller, royaltyCut))
	require.Equal(t, ter.TecOBJECT_NOT_FOUND, payIssuedAmount(ctx, issuer, seller, price))
	require.Equal(t, ter.TecOBJECT_NOT_FOUND, payIssuedAmount(ctx, issuer, seller, wide))
	raw, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{Issuer: issuer, Sequence: 1})
	require.NoError(t, err)
	view.store[keylet.MPTIssuance(id).Key] = raw
	require.Equal(t, ter.TecNO_AUTH, payIssuedAmount(ctx, issuer, seller, price))
	issuanceBefore := append([]byte(nil), view.store[keylet.MPTIssuance(id).Key]...)
	require.Equal(t, ter.TecNO_AUTH, payIssuedAmount(ctx, issuer, seller, wide))
	require.Equal(t, issuanceBefore, view.store[keylet.MPTIssuance(id).Key])
	holding, err := state.SerializeMPToken(&state.MPTokenData{
		Account: seller, MPTokenIssuanceID: id, MPTAmount: 1,
	})
	require.NoError(t, err)
	view.store[keylet.MPTokenByID(id, seller).Key] = holding
	holdingBefore := append([]byte(nil), holding...)
	require.Equal(t, ter.TefEXCEPTION, payIssuedAmount(ctx, issuer, seller, wide))
	require.Equal(t, issuanceBefore, view.store[keylet.MPTIssuance(id).Key])
	require.Equal(t, holdingBefore, view.store[keylet.MPTokenByID(id, seller).Key])

	v2View := &mptRulesMockView{
		mockView: view,
		rules:    amendment.NewRules([][32]byte{amendment.FeatureMPTokensV2}),
	}
	v2Ctx := &tx.ApplyContext{View: v2View}
	require.Equal(t, ter.TecINTERNAL, payIssuedAmount(v2Ctx, issuer, seller, wide))
	require.Equal(t, issuanceBefore, view.store[keylet.MPTIssuance(id).Key])
	require.Equal(t, holdingBefore, view.store[keylet.MPTokenByID(id, seller).Key])

	priorityRaw, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 1, OutstandingAmount: 1,
	})
	require.NoError(t, err)
	priorityView := newMockView()
	priorityView.store[keylet.MPTIssuance(id).Key] = priorityRaw
	priorityView.store[keylet.MPTokenByID(id, seller).Key] = holdingBefore
	priorityV2View := &mptRulesMockView{
		mockView: priorityView,
		rules:    amendment.NewRules([][32]byte{amendment.FeatureMPTokensV2}),
	}
	require.Equal(t, ter.TecPATH_DRY, payIssuedAmount(
		&tx.ApplyContext{View: priorityV2View}, issuer, seller, wide,
	))
	require.Equal(t, priorityRaw, priorityView.store[keylet.MPTIssuance(id).Key])
	require.Equal(t, holdingBefore, priorityView.store[keylet.MPTokenByID(id, seller).Key])

	maximum := uint64(math.MaxInt64)
	outstanding := maximum + 2
	limitedRaw, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 1, MaximumAmount: &maximum, OutstandingAmount: outstanding,
	})
	require.NoError(t, err)
	limitedView := newMockView()
	limitedView.store[keylet.MPTIssuance(id).Key] = limitedRaw
	require.Equal(t, ter.TecPATH_DRY, payIssuedAmount(&tx.ApplyContext{View: limitedView}, issuer, seller, wide))
	require.Equal(t, limitedRaw, limitedView.store[keylet.MPTIssuance(id).Key])

	normalView := newMockView()
	normalView.store[keylet.MPTIssuance(id).Key] = raw
	normalHolding, err := state.SerializeMPToken(&state.MPTokenData{
		Account: seller, MPTokenIssuanceID: id,
	})
	require.NoError(t, err)
	normalView.store[keylet.MPTokenByID(id, seller).Key] = normalHolding
	require.Equal(t, ter.TefEXCEPTION, payIssuedAmount(
		&tx.ApplyContext{View: normalView}, issuer, seller, price,
	))
}
