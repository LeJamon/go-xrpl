package query

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
)

func TestBookOffersCurrencySpellings(t *testing.T) {
	const custom = "ABCDEF6789ABCDEF9876543210ABCDEF98765432"
	for _, tc := range []struct {
		code    string
		aliases []string
	}{
		{"USD", []string{"0000000000000000000000005553440000000000"}},
		{custom, []string{strings.ToLower(custom), "abcdef6789ABCDEF9876543210ABCDEF98765432"}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			l := newTestLedger(t)
			issuer, _ := addressFromBytes(t, 0x10)
			full, _ := addressFromBytes(t, 0x20)
			partial, _ := addressFromBytes(t, 0x30)
			for _, addr := range []string{issuer, full, partial} {
				insertAccountRoot(t, l, addr, 1_000_000_000, 0)
			}
			insertTrustLine(t, l, full, issuer, tc.code, "50")
			insertTrustLine(t, l, partial, issuer, tc.code, "4")
			domain := [32]byte{0xAB}
			xrp := tx.NewXRPAmount(20_000_000)
			amount := func(currency string) tx.Amount { return state.NewIssuedAmountFromFloat64(20, currency, issuer) }
			iou := amount(tc.code)
			for _, owner := range []string{full, partial, issuer} {
				insertOffer(t, l, owner, 1, xrp, iou)
				insertPermissionedOffer(t, l, owner, 2, xrp, iou, domain)
			}
			insertOffer(t, l, full, 3, iou, xrp)
			query := func(gets, pays tx.Amount, scope string) []BookOffer {
				t.Helper()
				result, err := BookOffers(t.Context(), l, true, gets, pays, "", scope, 10, "", false)
				require.NoError(t, err)
				return result.Offers
			}
			for _, scope := range []string{"", fmt.Sprintf("%X", domain)} {
				want := query(iou, xrp, scope)
				require.Len(t, want, 3)
				require.Equal(t, "50", want[0].OwnerFunds)
				require.Nil(t, want[0].TakerGetsFunded)
				require.Equal(t, "4", want[1].OwnerFunds)
				require.Equal(t, map[string]string{"currency": tc.code, "issuer": issuer, "value": "4"}, want[1].TakerGetsFunded)
				require.Equal(t, "4000000", want[1].TakerPaysFunded)
				require.Equal(t, "20", want[2].OwnerFunds)
				for _, alias := range tc.aliases {
					require.Equal(t, want, query(amount(alias), xrp, scope))
				}
			}
			reverse := query(xrp, iou, "")
			require.Len(t, reverse, 1)
			for _, alias := range tc.aliases {
				require.Equal(t, reverse, query(xrp, amount(alias), ""))
			}
			require.Empty(t, query(amount("usd"), xrp, ""))
		})
	}
}
