package amm_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	ammtest "github.com/LeJamon/go-xrpl/internal/testing/amm"
	checktest "github.com/LeJamon/go-xrpl/internal/testing/check"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	nfttest "github.com/LeJamon/go-xrpl/internal/testing/nft"
	offertest "github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	paymenttx "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

type lpAuthPool struct {
	env            *ammtest.AMMTestEnv
	gw2            *jtx.Account
	eur2           tx.Asset
	asset1, asset2 tx.Asset
	pool           *jtx.Account
}

func newLPAuthEnv(t *testing.T, cleanup bool, features ...string) *ammtest.AMMTestEnv {
	t.Helper()
	env := ammtest.NewAMMTestEnv(t)
	for _, feature := range features {
		env.EnableFeature(feature)
	}
	if cleanup {
		env.EnableFeature("fixCleanup3_5_0")
	} else {
		env.DisableFeature("fixCleanup3_5_0")
	}
	env.Close()
	return env
}

func setupRequireAuthPool(t *testing.T, env *ammtest.AMMTestEnv, restrictedFirst bool) *lpAuthPool {
	t.Helper()
	gw2 := jtx.NewAccount("gw2")
	for _, account := range []*jtx.Account{env.GW, env.Alice, env.Bob, env.Carol, gw2} {
		env.FundAmount(account, uint64(jtx.XRP(30_000)))
	}
	env.Close()
	for _, account := range []*jtx.Account{env.Alice, env.Bob, env.Carol} {
		env.Trust(account, env.GW, "USD", 40_000)
	}
	env.Close()
	for _, account := range []*jtx.Account{env.Alice, env.Bob, env.Carol} {
		env.PayIOU(env.GW, account, "USD", 20_000)
	}
	env.Close()
	env.EnableRequireAuth(gw2)
	env.Close()

	env.AuthorizeTrustLine(gw2, env.Alice, "EUR")
	env.Trust(env.Alice, gw2, "EUR", 20_000)
	env.Close()
	env.PayIOU(gw2, env.Alice, "EUR", 10_000)
	env.Close()

	eur2 := tx.Asset{Currency: "EUR", Issuer: gw2.Address}
	asset1, asset2 := env.USD, eur2
	if restrictedFirst {
		asset1, asset2 = asset2, asset1
	}
	jtx.RequireTxSuccess(t, env.Submit(ammtest.AMMCreate(env.Alice, lpAuthAmount(asset1, 10_000), lpAuthAmount(asset2, 10_000)).Build()))
	env.Close()
	return &lpAuthPool{env: env, gw2: gw2, eur2: eur2, asset1: asset1, asset2: asset2, pool: env.ReadAMMAccount(asset1, asset2)}
}

func lpAuthAmount(asset tx.Asset, value float64) tx.Amount {
	return tx.NewIssuedAmountFromFloat64(value, asset.Currency, asset.Issuer)
}

func (p *lpAuthPool) lp(value float64) tx.Amount {
	return p.env.LPTokenAmountFromLedger(p.asset1, p.asset2, value)
}

func (p *lpAuthPool) eur(value float64) tx.Amount {
	return lpAuthAmount(p.eur2, value)
}

func (p *lpAuthPool) authorize(t *testing.T, holder *jtx.Account) {
	t.Helper()
	p.env.AuthorizeTrustLine(p.gw2, holder, "EUR")
	p.env.TestEnv.Trust(holder, p.eur(100))
	p.env.TestEnv.Trust(holder, p.lp(1_000_000))
	p.env.Close()
}

func (p *lpAuthPool) revokeAlice(t *testing.T) {
	t.Helper()
	p.env.TestEnv.Trust(p.env.Alice, p.eur(0))
	p.env.Close()
	require.False(t, p.env.TrustLineExists(p.env.Alice, p.gw2, "EUR"))
}

func (p *lpAuthPool) requireLPHolding(t *testing.T, holder *jtx.Account, value float64) {
	t.Helper()
	requireAMMIOUBalance(t, p.env.TestEnv, holder, p.pool, p.lp(0).Currency, value)
}

func (p *lpAuthPool) requireLPBalance(t *testing.T, value string) {
	t.Helper()
	require.Equal(t, value, p.env.ReadAMMData(p.asset1, p.asset2).LPTokenBalance.Value())
}

func requireTER(t *testing.T, result jtx.TxResult, code ter.Result) {
	t.Helper()
	if code == ter.TesSUCCESS {
		jtx.RequireTxSuccess(t, result)
		return
	}
	jtx.RequireTxClaimed(t, result, code.String())
}

func forCleanup350(t *testing.T, test func(t *testing.T, cleanup bool)) {
	for _, cleanup := range []bool{true, false} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			test(t, cleanup)
		})
	}
}

func crossThenRevokeEur2(t *testing.T, p *lpAuthPool, cleanup bool, wants, gives tx.Amount, bobHolds func() tx.Amount) {
	t.Helper()
	env := p.env
	p.authorize(t, env.Bob)
	require.NoError(t, payAmount(t, env, env.Alice, env.Bob, scaleAmount(wants, 3)))
	env.Close()

	start := bobHolds()
	jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, scaleAmount(wants, 2), scaleAmount(gives, 2)).Build()))
	env.Close()

	jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, gives, wants).Build()))
	env.Close()
	requireAmountEqual(t, addAmount(start, gives), bobHolds())
	jtx.RequireOffers(t, env.TestEnv, env.Alice, 1)
	jtx.RequireOffers(t, env.TestEnv, env.Bob, 0)

	p.revokeAlice(t)

	jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, gives, wants).Build()))
	env.Close()
	jtx.RequireOffers(t, env.TestEnv, env.Alice, 0)
	if cleanup {
		jtx.RequireOffers(t, env.TestEnv, env.Bob, 1)
		requireAmountEqual(t, addAmount(start, gives), bobHolds())
		return
	}
	jtx.RequireOffers(t, env.TestEnv, env.Bob, 0)
	requireAmountEqual(t, addAmount(addAmount(start, gives), gives), bobHolds())
}

func payAmount(t *testing.T, env *ammtest.AMMTestEnv, from, to *jtx.Account, amount tx.Amount) error {
	t.Helper()
	result := env.Submit(payment.PayIssued(from, to, amount).Build())
	if !result.Success {
		return fmt.Errorf("payment failed: %s", result.Code)
	}
	return nil
}

func scaleAmount(amount tx.Amount, factor int64) tx.Amount {
	out := amount
	for i := int64(1); i < factor; i++ {
		out = addAmount(out, amount)
	}
	return out
}

func addAmount(a, b tx.Amount) tx.Amount {
	sum, err := a.Add(b)
	if err != nil {
		panic(err)
	}
	return sum
}

func requireAmountEqual(t *testing.T, want, got tx.Amount) {
	t.Helper()
	require.Zero(t, want.Compare(got), "want %s, got %s", want.Value(), got.Value())
}

func iouHolding(env *ammtest.AMMTestEnv, holder *jtx.Account, asset tx.Asset) func() tx.Amount {
	return func() tx.Amount {
		issuer, err := state.DecodeAccountID(asset.Issuer)
		if err != nil {
			panic(err)
		}
		balance, found := env.LookupIOUBalance(holder, &jtx.Account{ID: issuer, Address: asset.Issuer}, asset.Currency)
		if !found {
			return lpAuthAmount(asset, 0)
		}
		return *balance
	}
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthPayment
func TestLPTokenRequireAuthPayment(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		for _, restrictedFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("restrictedFirst=%t", restrictedFirst), func(t *testing.T) {
				env := newLPAuthEnv(t, cleanup)
				p := setupRequireAuthPool(t, env, restrictedFirst)
				env.TestEnv.Trust(env.Bob, p.lp(1_000_000))
				env.Close()

				if cleanup {
					requireTER(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, p.lp(100)).Build()), ter.TecNO_LINE)
					env.Close()

					env.TestEnv.Trust(env.Bob, p.eur(100))
					env.Close()
					requireTER(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, p.lp(100)).Build()), ter.TecNO_AUTH)
					env.Close()

					checkID := checktest.GetCheckID(env.Alice, env.Seq(env.Alice))
					jtx.RequireTxSuccess(t, env.Submit(checktest.CheckCreate(env.Alice, env.Bob, p.lp(100)).Build()))
					env.Close()
					requireTER(t, env.Submit(checktest.CheckCashAmount(env.Bob, checkID, p.lp(100)).Build()), ter.TecNO_AUTH)
					env.Close()

					env.AuthorizeTrustLine(p.gw2, env.Bob, "EUR")
					env.Close()
				}

				jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, p.lp(100)).Build()))
				env.Close()
				p.requireLPHolding(t, env.Bob, 100)
			})
		}
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthDivestPayment
func TestLPTokenRequireAuthDivestPayment(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		p.authorize(t, env.Bob)
		p.revokeAlice(t)

		result := env.Submit(payment.PayIssued(env.Alice, env.Bob, p.lp(100)).Build())
		env.Close()
		if cleanup {
			requireTER(t, result, ter.TecNO_LINE)
			return
		}
		jtx.RequireTxSuccess(t, result)
		p.requireLPHolding(t, env.Bob, 100)
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_900)
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthOffer
func TestLPTokenRequireAuthOffer(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		env.TestEnv.Trust(env.Bob, p.lp(1_000_000))
		env.TestEnv.Trust(env.Bob, p.eur(100))
		env.Close()

		if cleanup {
			requireTER(t, env.Submit(offertest.OfferCreate(env.Bob, p.lp(100), ammtest.XRPAmount(100)).Build()), ter.TecNO_AUTH)
			env.Close()
			requireTER(t, env.Submit(offertest.OfferCreate(env.Carol, p.lp(100), ammtest.XRPAmount(100)).Build()), ter.TecNO_LINE)
			env.Close()
			return
		}

		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, p.lp(100), ammtest.XRPAmount(100)).Build()))
		env.Close()
		jtx.RequireOffers(t, env.TestEnv, env.Bob, 1)

		env.EnableFeature("fixCleanup3_5_0")
		env.Close()

		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, ammtest.XRPAmount(100), p.lp(100)).Build()))
		env.Close()
		jtx.RequireOffers(t, env.TestEnv, env.Bob, 0)
		jtx.RequireOffers(t, env.TestEnv, env.Alice, 1)
		p.requireLPHolding(t, env.Bob, 0)
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthSellOffer
func TestLPTokenRequireAuthSellOffer(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		p.authorize(t, env.Bob)

		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, ammtest.XRPAmount(100), p.lp(100)).Build()))
		env.Close()
		p.revokeAlice(t)
		jtx.RequireOffers(t, env.TestEnv, env.Alice, 1)

		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, p.lp(100), ammtest.XRPAmount(100)).Build()))
		env.Close()
		jtx.RequireOffers(t, env.TestEnv, env.Alice, 0)
		if cleanup {
			jtx.RequireOffers(t, env.TestEnv, env.Bob, 1)
			p.requireLPHolding(t, env.Bob, 0)
			env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 10_000)
			return
		}
		jtx.RequireOffers(t, env.TestEnv, env.Bob, 0)
		p.requireLPHolding(t, env.Bob, 100)
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_900)
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthSellOfferUnauthorized
func TestLPTokenRequireAuthSellOfferUnauthorized(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		p.authorize(t, env.Bob)
		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, p.lp(100), ammtest.XRPAmount(100)).Build()))
		env.Close()
		jtx.RequireOffers(t, env.TestEnv, env.Bob, 1)

		p.revokeAlice(t)

		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, ammtest.XRPAmount(100), p.lp(100)).Build()))
		env.Close()
		if cleanup {
			jtx.RequireOffers(t, env.TestEnv, env.Alice, 1)
			jtx.RequireOffers(t, env.TestEnv, env.Bob, 1)
			p.requireLPHolding(t, env.Bob, 0)
			env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 10_000)
			return
		}
		jtx.RequireOffers(t, env.TestEnv, env.Alice, 0)
		jtx.RequireOffers(t, env.TestEnv, env.Bob, 0)
		p.requireLPHolding(t, env.Bob, 100)
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_900)
	})
}

func TestLPTokenRequireAuthOfferBehindFullTake(t *testing.T) {
	for _, bobXRP := range []int64{100, 50} {
		t.Run(fmt.Sprintf("bobPays=%d", bobXRP), func(t *testing.T) {
			forCleanup350(t, func(t *testing.T, cleanup bool) {
				env := newLPAuthEnv(t, false)
				p := setupRequireAuthPool(t, env, false)
				p.authorize(t, env.Carol)
				env.TestEnv.Trust(env.Bob, p.eur(100))
				env.TestEnv.Trust(env.Bob, p.lp(1_000_000))
				env.Close()
				jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Carol, p.lp(100), ammtest.XRPAmount(100)).Build()))
				env.Close()
				bobSeq := env.Seq(env.Bob)
				jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, p.lp(100), ammtest.XRPAmount(bobXRP)).Build()))
				env.Close()
				if cleanup {
					env.EnableFeature("fixCleanup3_5_0")
					env.Close()
				}
				bobOwned := env.OwnerCount(env.Bob)

				jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, ammtest.XRPAmount(100), p.lp(100)).Build()))
				env.Close()

				p.requireLPHolding(t, env.Carol, 100)
				jtx.RequireOffers(t, env.TestEnv, env.Carol, 0)
				jtx.RequireOffers(t, env.TestEnv, env.Alice, 0)
				requireOfferExists(t, env, env.Bob, bobSeq, !cleanup)
				if cleanup {
					bobOwned--
				}
				require.Equal(t, bobOwned, env.OwnerCount(env.Bob))
			})
		})
	}
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthPoolAssetStep
func TestLPTokenRequireAuthPoolAssetStep(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)

		require.Equal(t, ter.TesSUCCESS, mptutil.CheckLPTokenAuthorization(env.Ledger(), env.GW.ID, p.pool.ID, "USD", 0))
		require.Equal(t, ter.TecNO_LINE, mptutil.CheckLPTokenAuthorization(env.Ledger(), env.GW.ID, p.pool.ID, p.lp(0).Currency, 0))

		pay := payment.PayIssued(env.GW, env.Bob, lpAuthAmount(env.USD, 10)).
			Paths([][]paymenttx.PathStep{{{Account: p.pool.Address}}}).
			NoDirectRipple().
			Build()
		requireTER(t, env.Submit(pay), ter.TecPATH_DRY)
		env.Close()
		requireAMMIOUBalance(t, env.TestEnv, env.Bob, env.GW, "USD", 20_000)
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthLPTokenLPTokenBook
func TestLPTokenRequireAuthLPTokenLPTokenBook(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		for _, aliceGivesRestricted := range []bool{true, false} {
			t.Run(fmt.Sprintf("aliceGivesRestricted=%t", aliceGivesRestricted), func(t *testing.T) {
				env := newLPAuthEnv(t, cleanup)
				p := setupRequireAuthPool(t, env, false)
				jtx.RequireTxSuccess(t, env.Submit(ammtest.AMMCreate(env.Alice, ammtest.XRPAmount(10_000), lpAuthAmount(env.USD, 10_000)).Build()))
				env.Close()
				open := env.LPTokenAmountFromLedger(ammtest.XRP(), env.USD, 100)
				restricted := p.lp(100)
				env.TestEnv.Trust(env.Bob, env.LPTokenAmountFromLedger(ammtest.XRP(), env.USD, 1_000_000))
				env.Close()
				if aliceGivesRestricted {
					crossThenRevokeEur2(t, p, cleanup, open, restricted, iouHolding(env, env.Bob, lpAsset(restricted)))
					return
				}
				crossThenRevokeEur2(t, p, cleanup, restricted, open, iouHolding(env, env.Bob, lpAsset(open)))
			})
		}
	})
}

func lpAsset(amount tx.Amount) tx.Asset {
	return tx.Asset{Currency: amount.Currency, Issuer: amount.Issuer}
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthLPTokenIOUBook
func TestLPTokenRequireAuthLPTokenIOUBook(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		for _, aliceGivesLPToken := range []bool{true, false} {
			t.Run(fmt.Sprintf("aliceGivesLPToken=%t", aliceGivesLPToken), func(t *testing.T) {
				env := newLPAuthEnv(t, cleanup)
				p := setupRequireAuthPool(t, env, false)
				lpt := p.lp(100)
				usd := lpAuthAmount(env.USD, 100)
				if aliceGivesLPToken {
					crossThenRevokeEur2(t, p, cleanup, usd, lpt, iouHolding(env, env.Bob, lpAsset(lpt)))
					return
				}
				crossThenRevokeEur2(t, p, cleanup, lpt, usd, iouHolding(env, env.Bob, env.USD))
			})
		}
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthLPTokenMPTBook
func TestLPTokenRequireAuthLPTokenMPTBook(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		for _, testCase := range []string{"aliceGivesLPToken", "aliceGivesMPT", "mptUnauthorized"} {
			t.Run(testCase, func(t *testing.T) {
				env := newLPAuthEnv(t, cleanup, "MPTokensV2")
				p := setupRequireAuthPool(t, env, false)
				btc := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
				maxAmt := uint64(1_000_000)
				btc.Create(mpttest.CreateOpts{MaxAmt: &maxAmt, Flags: mpttest.TfMPTRequireAuth | mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer})
				for _, holder := range []*jtx.Account{env.Alice, env.Bob} {
					btc.Authorize(mpttest.AuthorizeOpts{Account: holder})
					btc.Authorize(mpttest.AuthorizeOpts{Holder: holder})
					btc.Pay(env.GW, holder, 10_000)
				}
				env.Close()
				lpt := p.lp(100)
				mpt := btc.MPTAmount(100)
				bobMPT := func() tx.Amount {
					return btc.MPTAmount(int64(readAMMClawbackMPToken(t, env, btc.IssuanceID(), env.Bob).MPTAmount))
				}
				switch testCase {
				case "aliceGivesLPToken":
					crossThenRevokeEur2(t, p, cleanup, mpt, lpt, iouHolding(env, env.Bob, lpAsset(lpt)))
					return
				case "aliceGivesMPT":
					crossThenRevokeEur2(t, p, cleanup, lpt, mpt, bobMPT)
					return
				}

				p.authorize(t, env.Bob)
				require.NoError(t, payAmount(t, env, env.Alice, env.Bob, scaleAmount(lpt, 2)))
				env.Close()
				jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, lpt, mpt).Build()))
				env.Close()
				btc.Authorize(mpttest.AuthorizeOpts{Holder: env.Alice, Flags: mpttest.TfMPTUnauthorize})

				jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Bob, mpt, lpt).Build()))
				env.Close()
				jtx.RequireOffers(t, env.TestEnv, env.Alice, 0)
				jtx.RequireOffers(t, env.TestEnv, env.Bob, 1)
				btc.RequireMPTokenAmount(env.Bob, 10_000)
			})
		}
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthNFTOffer
func TestLPTokenRequireAuthNFTOffer(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		env.TestEnv.Trust(env.Carol, p.lp(1_000_000))
		env.Close()
		nftID := nfttest.GetNextNFTokenID(env.TestEnv, env.Carol, 0, nftTransferable, 0)
		jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenMint(env.Carol, 0).Transferable().Build()))
		env.Close()

		if cleanup {
			requireTER(t, env.Submit(nfttest.NFTokenCreateSellOffer(env.Carol, nftID, p.lp(10)).Build()), ter.TecNO_LINE)
			env.Close()

			env.AuthorizeTrustLine(p.gw2, env.Carol, "EUR")
			env.Close()
			sellOffer := nfttest.GetOfferIndex(env.TestEnv, env.Carol)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateSellOffer(env.Carol, nftID, p.lp(10)).Build()))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenAcceptSellOffer(env.Alice, sellOffer).Build()))
			env.Close()
		} else {
			sellOffer := nfttest.GetOfferIndex(env.TestEnv, env.Carol)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateSellOffer(env.Carol, nftID, p.lp(10)).Build()))
			env.Close()

			env.EnableFeature("fixCleanup3_5_0")
			env.Close()
			requireTER(t, env.Submit(nfttest.NFTokenAcceptSellOffer(env.Alice, sellOffer).Build()), ter.TecNO_LINE)
			env.Close()

			env.AuthorizeTrustLine(p.gw2, env.Carol, "EUR")
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenAcceptSellOffer(env.Alice, sellOffer).Build()))
			env.Close()
		}
		p.requireLPHolding(t, env.Carol, 10)
	})
}

const nftTransferable = uint16(0x0008)

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthNFTPayer
func TestLPTokenRequireAuthNFTPayer(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		p.authorize(t, env.Carol)
		buyNFT := nfttest.GetNextNFTokenID(env.TestEnv, env.Carol, 0, nftTransferable, 0)
		jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenMint(env.Carol, 0).Transferable().Build()))
		env.Close()
		sellNFT := nfttest.GetNextNFTokenID(env.TestEnv, env.Carol, 0, nftTransferable, 0)
		jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenMint(env.Carol, 0).Transferable().Build()))
		env.Close()

		buyOffer := nfttest.GetOfferIndex(env.TestEnv, env.Alice)
		jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateBuyOffer(env.Alice, buyNFT, p.lp(10), env.Carol).Build()))
		env.Close()
		sellOffer := nfttest.GetOfferIndex(env.TestEnv, env.Carol)
		jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateSellOffer(env.Carol, sellNFT, p.lp(10)).Build()))
		env.Close()
		p.revokeAlice(t)

		rejected := ter.TesSUCCESS
		if cleanup {
			rejected = ter.TecNO_LINE
		}
		requireTER(t, env.Submit(nfttest.NFTokenCreateBuyOffer(env.Alice, buyNFT, p.lp(10), env.Carol).Build()), rejected)
		env.Close()
		requireTER(t, env.Submit(nfttest.NFTokenAcceptBuyOffer(env.Carol, buyOffer).Build()), rejected)
		env.Close()
		requireTER(t, env.Submit(nfttest.NFTokenAcceptSellOffer(env.Alice, sellOffer).Build()), rejected)
		env.Close()
		if cleanup {
			p.requireLPHolding(t, env.Carol, 0)
			env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 10_000)
			return
		}
		p.requireLPHolding(t, env.Carol, 20)
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_980)
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthNFTModes
func TestLPTokenRequireAuthNFTModes(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		rejected := ter.TesSUCCESS
		if cleanup {
			rejected = ter.TecNO_LINE
		}
		holding := func(gated, open float64) float64 {
			if cleanup {
				return gated
			}
			return open
		}
		p.authorize(t, env.Bob)
		env.TestEnv.Trust(env.Carol, p.lp(1_000_000))
		env.Close()

		t.Run("buy offer", func(t *testing.T) {
			nftID := nfttest.GetNextNFTokenID(env.TestEnv, env.Carol, 0, nftTransferable, 0)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenMint(env.Carol, 0).Transferable().Build()))
			env.Close()
			buyOffer := nfttest.GetOfferIndex(env.TestEnv, env.Alice)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateBuyOffer(env.Alice, nftID, p.lp(10), env.Carol).Build()))
			env.Close()
			requireTER(t, env.Submit(nfttest.NFTokenAcceptBuyOffer(env.Carol, buyOffer).Build()), rejected)
			env.Close()
			p.requireLPHolding(t, env.Carol, holding(0, 10))
		})

		t.Run("broker fee", func(t *testing.T) {
			nftID := nfttest.GetNextNFTokenID(env.TestEnv, env.Bob, 0, nftTransferable, 0)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenMint(env.Bob, 0).Transferable().Build()))
			env.Close()
			sellOffer := nfttest.GetOfferIndex(env.TestEnv, env.Bob)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateSellOffer(env.Bob, nftID, p.lp(100)).Build()))
			buyOffer := nfttest.GetOfferIndex(env.TestEnv, env.Alice)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateBuyOffer(env.Alice, nftID, p.lp(110), env.Bob).Build()))
			env.Close()
			requireTER(t, env.Submit(nfttest.NFTokenBrokeredSale(env.Carol, sellOffer, buyOffer).BrokerFee(p.lp(5)).Build()), rejected)
			env.Close()
			p.requireLPHolding(t, env.Carol, holding(0, 15))
		})

		t.Run("transfer fee", func(t *testing.T) {
			nftID := nfttest.GetNextNFTokenID(env.TestEnv, env.Carol, 0, nftTransferable, 10_000)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenMint(env.Carol, 0).Transferable().TransferFee(10_000).Build()))
			env.Close()
			giftOffer := nfttest.GetOfferIndex(env.TestEnv, env.Carol)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateSellOffer(env.Carol, nftID, ammtest.XRPAmount(0)).Destination(env.Bob).Build()))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenAcceptSellOffer(env.Bob, giftOffer).Build()))
			env.Close()
			buyOffer := nfttest.GetOfferIndex(env.TestEnv, env.Alice)
			jtx.RequireTxSuccess(t, env.Submit(nfttest.NFTokenCreateBuyOffer(env.Alice, nftID, p.lp(100), env.Bob).Build()))
			env.Close()
			requireTER(t, env.Submit(nfttest.NFTokenAcceptBuyOffer(env.Bob, buyOffer).Build()), rejected)
			env.Close()
			p.requireLPHolding(t, env.Carol, holding(0, 25))
		})

		t.Run("mint offer", func(t *testing.T) {
			requireTER(t, env.Submit(nfttest.NFTokenMint(env.Carol, 0).Transferable().Amount(p.lp(10)).Build()), rejected)
			env.Close()
		})
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthBid
func TestLPTokenRequireAuthBid(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)

		env.AuthorizeTrustLine(p.gw2, env.Bob, "EUR")
		env.Trust(env.Bob, p.gw2, "EUR", 20_000)
		env.Close()
		env.PayIOU(p.gw2, env.Bob, "EUR", 1_000)
		env.Close()
		jtx.RequireTxSuccess(t, env.Submit(ammtest.AMMDeposit(env.Bob, p.asset1, p.asset2).LPTokenOut(p.lp(1_000)).LPToken().Build()))
		env.Close()

		bid := func(account *jtx.Account, bidMin float64) jtx.TxResult {
			return env.Submit(ammtest.AMMBid(account, p.asset1, p.asset2).BidMin(p.lp(bidMin)).Build())
		}
		jtx.RequireTxSuccess(t, bid(env.Alice, 100))
		env.Close()
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_900)
		p.requireLPBalance(t, "10900")
		p.revokeAlice(t)

		jtx.RequireTxSuccess(t, bid(env.Bob, 200))
		env.Close()
		slot := env.ReadAMMData(p.asset1, p.asset2).AuctionSlot
		require.Equal(t, env.Bob.ID, slot.Account)
		require.Equal(t, "200", slot.Price.Value())
		env.ExpectLPTokens(env.Bob, p.asset1, p.asset2, 800)
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_995)
		p.requireLPBalance(t, "10795")

		if cleanup {
			requireTER(t, bid(env.Alice, 300), ter.TecNO_LINE)
			env.Close()
			return
		}

		jtx.RequireTxSuccess(t, bid(env.Alice, 400))
		env.Close()
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_595)
		env.ExpectLPTokens(env.Bob, p.asset1, p.asset2, 990)
		p.requireLPBalance(t, "10585")

		env.EnableFeature("fixCleanup3_5_0")
		env.Close()
		jtx.RequireTxSuccess(t, bid(env.Bob, 600))
		env.Close()
		slot = env.ReadAMMData(p.asset1, p.asset2).AuctionSlot
		require.Equal(t, env.Bob.ID, slot.Account)
		require.Equal(t, "600", slot.Price.Value())
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 9_975)
		env.ExpectLPTokens(env.Bob, p.asset1, p.asset2, 390)
		p.requireLPBalance(t, "10365")
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthClawbackBypass
func TestLPTokenRequireAuthClawbackBypass(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		gwc := jtx.NewAccount("gwc")
		gw2 := jtx.NewAccount("gw2")
		for _, account := range []*jtx.Account{gwc, gw2, env.Alice, env.Bob} {
			env.FundAmount(account, uint64(jtx.XRP(30_000)))
		}
		env.Close()
		jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(gwc).AllowClawback().Build()))
		env.EnableRequireAuth(gw2)
		env.Close()

		env.Trust(env.Alice, gwc, "USD", 2_000)
		env.Trust(env.Alice, gw2, "EUR", 2_000)
		env.AuthorizeTrustLine(gw2, env.Alice, "EUR")
		env.Close()
		env.PayIOU(gwc, env.Alice, "USD", 1_000)
		env.PayIOU(gw2, env.Alice, "EUR", 1_000)
		env.Close()

		usdC := tx.Asset{Currency: "USD", Issuer: gwc.Address}
		eur2 := tx.Asset{Currency: "EUR", Issuer: gw2.Address}
		jtx.RequireTxSuccess(t, env.Submit(ammtest.AMMCreate(env.Alice, lpAuthAmount(usdC, 1_000), lpAuthAmount(eur2, 1_000)).Build()))
		env.Close()
		lp := func(value float64) tx.Amount { return env.LPTokenAmountFromLedger(usdC, eur2, value) }

		env.TestEnv.Trust(env.Bob, lp(1_000_000))
		env.Close()

		clawback := func() jtx.TxResult {
			return env.Submit(ammtest.AMMClawback(gwc, env.Bob.Address, usdC, eur2).Build())
		}
		if cleanup {
			requireTER(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, lp(100)).Build()), ter.TecNO_LINE)
			env.Close()
			requireTER(t, clawback(), ter.TecAMM_BALANCE)
			env.Close()
			require.False(t, env.TrustLineExists(env.Bob, gw2, "EUR"))

			env.AuthorizeTrustLine(gw2, env.Bob, "EUR")
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, lp(100)).Build()))
			env.Close()
			jtx.RequireTxSuccess(t, clawback())
			env.Close()
		} else {
			jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, lp(100)).Build()))
			env.Close()
			requireTER(t, env.Submit(ammtest.AMMWithdraw(env.Bob, usdC, eur2).LPTokenIn(lp(100)).LPToken().Build()), ter.TecNO_LINE)
			env.Close()
			jtx.RequireTxSuccess(t, clawback())
			env.Close()
		}
		requireAMMIOUBalance(t, env.TestEnv, env.Bob, gw2, "EUR", 100)
	})
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthMPT
func TestLPTokenRequireAuthMPTPoolAsset(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup, "MPTokensV2")
		for _, account := range []*jtx.Account{env.GW, env.Alice, env.Bob} {
			env.FundAmount(account, uint64(jtx.XRP(30_000)))
		}
		env.Close()
		btc := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
		maxAmt := uint64(1_000_000)
		btc.Create(mpttest.CreateOpts{MaxAmt: &maxAmt, Flags: mpttest.TfMPTRequireAuth | mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer})
		btc.Authorize(mpttest.AuthorizeOpts{Account: env.Alice})
		btc.Authorize(mpttest.AuthorizeOpts{Holder: env.Alice})
		btc.Pay(env.GW, env.Alice, 10_000)
		env.Close()

		btcAsset := tx.Asset{MPTIssuanceID: btc.IssuanceID()}
		jtx.RequireTxSuccess(t, env.Submit(ammtest.AMMCreate(env.Alice, ammtest.XRPAmount(10_000), btc.MPTAmount(10_000)).Build()))
		env.Close()
		lp := func(value float64) tx.Amount { return env.LPTokenAmountFromLedger(ammtest.XRP(), btcAsset, value) }
		env.TestEnv.Trust(env.Bob, lp(1_000_000))
		env.Close()

		if cleanup {
			requireTER(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, lp(100)).Build()), ter.TecNO_AUTH)
			env.Close()
			btc.Authorize(mpttest.AuthorizeOpts{Account: env.Bob})
			btc.Authorize(mpttest.AuthorizeOpts{Holder: env.Bob})
		}

		jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(env.Alice, env.Bob, lp(100)).Build()))
		env.Close()
		requireAMMIOUBalance(t, env.TestEnv, env.Bob, env.ReadAMMAccount(ammtest.XRP(), btcAsset), lp(0).Currency, 100)
	})
}

type hiddenAccountView struct {
	state.ReadOnlyLedgerView
	hidden keylet.Keylet
}

func (v hiddenAccountView) Read(k keylet.Keylet) ([]byte, error) {
	if k.Key == v.hidden.Key {
		return nil, nil
	}
	return v.ReadOnlyLedgerView.Read(k)
}

func (v hiddenAccountView) Exists(k keylet.Keylet) (bool, error) {
	if k.Key == v.hidden.Key {
		return false, nil
	}
	return v.ReadOnlyLedgerView.Exists(k)
}

// Reference: rippled LPTokenTransfer_test.cpp testRequireAuthMissingIssuer
func TestLPTokenRequireAuthMissingIssuer(t *testing.T) {
	env := newLPAuthEnv(t, true)
	p := setupRequireAuthPool(t, env, false)
	env.AuthorizeTrustLine(p.gw2, env.Bob, "EUR")
	env.TestEnv.Trust(env.Bob, p.eur(100))
	env.Close()
	lpCurrency := p.lp(0).Currency
	require.Equal(t, ter.TesSUCCESS, mptutil.CheckLPTokenAuthorization(env.Ledger(), env.Bob.ID, p.pool.ID, lpCurrency, 0))

	for _, issuer := range []*jtx.Account{env.GW, p.gw2} {
		view := hiddenAccountView{ReadOnlyLedgerView: env.Ledger(), hidden: keylet.Account(issuer.ID)}
		require.Equal(t, ter.TecNO_ISSUER, mptutil.CheckLPTokenAuthorization(view, env.Bob.ID, p.pool.ID, lpCurrency, 0))
	}
}

func (p *lpAuthPool) giveAliceDrainableEur2(t *testing.T, value float64) {
	t.Helper()
	p.env.PayIOU(p.gw2, p.env.Alice, "EUR", value)
	p.env.Close()
	p.env.TestEnv.Trust(p.env.Alice, p.eur(0))
	p.env.Close()
	require.True(t, p.env.TrustLineExists(p.env.Alice, p.gw2, "EUR"))
}

// The owner of an LPToken offer loses a pool-asset authorization while the
// payment runs (its EUR line is drained and deleted). The offer is judged
// against the view from before the strand ran.
// Reference: rippled OfferStream.cpp step (cancelView_) and StrandFlow.h
// isRemovalCausedByPriorPasses.
func TestLPTokenRequireAuthJudgedBeforeStrand(t *testing.T) {
	forCleanup350(t, func(t *testing.T, cleanup bool) {
		env := newLPAuthEnv(t, cleanup)
		p := setupRequireAuthPool(t, env, false)
		p.authorize(t, env.Bob)
		p.giveAliceDrainableEur2(t, 100)

		lpOfferSeq := env.Seq(env.Alice)
		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, ammtest.XRPAmount(100), p.lp(100)).Build()))
		jtx.RequireTxSuccess(t, env.Submit(offertest.OfferCreate(env.Alice, p.lp(100), p.eur(100)).Build()))
		env.Close()

		pay := payment.PayIssued(env.Bob, env.Bob, p.eur(100)).
			SendMax(ammtest.XRPAmount(1_000)).
			Paths([][]paymenttx.PathStep{{{Currency: p.lp(0).Currency, Issuer: p.pool.Address}}}).
			Build()
		jtx.RequireTxSuccess(t, env.Submit(pay))
		env.Close()
		jtx.RequireOffers(t, env.TestEnv, env.Alice, 0)
		requireOfferExists(t, env, env.Alice, lpOfferSeq, false)
		require.False(t, env.TrustLineExists(env.Alice, p.gw2, "EUR"))
		requireAMMIOUBalance(t, env.TestEnv, env.Bob, p.gw2, "EUR", 100)
		env.ExpectLPTokens(env.Alice, p.asset1, p.asset2, 10_000)
	})
}

func requireOfferExists(t *testing.T, env *ammtest.AMMTestEnv, owner *jtx.Account, seq uint32, want bool) {
	t.Helper()
	data, err := env.LedgerEntry(keylet.Offer(owner.ID, seq))
	require.NoError(t, err)
	require.Equal(t, want, data != nil)
}
