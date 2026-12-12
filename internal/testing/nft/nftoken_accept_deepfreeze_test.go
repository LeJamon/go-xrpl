package nft_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func TestNFTokenAcceptOfferRestrictedTrustLinePreclaim(t *testing.T) {
	for _, tc := range []struct {
		mode, holder, restriction string
		want                      ter.Result
	}{
		{"direct sell", "seller", "issuer freeze", ter.TecFROZEN},
		{"direct sell", "seller", "holder freeze", ter.TecFROZEN},
		{"direct sell", "buyer", "issuer freeze", ter.TecINSUFFICIENT_FUNDS},
		{"direct buy", "seller", "issuer freeze", ter.TecFROZEN},
		{"direct buy", "buyer", "issuer freeze", ter.TecINSUFFICIENT_FUNDS},
		{"brokered", "seller", "issuer freeze", ter.TecFROZEN},
		{"brokered", "buyer", "issuer freeze", ter.TecINSUFFICIENT_FUNDS},
		{"brokered", "broker", "issuer freeze", ter.TecFROZEN},
		{"direct sell", "minter", "issuer freeze", ter.TecFROZEN},
		{"brokered", "minter", "issuer freeze", ter.TecFROZEN},
		{"direct buy", "minter", "unauthorized", ter.TecNO_AUTH},
		{"brokered", "minter", "unauthorized", ter.TecNO_AUTH},
	} {
		t.Run(tc.mode+"/"+tc.holder+"/"+tc.restriction, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			gw := jtx.NewAccount("gateway")
			minter, seller := jtx.NewAccount("minter"), jtx.NewAccount("seller")
			buyer, broker := jtx.NewAccount("buyer"), jtx.NewAccount("broker")
			env.Fund(gw, minter, seller, buyer, broker)
			env.Close()

			requireAuth := tc.restriction == "unauthorized"
			if requireAuth {
				jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(gw).RequireAuth().Build()))
			}
			var holder *jtx.Account
			for _, account := range []*jtx.Account{minter, seller, buyer, broker} {
				jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(account, gw.IOU("USD", 1000)).Build()))
				if account.Name == tc.holder {
					holder = account
				} else if requireAuth {
					jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(gw, account.IOU("USD", 0)).SetAuth().Build()))
				}
			}
			require.NotNil(t, holder)
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, buyer, gw.IOU("USD", 100)).Build()))
			env.Close()

			tokenID, giveaway := mintAndOfferNFT(env, minter, tx.NewXRPAmount(1), 1)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenAcceptSellOffer(seller, giveaway).Build()))
			env.Close()

			var sellOffer, buyOffer string
			if tc.mode != "direct buy" {
				sellOffer = nft.GetOfferIndex(env, seller)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(seller, tokenID, gw.IOU("USD", 10)).Build()))
			}
			if tc.mode != "direct sell" {
				buyOffer = nft.GetOfferIndex(env, buyer)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, tokenID, gw.IOU("USD", 11), seller).Build()))
			}
			env.Close()

			switch tc.restriction {
			case "issuer freeze":
				jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(gw, holder.IOU("USD", 0)).Freeze().DeepFreeze().Build()))
			case "holder freeze":
				jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(holder, gw.IOU("USD", 1000)).Freeze().DeepFreeze().Build()))
			}
			env.Close()

			var accept tx.Transaction
			switch tc.mode {
			case "direct buy":
				accept = nft.NFTokenAcceptBuyOffer(seller, buyOffer).Build()
			case "direct sell":
				accept = nft.NFTokenAcceptSellOffer(buyer, sellOffer).Build()
			case "brokered":
				accept = nft.NFTokenBrokeredSale(broker, sellOffer, buyOffer).BrokerFee(gw.IOU("USD", 1)).Build()
			}
			result := env.SubmitWithFlags(accept, tx.TapRETRY)
			require.Equal(t, tc.want, result.Result)
			require.False(t, result.ApplyInvoked)
			require.False(t, result.Applied)
			require.Zero(t, result.Fee)
		})
	}
}
