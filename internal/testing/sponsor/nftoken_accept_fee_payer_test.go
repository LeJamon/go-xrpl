package sponsor_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	sponsortx "github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	trustsettx "github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/keylet"
)

// The buy-offer owner's funds are checked before the fee is charged, so a
// buyer who also pays the fee as delegate or fee sponsor needs only the price.
func TestNFTokenAcceptBuyOfferFeePaidByBuyer(t *testing.T) {
	const price = 1_000_000
	for _, payer := range []string{"delegate", "sponsor"} {
		for _, tc := range []struct {
			name      string
			shortfall uint64
			buyerPage bool
			want      ter.Result
		}{
			{name: "BelowPrice", shortfall: 1, buyerPage: true, want: ter.TecINSUFFICIENT_FUNDS},
			{name: "ExactPriceWithPage", buyerPage: true, want: ter.TesSUCCESS},
			{name: "ExactPriceWithoutPage", want: ter.TecINSUFFICIENT_RESERVE},
		} {
			t.Run(payer+"/"+tc.name, func(t *testing.T) {
				env, seller, _, buyer, _ := sponsorEnv(t)
				if payer == "delegate" {
					grantDelegatePermission(t, env, seller, buyer, "NFTokenAcceptOffer")
				}

				tokenIDHex := nft.GetNextNFTokenID(env, seller, 0, nftoken.NFTokenFlagTransferable, 0)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(seller, 0).Transferable().Build()))
				if tc.buyerPage {
					jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(buyer, 0).Build()))
				}
				env.Close()
				offerID := nft.GetOfferIndex(env, buyer)
				offerKey := keylet.NFTokenOffer(buyer.ID, env.Seq(buyer))
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(
					buyer, tokenIDHex, tx.NewXRPAmount(price), seller).Build()))
				env.Close()

				ownerCount := accountState(t, env, buyer).OwnerCount
				reserve := env.ReserveBase() + uint64(ownerCount)*env.ReserveIncrement()
				setAccountBalance(t, env, buyer, reserve+price-tc.shortfall)
				buyerBefore := env.Balance(buyer)
				sellerBefore := env.Balance(seller)

				accept := nft.NFTokenAcceptBuyOffer(seller, offerID).Build()
				common := accept.GetCommon()
				common.Fee = "10"
				var result jtx.TxResult
				if payer == "delegate" {
					common.Delegate = buyer.Address
					result = env.SubmitSignedWith(accept, buyer)
				} else {
					common.Sponsor = buyer.Address
					flags := tx.SpfSponsorFee
					common.SponsorFlags = &flags
					attachSponsorSignature(t, env, accept, seller, buyer)
					result = env.SubmitSigned(accept)
				}
				require.Equal(t, tc.want, result.Result)
				require.Equal(t, uint64(10), result.Fee)
				env.Close()

				if tc.want != ter.TesSUCCESS {
					require.Equal(t, buyerBefore-10, env.Balance(buyer))
					require.Equal(t, sellerBefore, env.Balance(seller))
					require.True(t, env.LedgerEntryExists(offerKey))
					return
				}
				require.Equal(t, buyerBefore-10-price, env.Balance(buyer))
				require.Equal(t, sellerBefore+price, env.Balance(seller))
				require.False(t, env.LedgerEntryExists(offerKey))
				require.Equal(t, ownerCount-1, accountState(t, env, buyer).OwnerCount)
			})
		}
	}
}

func TestNFTokenAcceptReleasesSponsoredBuyerLine(t *testing.T) {
	for _, acceptedBy := range []string{"buyer", "seller", "broker"} {
		t.Run(acceptedBy, func(t *testing.T) {
			env, buyer, seller, issuer, other := sponsorEnv(t)
			submitter := buyer
			lineSponsor := other
			switch acceptedBy {
			case "seller":
				submitter = seller
				lineSponsor = seller
			case "broker":
				submitter = other
			}
			require.Equal(t, "tesSUCCESS", env.Submit(trustsettx.NewTrustSet(buyer.Address, tx.NewIssuedAmountFromFloat64(100, "USD", issuer.Address))).Code)
			require.Equal(t, "tesSUCCESS", env.Submit(trustsettx.NewTrustSet(seller.Address, tx.NewIssuedAmountFromFloat64(100, "USD", issuer.Address))).Code)
			env.Close()
			env.PayIOU(issuer, buyer, issuer, "USD", 50)
			require.Equal(t, "tesSUCCESS", env.Submit(trustsettx.NewTrustSet(buyer.Address, tx.NewIssuedAmountFromFloat64(0, "USD", issuer.Address))).Code)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(buyer, 0).Build()))
			env.Close()
			lineKey := keylet.Line(buyer.ID, issuer.ID, "USD")
			remaining := int32(1)
			require.Equal(t, "tesSUCCESS", setSponsorship(env, lineSponsor, buyer, 0, &remaining).Code)
			require.Equal(t, "tesSUCCESS", transferObject(env, buyer, lineKey, lineSponsor, sponsortx.SponsorshipTransferFlagCreate).Code)
			env.Close()

			tokenIDHex := nft.GetNextNFTokenID(env, seller, 0, nftoken.NFTokenFlagTransferable, 0)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(seller, 0).Transferable().Build()))
			env.Close()
			price := tx.NewIssuedAmountFromFloat64(50, "USD", issuer.Address)
			accept := nft.NFTokenAcceptOffer(submitter)
			if acceptedBy != "seller" {
				accept.SellOffer(nft.GetOfferIndex(env, seller))
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(seller, tokenIDHex, price).Build()))
			}
			if acceptedBy != "buyer" {
				accept.BuyOffer(nft.GetOfferIndex(env, buyer))
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, tokenIDHex, price, seller).Build()))
			}
			env.Close()

			buyerBefore := accountState(t, env, buyer)
			submitterBefore := accountState(t, env, submitter)
			require.Equal(t, uint32(1), buyerBefore.SponsoredOwnerCount)
			require.Equal(t, uint32(1), accountState(t, env, lineSponsor).SponsoringOwnerCount)
			result := env.Submit(accept.Build())

			require.Equal(t, ter.TesSUCCESS, result.Result)
			require.Equal(t, "tesSUCCESS", result.Metadata.TransactionResult.String())
			require.Equal(t, uint64(10), result.Fee)
			submitterAfter := accountState(t, env, submitter)
			require.Equal(t, submitterBefore.Sequence+1, submitterAfter.Sequence)
			require.Equal(t, submitterBefore.Balance-result.Fee, submitterAfter.Balance)
			require.False(t, env.TrustLineExists(buyer, issuer, "USD"))
			buyerAfter := accountState(t, env, buyer)
			releasedObjects := uint32(1)
			if acceptedBy != "buyer" {
				releasedObjects = 2
			}
			require.Equal(t, buyerBefore.OwnerCount-releasedObjects, buyerAfter.OwnerCount)
			require.Zero(t, buyerAfter.SponsoredOwnerCount)
			require.Zero(t, accountState(t, env, lineSponsor).SponsoringOwnerCount)
			require.Equal(t, issuer.IOU("USD", 50), *env.IOUBalance(seller, issuer, "USD"))
		})
	}
}

func TestBrokeredNFTokenAcceptBuyerPaysTransactionFee(t *testing.T) {
	const price = 1_000_000
	for _, tc := range []struct {
		name string
		open bool
		want ter.Result
	}{
		{"closed", false, ter.TecFAILED_PROCESSING},
		{"open", true, ter.TelFAILED_PROCESSING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, seller, broker, buyer, _ := sponsorEnv(t)
			grantDelegatePermission(t, env, broker, buyer, "NFTokenAcceptOffer")
			tokenID := nft.GetNextNFTokenID(env, seller, 0, nftoken.NFTokenFlagTransferable, 0)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(seller, 0).Transferable().Build()))
			env.Close()

			ask := nft.GetOfferIndex(env, seller)
			askKey := keylet.NFTokenOffer(seller.ID, env.Seq(seller))
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(seller, tokenID, tx.NewXRPAmount(price-1)).Build()))
			bid := nft.GetOfferIndex(env, buyer)
			bidKey := keylet.NFTokenOffer(buyer.ID, env.Seq(buyer))
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, tokenID, tx.NewXRPAmount(price), seller).Build()))
			env.Close()

			reserve := env.ReserveBase() + uint64(env.OwnerCount(buyer))*env.ReserveIncrement()
			balance, fee := reserve+price, reserve+1
			setAccountBalance(t, env, buyer, balance)
			env.SetOpenLedger(tc.open)
			env.SetViewOpen(tc.open)
			accept := nft.NFTokenBrokeredSale(broker, ask, bid).BrokerFee(tx.NewXRPAmount(1)).Build()
			accept.GetCommon().Delegate = buyer.Address
			accept.GetCommon().Fee = strconv.FormatUint(fee, 10)
			sellerBefore, brokerBefore := env.Balance(seller), env.Balance(broker)
			result := env.SubmitSignedWith(accept, buyer)

			require.Equal(t, tc.want, result.Result)
			require.Equal(t, !tc.open, result.Applied)
			if tc.open {
				require.Zero(t, result.Fee)
			} else {
				require.Equal(t, fee, result.Fee)
			}
			require.Equal(t, balance-result.Fee, env.Balance(buyer))
			require.Equal(t, sellerBefore, env.Balance(seller))
			require.Equal(t, brokerBefore, env.Balance(broker))
			require.True(t, env.LedgerEntryExists(askKey))
			require.True(t, env.LedgerEntryExists(bidKey))
		})
	}
}

func TestNFTokenAcceptReleasesSponsoredTrustLine(t *testing.T) {
	for _, mode := range []string{"direct sell", "direct buy", "brokered"} {
		t.Run(mode, func(t *testing.T) {
			env, buyer, seller, broker, issuer := sponsorEnv(t)
			sponsor := broker
			if mode == "direct buy" {
				sponsor = seller
			}
			remaining := int32(1)
			jtx.RequireTxSuccess(t, setSponsorship(env, sponsor, buyer, 0, &remaining))
			price := issuer.IOU("USD", 10)
			line := trustset.TrustSet(buyer, price).Build()
			line.GetCommon().Sponsor = sponsor.Address
			flags := tx.SpfSponsorReserve
			line.GetCommon().SponsorFlags = &flags
			jtx.RequireTxSuccess(t, env.Submit(line))
			jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(seller, price).Build()))
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(issuer, buyer, price).Build()))
			jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(buyer, issuer.IOU("USD", 0)).Build()))
			env.Close()
			require.Equal(t, uint32(1), accountState(t, env, buyer).SponsoredOwnerCount)
			require.Equal(t, uint32(1), accountState(t, env, sponsor).SponsoringOwnerCount)

			tokenID := nft.GetNextNFTokenID(env, seller, 0, nftoken.NFTokenFlagTransferable, 0)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(seller, 0).Transferable().Build()))
			var ask, bid string
			if mode != "direct buy" {
				ask = nft.GetOfferIndex(env, seller)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(seller, tokenID, price).Build()))
			}
			if mode != "direct sell" {
				bid = nft.GetOfferIndex(env, buyer)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, tokenID, price, seller).Build()))
			}
			env.Close()

			var accept tx.Transaction
			switch mode {
			case "direct sell":
				accept = nft.NFTokenAcceptSellOffer(buyer, ask).Build()
			case "direct buy":
				accept = nft.NFTokenAcceptBuyOffer(seller, bid).Build()
			case "brokered":
				accept = nft.NFTokenBrokeredSale(broker, ask, bid).Build()
			}
			jtx.RequireTxSuccess(t, env.Submit(accept))
			env.Close()
			require.False(t, env.LedgerEntryExists(keylet.Line(buyer.ID, issuer.ID, "USD")))
			require.Zero(t, accountState(t, env, buyer).SponsoredOwnerCount)
			require.Zero(t, accountState(t, env, sponsor).SponsoringOwnerCount)
			require.Equal(t, 10.0, env.BalanceIOU(seller, "USD", issuer))
		})
	}
}
