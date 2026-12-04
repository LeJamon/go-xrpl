package nftoken

import (
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestNFTCleanup340AmountPrecedence(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	for _, enabled := range []bool{false, true} {
		for _, value := range []int64{-1, 0, 1} {
			for _, tc := range []struct {
				name     string
				amount   tx.Amount
				badAsset bool
			}{
				{"issued XRP", tx.NewIssuedAmountFromFloat64(float64(value), "XRP", account), true},
				{"issued XRP hex", tx.NewIssuedAmountFromFloat64(float64(value), "0000000000000000000000005852500000000000", account), true},
				{"USD", tx.NewIssuedAmountFromFloat64(float64(value), "USD", account), false},
				{"MPT zero issuer", state.NewMPTAmountWithIssuanceID(value, "", "00000001"+strings.Repeat("00", 20)), true},
				{"MPT nonzero issuer", state.NewMPTAmountWithIssuanceID(value, "", "00000001"+strings.Repeat("01", 20)), false},
			} {
				t.Run(fmt.Sprintf("cleanup=%t/%s/%d", enabled, tc.name, value), func(t *testing.T) {
					rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
					if enabled {
						rules.Enable(amendment.FeatureFixCleanup3_4_0)
					} else {
						rules.Disable(amendment.FeatureFixCleanup3_4_0)
					}
					expected := ter.TesSUCCESS
					if value < 0 {
						expected = ter.TemBAD_AMOUNT
					} else if enabled && tc.badAsset {
						expected = ter.TemBAD_CURRENCY
					} else if value == 0 {
						expected = ter.TemBAD_AMOUNT
					}
					err := tokenOfferCreatePreflight(rules.Build(), account, tc.amount, "", nil, 0, "", true)
					if expected == ter.TesSUCCESS {
						require.NoError(t, err)
					} else {
						result, ok := ter.AsResultError(err)
						require.True(t, ok)
						require.Equal(t, expected, result.Code)
					}
					accept := NewNFTokenAcceptOffer(account)
					accept.Fee = "10"
					accept.NFTokenSellOffer = strings.Repeat("1", 64)
					accept.NFTokenBuyOffer = strings.Repeat("2", 64)
					accept.NFTokenBrokerFee = &tc.amount
					err = accept.Validate()
					if err == nil {
						err = accept.PreflightRules(rules.Build())
					}
					expected = ter.TesSUCCESS
					if value <= 0 {
						expected = ter.TemMALFORMED
					} else if enabled && tc.badAsset {
						expected = ter.TemBAD_CURRENCY
					}
					if expected == ter.TesSUCCESS {
						require.NoError(t, err)
					} else {
						result, ok := ter.AsResultError(err)
						require.True(t, ok)
						require.Equal(t, expected, result.Code)
					}
				})
			}
		}
	}
}
