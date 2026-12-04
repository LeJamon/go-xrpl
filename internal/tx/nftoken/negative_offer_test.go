package nftoken

import (
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/stretchr/testify/require"
)

func TestNFTNegativeOffersWithoutRetiredFix(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	rules := amendment.NewRules([][32]byte{amendment.FeatureNonFungibleTokensV1})
	require.False(t, rules.Enabled(amendment.FeatureFixNFTokenNegOffer))
	for _, sell := range []bool{false, true} {
		for _, amount := range []tx.Amount{tx.NewXRPAmount(1).Negate(), tx.NewIssuedAmountFromFloat64(-1, "USD", account)} {
			t.Run(fmt.Sprintf("sell=%t/native=%t", sell, amount.IsNative()), func(t *testing.T) {
				zero := uint32(0)
				err := tokenOfferCreatePreflight(rules, account, amount, account, &zero, 0, "", sell)
				result, ok := ter.AsResultError(err)
				require.True(t, ok)
				require.Equal(t, ter.TemBAD_AMOUNT, result.Code)
			})
		}
	}
}

func TestNFTAcceptNegativeStoredOfferWithoutRetiredFix(t *testing.T) {
	rules := amendment.NewRules([][32]byte{amendment.FeatureNonFungibleTokensV1})
	owner, acceptor := [20]byte{1}, [20]byte{2}
	for _, sell := range []bool{false, true} {
		for _, price := range []struct {
			name   string
			amount tx.Amount
		}{
			{"XRP", tx.NewXRPAmount(-1)},
			{"IOU", tx.NewIssuedAmountFromFloat64(-1, "USD", state.EncodeAccountIDSafe(owner))},
			{"MPT", state.NewMPTAmountWithIssuanceID(-1, "", "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8")},
		} {
			t.Run(fmt.Sprintf("sell=%t/%s", sell, price.name), func(t *testing.T) {
				view := newMockView()
				flags := uint32(0)
				if sell {
					flags = 1
				}
				raw, err := state.SerializeNFTokenOffer(owner, [32]byte{3}, price.amount.LedgerValue(), flags, 0, 0, "", nil)
				require.NoError(t, err)
				parsed, err := state.ParseNFTokenOffer(raw)
				require.NoError(t, err)
				require.True(t, parsed.Amount.IsNegative())
				key := [32]byte{4}
				view.store[key] = raw
				offer := NewNFTokenAcceptOffer(state.EncodeAccountIDSafe(acceptor))
				if sell {
					offer.NFTokenSellOffer = hex.EncodeToString(key[:])
				} else {
					offer.NFTokenBuyOffer = hex.EncodeToString(key[:])
				}
				ctx := &tx.ApplyContext{View: view, AccountID: acceptor, Config: tx.EngineConfig{Rules: rules}, Log: xrpllog.Discard()}
				require.Equal(t, ter.TemBAD_OFFER, offer.Apply(ctx))
				require.Equal(t, raw, view.store[key])
			})
		}
	}
}
