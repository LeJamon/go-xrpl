package amm_test

import (
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/metadata"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	coreamm "github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestAMMDepositChecksEachAssetBeforeItsSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bobMPT   int64
		expected string
	}{
		{name: "mpt-unfunded/xrp-zero", expected: "tecUNFUNDED_AMM"},
		{name: "mpt-funded/xrp-zero", bobMPT: 1_000, expected: "temBAD_AMOUNT"},
		// Enough for the proportional MPT amount, not for the single-asset
		// re-pricing a dropped zero second amount would select.
		{name: "mpt-funded-proportionally/xrp-zero", bobMPT: 150, expected: "temBAD_AMOUNT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			env.EnableFeature("MPTokensV2")
			env.DisableFeature("fixAMMv1_3")
			for _, account := range []*jtx.Account{env.GW, env.Alice, env.Bob} {
				env.FundAmount(account, uint64(jtx.XRP(100_000)))
			}
			env.Close()

			token := mpttest.NewMPTTesterNoFund(t, env.TestEnv, env.GW)
			token.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanTrade | mpttest.TfMPTCanTransfer})
			token.Authorize(mpttest.AuthorizeOpts{Account: env.Alice})
			token.Authorize(mpttest.AuthorizeOpts{Account: env.Bob})
			token.Pay(env.GW, env.Alice, 1_000_000_000)
			if tc.bobMPT > 0 {
				token.Pay(env.GW, env.Bob, tc.bobMPT)
			}
			asset := tx.Asset{MPTIssuanceID: token.IssuanceID()}
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, token.MPTAmount(1_000_000_000), amm.XRPAmount(1)).Build()))
			env.Close()

			ammData := env.ReadAMMData(asset, amm.XRP())
			require.NotNil(t, ammData)
			require.Equal(t, asset, ammData.Asset)
			lpOut := state.NewIssuedAmountFromFloat64(
				ammData.LPTokenBalance.Float64()*1e-7, ammData.LPTokenBalance.Currency, ammData.LPTokenBalance.Issuer,
			)
			key := coreamm.ComputeAMMKeylet(asset, amm.XRP())
			poolBefore, err := env.LedgerEntry(key)
			require.NoError(t, err)
			ammAccount := env.ReadAMMAccount(asset, amm.XRP())
			require.NotNil(t, ammAccount)
			xrpPoolBefore := env.AMMPoolXRP(ammAccount)
			balanceBefore, sequenceBefore := env.Balance(env.Bob), env.Seq(env.Bob)

			result := env.Submit(amm.AMMDeposit(env.Bob, asset, amm.XRP()).LPTokenOut(lpOut).LPToken().Build())
			require.Equal(t, tc.expected, result.Code)
			if result.IsClaimed() {
				require.Equal(t, balanceBefore-env.BaseFee(), env.Balance(env.Bob))
				require.Equal(t, sequenceBefore+1, env.Seq(env.Bob))
			} else {
				require.Equal(t, balanceBefore, env.Balance(env.Bob))
				require.Equal(t, sequenceBefore, env.Seq(env.Bob))
			}
			poolAfter, err := env.LedgerEntry(key)
			require.NoError(t, err)
			require.Equal(t, poolBefore, poolAfter)
			require.Equal(t, xrpPoolBefore, env.AMMPoolXRP(ammAccount))
			token.RequireMPTokenAmount(env.Bob, tc.bobMPT)
		})
	}
}

func TestAMMSingleDepositZeroTokensResult(t *testing.T) {
	for _, fixV13 := range []bool{false, true} {
		t.Run(fmt.Sprintf("fixAMMv1_3=%t", fixV13), func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			if !fixV13 {
				env.DisableFeature("fixAMMv1_3")
			}
			env.Fund()
			env.TestEnv.FundAmount(env.Bob, uint64(jtx.XRP(1_000)))
			env.Close()
			iou := func(value, currency string) tx.Amount {
				amount, err := state.NewIssuedAmountFromDecimalString(value, currency, env.GW.Address)
				require.NoError(t, err)
				return amount
			}
			for _, holder := range []*jtx.Account{env.Alice, env.Bob} {
				env.TestEnv.Trust(holder, iou("1e16", "USD"))
				env.TestEnv.Trust(holder, iou("1e16", "EUR"))
			}
			env.Close()
			env.PayIOUAmount(env.GW, env.Alice, iou("1e15", "USD"))
			env.PayIOUAmount(env.GW, env.Alice, iou("1", "EUR"))
			env.PayIOUAmount(env.GW, env.Bob, iou("1", "USD"))
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, iou("1e15", "USD"), iou("1e-15", "EUR")).Build()))
			env.Close()

			// An LP supply of 1 makes the tokens for a 1e-70 deposit fall below
			// the smallest IOU value, so the token formula itself returns zero.
			key := coreamm.ComputeAMMKeylet(env.USD, env.EUR)
			poolBefore, err := env.LedgerEntry(key)
			require.NoError(t, err)

			result := env.Submit(amm.AMMDeposit(env.Bob, env.USD, env.EUR).Amount(iou("1e-70", "USD")).SingleAsset().Build())
			expected := "tecAMM_INVALID_TOKENS"
			if !fixV13 {
				expected = "tecAMM_FAILED"
			}
			jtx.RequireTxClaimed(t, result, expected)
			poolAfter, err := env.LedgerEntry(key)
			require.NoError(t, err)
			require.Equal(t, poolBefore, poolAfter)
		})
	}
}

func TestAMMSingleDepositNegativeTokensResult(t *testing.T) {
	for _, amount := range []string{"5.214e-10", "6.399e-10", "9e-10"} {
		for _, withMinimum := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/LPTokenOut=%t", amount, withMinimum), func(t *testing.T) {
				env := amm.NewAMMTestEnv(t)
				for _, feature := range []string{"SingleAssetVault", "LendingProtocol", "MPTokensV2"} {
					env.DisableFeature(feature)
				}
				env.FundWithIOUs(1_000, 0)
				pool := amm.AMMCreate(env.GW, amm.IOUAmount(env.GW, "USD", 1_000_000), amm.IOUAmount(env.GW, "EUR", 1_000_000))
				jtx.RequireTxSuccess(t, env.Submit(pool.TradingFee(20).Build()))
				env.Close()

				key := coreamm.ComputeAMMKeylet(env.USD, env.EUR)
				poolBefore, err := env.LedgerEntry(key)
				require.NoError(t, err)
				balanceBefore, sequenceBefore := env.Balance(env.Carol), env.Seq(env.Carol)

				usd, err := state.NewIssuedAmountFromDecimalString(amount, "USD", env.GW.Address)
				require.NoError(t, err)
				deposit := amm.AMMDeposit(env.Carol, env.USD, env.EUR).Amount(usd).SingleAsset()
				if withMinimum {
					deposit.LPTokenOut(env.LPTokenAmountFromLedger(env.USD, env.EUR, 1))
				}
				jtx.RequireTxClaimed(t, env.Submit(deposit.Build()), "tecAMM_INVALID_TOKENS")

				require.Equal(t, balanceBefore-env.BaseFee(), env.Balance(env.Carol))
				require.Equal(t, sequenceBefore+1, env.Seq(env.Carol))
				poolAfter, err := env.LedgerEntry(key)
				require.NoError(t, err)
				require.Equal(t, poolBefore, poolAfter)
			})
		}
	}
}

func TestAMMDepositReleasesSponsoredSourceLine(t *testing.T) {
	env := amm.NewAMMTestEnv(t)
	env.FundWithIOUs(100, 0)
	xrp := amm.XRPAmount(100)
	usd := amm.IOUAmount(env.GW, "USD", 100)
	jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.GW, xrp, usd).Build()))
	env.Trust(env.Alice, env.GW, "USD", 0)
	env.Close()

	remaining := int32(1)
	set := sponsor.NewSponsorshipSet(env.Carol.Address)
	set.Sponsee = env.Alice.Address
	set.RemainingOwnerCountDelta = &remaining
	jtx.RequireTxSuccess(t, env.Submit(set))
	line := keylet.Line(env.Alice.ID, env.GW.ID, "USD")
	transfer := sponsor.NewSponsorshipTransfer(env.Alice.Address)
	transfer.ObjectID = hex.EncodeToString(line.Key[:])
	transfer.Sponsor = env.Carol.Address
	flags := tx.SpfSponsorReserve
	transfer.SponsorFlags = &flags
	transfer.SetFlags(sponsor.SponsorshipTransferFlagCreate)
	jtx.RequireTxSuccess(t, env.Submit(transfer))
	env.Close()

	owners := env.OwnerCount(env.Alice)
	result := env.Submit(amm.AMMDeposit(env.Alice, env.USD, amm.XRP()).Amount(usd).Amount2(xrp).TwoAsset().Build())
	jtx.RequireTxSuccess(t, result)
	require.False(t, env.TrustLineExists(env.Alice, env.GW, "USD"))
	require.Equal(t, owners, env.OwnerCount(env.Alice))
	alice, err := tx.ReadAccountRoot(env.Ledger(), env.Alice.ID)
	require.NoError(t, err)
	require.NotNil(t, alice)
	require.Zero(t, alice.SponsoredOwnerCount)
	carol, err := tx.ReadAccountRoot(env.Ledger(), env.Carol.ID)
	require.NoError(t, err)
	require.NotNil(t, carol)
	require.Zero(t, carol.SponsoringOwnerCount)

	require.NotNil(t, result.Metadata)
	deleted := metadata.FindNode(result.Metadata, "DeletedNode", "RippleState")
	require.NotNil(t, deleted)
	sponsorField := "HighSponsor"
	if keylet.IsLowAccount(env.Alice.ID, env.GW.ID) {
		sponsorField = "LowSponsor"
	}
	require.Equal(t, env.Carol.Address, deleted.PreviousFields()[sponsorField])
	require.Empty(t, deleted.FinalFields()[sponsorField])
}
