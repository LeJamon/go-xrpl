package query

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestAccountOffersMPTAmounts(t *testing.T) {
	issuer, id := addressFromBytes(t, 0xA0)
	owner, _ := addressFromBytes(t, 0x20)
	x := fmt.Sprintf("%X", keylet.MakeMPTID(3, id))
	y := fmt.Sprintf("%X", keylet.MakeMPTID(4, id))
	gets := state.NewMPTAmountWithIssuanceID(15, issuer, x)
	pays := state.NewMPTAmountWithIssuanceID(13, issuer, y)
	xrp := tx.NewXRPAmount(15_000_000)
	wantGets := map[string]string{"mpt_issuance_id": x, "value": "15"}
	wantPays := map[string]string{"mpt_issuance_id": y, "value": "13"}

	for _, tc := range []struct {
		name               string
		gets, pays         tx.Amount
		wantGets, wantPays any
	}{
		{"gets", gets, xrp, wantGets, "15000000"},
		{"pays", xrp, pays, "15000000", wantPays},
		{"both", gets, pays, wantGets, wantPays},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			insertAccountRoot(t, l, owner, 1_000_000_000, 0)
			insertOffer(t, l, owner, 1, tc.pays, tc.gets)

			result, err := AccountOffers(t.Context(), l, false, owner, 0, "")
			require.NoError(t, err)
			require.Len(t, result.Offers, 1)
			require.Equal(t, tc.wantGets, result.Offers[0].TakerGets)
			require.Equal(t, tc.wantPays, result.Offers[0].TakerPays)
		})
	}
}
