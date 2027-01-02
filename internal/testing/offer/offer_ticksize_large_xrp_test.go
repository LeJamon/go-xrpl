package offer

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestOffer_TickSizeLargeXRPTakerPays(t *testing.T) {
	const below, above = 90_000_000_000_000_000, 99_000_000_000_000_000

	gw := jtx.NewAccount("gateway")
	farPrice := jtx.USD(gw, 400)
	nearPrice := tx.NewIssuedAmount(5_000_000_000_000_000, -22, "USD", gw.Address)

	for _, tc := range []struct {
		name        string
		mptokensV2  bool
		drops       int64
		fromIssuer  bool
		makerPays   tx.Amount
		wantResult  string
		wantCrossed bool
		wantPays    int64
		wantGets    string
	}{
		{name: "below, no cross", drops: below, makerPays: farPrice, wantResult: "tesSUCCESS", wantPays: below, wantGets: "90"},
		{name: "above, no cross", drops: above, makerPays: farPrice, wantResult: "tefINTERNAL"},
		{name: "above, issuer", drops: above, fromIssuer: true, makerPays: farPrice, wantResult: "tecUNFUNDED_OFFER"},
		{name: "below, cross", drops: below, makerPays: nearPrice, wantResult: "tesSUCCESS", wantCrossed: true, wantPays: 89_999_999_000_000_000, wantGets: "89.999999"},
		{name: "above, cross", drops: above, makerPays: nearPrice, wantResult: "tesSUCCESS", wantCrossed: true, wantPays: 98_999_999_000_000_000, wantGets: "85.46743987378809"},
		{name: "above, no cross, MPTokensV2", mptokensV2: true, drops: above, makerPays: farPrice, wantResult: "tesSUCCESS", wantPays: above, wantGets: "99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnvWithFeatures(t, nil)
			if tc.mptokensV2 {
				env.EnableFeature("MPTokensV2")
			} else {
				env.DisableFeature("MPTokensV2")
			}
			maker, holder := jtx.NewAccount("maker"), jtx.NewAccount("holder")
			for _, account := range []*jtx.Account{gw, maker, holder} {
				env.FundAmount(account, uint64(jtx.XRP(100000)))
			}
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(gw).TickSize(5).Build()))
			env.Trust(maker, jtx.USD(gw, 1000000))
			env.Trust(holder, jtx.USD(gw, 1000000))
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, holder, jtx.USD(gw, 500)).Build()))
			jtx.RequireTxSuccess(t, env.Submit(OfferCreate(maker, tc.makerPays, tx.NewXRPAmount(1_000_000_000)).Build()))
			env.Close()

			taker := holder
			if tc.fromIssuer {
				taker = gw
			}
			seq := env.Seq(taker)
			takerGets := tx.NewIssuedAmount(tc.drops/10, -14, "USD", gw.Address)
			result := env.Submit(OfferCreate(taker, tx.NewXRPAmount(tc.drops), takerGets).Build())
			env.Close()

			require.Equal(t, tc.wantResult, result.Code)
			wantSeq := seq + 1
			if tc.wantResult == "tefINTERNAL" {
				wantSeq = seq
			}
			require.Equal(t, wantSeq, env.Seq(taker))
			if tc.wantCrossed {
				require.Zero(t, CountOffers(env, maker))
			} else {
				require.EqualValues(t, 1, CountOffers(env, maker))
			}
			offer := GetOffer(env, taker, seq)
			if tc.wantGets == "" {
				require.Nil(t, offer)
				return
			}
			require.NotNil(t, offer)
			require.Equal(t, tc.wantPays, offer.TakerPays.Drops())
			require.Equal(t, tc.wantGets, offer.TakerGets.Value())
		})
	}
}
