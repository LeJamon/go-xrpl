package amm_test

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	coreamm "github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestAMMDepositOverflowResultsAndRollback(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		for _, fixture := range []struct {
			name     string
			twoAsset bool
			amount   int64
		}{
			{name: "two-asset-int64", twoAsset: true, amount: 1_000_000_000_000_000},
			{name: "two-asset-xrp-maximum", twoAsset: true, amount: 100_000_000_000},
			{name: "eprice-int64", amount: 99_999_999_999_999_999},
			{name: "eprice-xrp-maximum", amount: 1_000_000_000},
		} {
			t.Run(fmt.Sprintf("%s/cleanup=%t", fixture.name, cleanup), func(t *testing.T) {
				env := amm.NewAMMTestEnv(t)
				if cleanup {
					env.EnableFeatureNow("fixCleanup3_4_0")
				} else {
					env.DisableFeature("fixCleanup3_4_0")
					env.Close()
				}
				env.Fund()
				env.Trust(env.Alice, env.GW, "USD", 1e20)
				env.PayIOU(env.GW, env.Alice, "USD", 1e18)
				env.Close()
				jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.GW, amm.XRPAmount(10), amm.IOUAmount(env.GW, "USD", 1)).Build()))
				env.Close()

				key := coreamm.ComputeAMMKeylet(amm.XRP(), env.USD)
				poolBefore, err := env.LedgerEntry(key)
				require.NoError(t, err)
				ammAccount := env.ReadAMMAccount(amm.XRP(), env.USD)
				require.NotNil(t, ammAccount)
				xrpBefore := env.AMMPoolXRP(ammAccount)
				usdBefore := env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD")
				balanceBefore, sequenceBefore := env.Balance(env.Alice), env.Seq(env.Alice)
				ownersBefore := env.OwnerCount(env.Alice)
				iouBefore := env.IOUBalance(env.Alice, env.GW, "USD")
				deposit := amm.AMMDeposit(env.Alice, amm.XRP(), env.USD)
				if fixture.twoAsset {
					deposit = amm.AMMDeposit(env.Alice, env.USD, amm.XRP())
					deposit.Amount(amm.IOUAmount(env.GW, "USD", float64(fixture.amount))).Amount2(amm.XRPAmount(1)).TwoAsset()
				} else {
					deposit.Amount(tx.NewXRPAmount(0)).EPrice(tx.NewXRPAmount(fixture.amount)).LimitLPToken()
				}
				result := env.Submit(deposit.Build())
				if cleanup {
					require.Equal(t, "tecAMM_FAILED", result.Code)
					require.Equal(t, balanceBefore-10, env.Balance(env.Alice))
					require.Equal(t, sequenceBefore+1, env.Seq(env.Alice))
				} else {
					require.Equal(t, "tefEXCEPTION", result.Code)
					require.Equal(t, balanceBefore, env.Balance(env.Alice))
					require.Equal(t, sequenceBefore, env.Seq(env.Alice))
				}
				poolAfter, err := env.LedgerEntry(key)
				require.NoError(t, err)
				require.Equal(t, poolBefore, poolAfter)
				xrpAfter := env.AMMPoolXRP(ammAccount)
				usdAfter := env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD")
				require.Equal(t, xrpBefore, xrpAfter)
				require.Equal(t, usdBefore, usdAfter)
				require.Equal(t, ownersBefore, env.OwnerCount(env.Alice))
				require.Equal(t, iouBefore, env.IOUBalance(env.Alice, env.GW, "USD"))
			})
		}
	}
}

func TestAMMDepositLPTokenOverflowReturnsInternalAndClaimsFee(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			for _, lpTokenOut := range []string{"1000000000000000", "100000000000000000000"} {
				t.Run(fmt.Sprintf("cleanup=%t/reverse=%t/lp-token-out=%s", cleanup, reverse, lpTokenOut), func(t *testing.T) {
					pool := [2]tx.Amount{amm.XRPAmount(100), amm.IOUAmount(nil, "USD", 100)}
					amm.TestAMM(t, &pool, 0, func(env *amm.AMMTestEnv, ammAccount *jtx.Account) {
						if cleanup {
							env.EnableFeatureNow("fixCleanup3_4_0")
						} else {
							env.DisableFeature("fixCleanup3_4_0")
							env.Close()
						}

						asset1, asset2 := amm.XRP(), env.USD
						if reverse {
							asset1, asset2 = asset2, asset1
						}
						ammData := env.ReadAMMData(asset1, asset2)
						require.NotNil(t, ammData)
						lpOut, err := state.NewIssuedAmountFromDecimalString(
							lpTokenOut, ammData.LPTokenBalance.Currency, ammData.LPTokenBalance.Issuer,
						)
						require.NoError(t, err)

						poolKey := coreamm.ComputeAMMKeylet(amm.XRP(), env.USD)
						poolBefore, err := env.LedgerEntry(poolKey)
						require.NoError(t, err)
						xrpPoolBefore := env.AMMPoolXRP(ammAccount)
						usdPoolBefore := env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD")
						xrpDepositorBefore := env.Balance(env.Carol)
						usdDepositorBefore, heldUSD := env.LookupIOUBalance(env.Carol, env.GW, "USD")
						require.True(t, heldUSD)
						ownersBefore := env.OwnerCount(env.Carol)
						lpDepositorBefore, lpDepositorHeldBefore := env.LookupIOUBalance(env.Carol, ammAccount, ammData.LPTokenBalance.Currency)
						sequenceBefore := env.Seq(env.Carol)

						result := env.Submit(amm.AMMDeposit(env.Carol, asset1, asset2).LPTokenOut(lpOut).LPToken().Build())
						require.Equal(t, ter.TecINTERNAL.String(), result.Code)
						require.Equal(t, uint64(10), result.Fee)
						require.NotNil(t, result.Metadata)
						require.Equal(t, ter.TecINTERNAL, result.Metadata.TransactionResult)
						require.Equal(t, xrpDepositorBefore-10, env.Balance(env.Carol))
						require.Equal(t, sequenceBefore+1, env.Seq(env.Carol))

						poolAfter, err := env.LedgerEntry(poolKey)
						require.NoError(t, err)
						require.Equal(t, poolBefore, poolAfter)
						require.Equal(t, xrpPoolBefore, env.AMMPoolXRP(ammAccount))
						require.Equal(t, usdPoolBefore, env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD"))
						usdDepositorAfter, heldUSD := env.LookupIOUBalance(env.Carol, env.GW, "USD")
						require.True(t, heldUSD)
						require.Equal(t, *usdDepositorBefore, *usdDepositorAfter)
						require.Equal(t, ownersBefore, env.OwnerCount(env.Carol))
						lpDepositorAfter, lpDepositorHeldAfter := env.LookupIOUBalance(env.Carol, ammAccount, ammData.LPTokenBalance.Currency)
						require.Equal(t, lpDepositorHeldBefore, lpDepositorHeldAfter)
						if lpDepositorHeldBefore {
							require.Equal(t, *lpDepositorBefore, *lpDepositorAfter)
						}
					})
				})
			}
		}
	}
}

func TestAMMDepositEPriceNegativeDiscriminant(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			if cleanup {
				env.EnableFeatureNow("fixCleanup3_4_0")
			} else {
				env.DisableFeature("fixCleanup3_4_0")
				env.Close()
			}
			env.Fund()
			env.Trust(env.Alice, env.GW, "USD", 1e9)
			env.PayIOU(env.GW, env.Alice, "USD", 1e6)
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.GW,
				amm.IOUAmount(env.GW, "USD", 1000), amm.IOUAmount(env.GW, "EUR", 1000)).TradingFee(1000).Build()))
			env.Close()

			key := coreamm.ComputeAMMKeylet(env.USD, env.EUR)
			poolBefore, err := env.LedgerEntry(key)
			require.NoError(t, err)
			balanceBefore, sequenceBefore := env.Balance(env.Alice), env.Seq(env.Alice)

			deposit := amm.AMMDeposit(env.Alice, env.USD, env.EUR).
				Amount(amm.IOUAmount(env.GW, "USD", 0)).
				EPrice(tx.NewIssuedAmount(1_000_000_008, -9, "USD", env.GW.Address)).
				LimitLPToken()
			result := env.Submit(deposit.Build())
			if cleanup {
				require.Equal(t, "tecAMM_FAILED", result.Code)
				require.Equal(t, balanceBefore-10, env.Balance(env.Alice))
				require.Equal(t, sequenceBefore+1, env.Seq(env.Alice))
			} else {
				require.Equal(t, "tefEXCEPTION", result.Code)
				require.Equal(t, balanceBefore, env.Balance(env.Alice))
				require.Equal(t, sequenceBefore, env.Seq(env.Alice))
			}
			poolAfter, err := env.LedgerEntry(key)
			require.NoError(t, err)
			require.Equal(t, poolBefore, poolAfter)
		})
	}
}

func TestAMMDepositOverflowChecksFundsBeforeEachSend(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			mode       string
			poolXRP    int64
			topUp      string
			drainXRP   bool
			xrpFirst   bool
			usdFirst   bool
			unfunded   bool
			lpBalance  string
			lpTokenOut string
			want       string
		}{
			{name: "lp-token/usd-unfunded", mode: "lp-token", unfunded: true},
			{name: "lp-token/usd-funded", mode: "lp-token", topUp: "5.5e95"},
			{name: "lp-token/usd-funded-first/xrp-unfunded", mode: "lp-token", topUp: "5.5e95", drainXRP: true, usdFirst: true},
			{name: "lp-token/xrp-unfunded-first/usd-funded", mode: "lp-token", topUp: "5.5e95", drainXRP: true, xrpFirst: true, unfunded: true},
			{name: "limit-lp-token/usd-unfunded", mode: "limit-lp-token", unfunded: true},
			{name: "limit-lp-token/usd-funded", mode: "limit-lp-token", topUp: "5.5e95"},
			{name: "two-asset/usd-unfunded", mode: "two-asset", unfunded: true},
			{name: "two-asset/usd-funded", mode: "two-asset", topUp: "5.5e95"},
			{name: "two-asset/xrp-funded-first/usd-funded", mode: "two-asset", topUp: "5.5e95", xrpFirst: true},
			{name: "lp-token/pool-25-xrp/usd-overflows-before-funds", mode: "lp-token", poolXRP: 25, topUp: "5.5e95", lpBalance: "3535533905932737e36", lpTokenOut: "7071067811865474e36", want: "tecINTERNAL"},
			{name: "lp-token/pool-26-xrp/usd-unfunded", mode: "lp-token", poolXRP: 26, topUp: "5.5e95", lpBalance: "3605551275463989e36", lpTokenOut: "7211102550927978e36", want: "tecUNFUNDED_AMM"},
		} {
			t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, tc.name), func(t *testing.T) {
				env := amm.NewAMMTestEnv(t)
				if cleanup {
					env.EnableFeatureNow("fixCleanup3_4_0")
				} else {
					env.DisableFeature("fixCleanup3_4_0")
					env.Close()
				}
				env.Fund()
				usd := func(value string) tx.Amount {
					amount, err := state.NewIssuedAmountFromDecimalString(value, "USD", env.GW.Address)
					require.NoError(t, err)
					return amount
				}
				env.TestEnv.Trust(env.Alice, usd("9999999999999999e80"))
				env.Close()
				env.PayIOUAmount(env.GW, env.Alice, usd("9e95"))
				env.Close()
				poolXRP := tc.poolXRP
				if poolXRP == 0 {
					poolXRP = 100
				}
				jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, amm.XRPAmount(poolXRP), usd("5e95")).Build()))
				env.Close()
				if tc.topUp != "" {
					env.PayIOUAmount(env.GW, env.Alice, usd(tc.topUp))
					env.Close()
				}
				if tc.drainXRP {
					spend := env.Balance(env.Alice) - (env.ReserveBase() + 2*env.ReserveIncrement()) - uint64(jtx.XRP(100)) - env.BaseFee()
					jtx.RequireTxSuccess(t, env.Submit(payment.Pay(env.Alice, env.MasterAccount(), spend).Build()))
					env.Close()
				}

				ammData := env.ReadAMMData(amm.XRP(), env.USD)
				require.NotNil(t, ammData)
				lpOut := state.NewIssuedAmountFromFloat64(
					ammData.LPTokenBalance.Float64()*1.5, ammData.LPTokenBalance.Currency, ammData.LPTokenBalance.Issuer,
				)
				if tc.lpTokenOut != "" {
					lpBalance, err := state.NewIssuedAmountFromDecimalString(
						tc.lpBalance, ammData.LPTokenBalance.Currency, ammData.LPTokenBalance.Issuer,
					)
					require.NoError(t, err)
					require.Zero(t, lpBalance.Compare(ammData.LPTokenBalance))
					lpOut, err = state.NewIssuedAmountFromDecimalString(
						tc.lpTokenOut, ammData.LPTokenBalance.Currency, ammData.LPTokenBalance.Issuer,
					)
					require.NoError(t, err)
				}
				deposit := amm.AMMDeposit(env.Alice, amm.XRP(), env.USD)
				switch {
				case tc.mode == "two-asset" && tc.xrpFirst:
					deposit.Amount(amm.XRPAmount(150)).Amount2(usd("7.5e95")).TwoAsset()
				case tc.mode == "two-asset":
					deposit.Amount(usd("7.5e95")).Amount2(amm.XRPAmount(150)).TwoAsset()
				case tc.mode == "limit-lp-token":
					deposit.Amount(usd("0")).EPrice(usd("1.825e44")).LimitLPToken()
				case tc.usdFirst:
					deposit.LPTokenOut(lpOut).Amount(usd("1")).Amount2(tx.NewXRPAmount(1)).LPToken()
				case tc.xrpFirst:
					deposit.LPTokenOut(lpOut).Amount(tx.NewXRPAmount(1)).Amount2(usd("1")).LPToken()
				default:
					deposit.LPTokenOut(lpOut).LPToken()
				}

				key := coreamm.ComputeAMMKeylet(amm.XRP(), env.USD)
				poolBefore, err := env.LedgerEntry(key)
				require.NoError(t, err)
				ammAccount := env.ReadAMMAccount(amm.XRP(), env.USD)
				require.NotNil(t, ammAccount)
				xrpPoolBefore := env.AMMPoolXRP(ammAccount)
				usdPoolBefore := env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD")
				balanceBefore, sequenceBefore := env.Balance(env.Alice), env.Seq(env.Alice)
				ownersBefore := env.OwnerCount(env.Alice)
				usdBefore := env.IOUBalance(env.Alice, env.GW, "USD")

				result := env.Submit(deposit.Build())
				expected := "tecUNFUNDED_AMM"
				switch {
				case tc.want != "":
					expected = tc.want
				case tc.unfunded:
				case tc.mode == "lp-token":
					expected = "tecINTERNAL"
				case cleanup:
					expected = "tecAMM_FAILED"
				default:
					expected = "tefEXCEPTION"
				}
				require.Equal(t, expected, result.Code)
				if expected == "tefEXCEPTION" {
					require.Equal(t, balanceBefore, env.Balance(env.Alice))
					require.Equal(t, sequenceBefore, env.Seq(env.Alice))
				} else {
					require.Equal(t, env.BaseFee(), result.Fee)
					require.NotNil(t, result.Metadata)
					require.Equal(t, expected, result.Metadata.TransactionResult.String())
					require.Equal(t, balanceBefore-env.BaseFee(), env.Balance(env.Alice))
					require.Equal(t, sequenceBefore+1, env.Seq(env.Alice))
				}
				poolAfter, err := env.LedgerEntry(key)
				require.NoError(t, err)
				require.Equal(t, poolBefore, poolAfter)
				require.Equal(t, xrpPoolBefore, env.AMMPoolXRP(ammAccount))
				require.Equal(t, usdPoolBefore, env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD"))
				require.Equal(t, ownersBefore, env.OwnerCount(env.Alice))
				require.Equal(t, usdBefore, env.IOUBalance(env.Alice, env.GW, "USD"))
			})
		}
	}
}

func TestAMMDepositMPTIntegralOverflow(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		for _, pool := range []string{"xrp-mpt", "iou-mpt"} {
			t.Run(fmt.Sprintf("%s/cleanup=%t", pool, cleanup), func(t *testing.T) {
				env := amm.NewAMMTestEnv(t)
				env.EnableFeature("MPTokensV2")
				if !cleanup {
					env.DisableFeature("fixCleanup3_4_0")
				}
				env.FundAmount(env.GW, uint64(jtx.XRP(30_000)))
				env.FundAmount(env.Alice, uint64(jtx.XRP(30_000)))
				env.Close()

				token := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
				opts := mpttest.CreateOpts{Flags: mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer}
				mptPay := int64(1_000_000)
				if pool == "xrp-mpt" {
					maxAmt := uint64(1_000_000_000_000_000)
					opts.MaxAmt = &maxAmt
					mptPay = 100_000_000_000_000
				}
				token.Create(opts)
				token.Authorize(mpttest.AuthorizeOpts{Account: env.Alice})
				token.Pay(env.GW, env.Alice, mptPay)
				asset := tx.Asset{MPTIssuanceID: token.IssuanceID()}

				var other tx.Asset
				var deposit *amm.AMMDepositBuilder
				if pool == "xrp-mpt" {
					other = amm.XRP()
					jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, amm.XRPAmount(10), token.MPTAmount(1)).Build()))
					deposit = amm.AMMDeposit(env.Alice, asset, other).
						Amount(token.MPTAmount(10_000_000_000_000)).Amount2(amm.XRPAmount(1)).TwoAsset()
				} else {
					other = env.USD
					limit, err := state.NewIssuedAmountFromDecimalString("1e20", "USD", env.GW.Address)
					require.NoError(t, err)
					env.TestEnv.Trust(env.Alice, limit)
					env.Close()
					funds, err := state.NewIssuedAmountFromDecimalString("1e18", "USD", env.GW.Address)
					require.NoError(t, err)
					env.PayIOUAmount(env.GW, env.Alice, funds)
					jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, token.MPTAmount(10_000), amm.IOUAmount(env.GW, "USD", 1)).Build()))
					in, err := state.NewIssuedAmountFromDecimalString("1e16", "USD", env.GW.Address)
					require.NoError(t, err)
					deposit = amm.AMMDeposit(env.Alice, other, asset).Amount(in).Amount2(token.MPTAmount(1)).TwoAsset()
				}
				env.Close()

				key := coreamm.ComputeAMMKeylet(asset, other)
				poolBefore, err := env.LedgerEntry(key)
				require.NoError(t, err)
				balanceBefore, sequenceBefore := env.Balance(env.Alice), env.Seq(env.Alice)
				ownersBefore := env.OwnerCount(env.Alice)

				result := env.Submit(deposit.Build())
				if cleanup {
					jtx.RequireTxClaimed(t, result, "tecAMM_FAILED")
					require.Equal(t, balanceBefore-env.BaseFee(), env.Balance(env.Alice))
					require.Equal(t, sequenceBefore+1, env.Seq(env.Alice))
				} else {
					require.Equal(t, "tefEXCEPTION", result.Code)
					require.Equal(t, balanceBefore, env.Balance(env.Alice))
					require.Equal(t, sequenceBefore, env.Seq(env.Alice))
				}
				poolAfter, err := env.LedgerEntry(key)
				require.NoError(t, err)
				require.Equal(t, poolBefore, poolAfter)
				require.Equal(t, ownersBefore, env.OwnerCount(env.Alice))
				token.RequireMPTokenAmount(env.Alice, mptPay-map[string]int64{"xrp-mpt": 1, "iou-mpt": 10_000}[pool])
			})
		}
	}
}
