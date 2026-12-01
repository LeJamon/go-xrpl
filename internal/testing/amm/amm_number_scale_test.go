package amm_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	offerbuild "github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

func TestAMMDepositUsesRulesSelectedNumberScale(t *testing.T) {
	tests := []struct {
		name            string
		largeScale      bool
		wantPoolDrops   uint64
		wantSenderDelta uint64
		wantLPTMantissa int64
		wantLPTExponent int
	}{
		{
			name:            "Large",
			largeScale:      true,
			wantPoolDrops:   15_000_000,
			wantSenderDelta: 5_000_010,
			wantLPTMantissa: 1_224_744_871_391_589,
			wantLPTExponent: -11,
		},
		{
			name:            "Small",
			largeScale:      false,
			wantPoolDrops:   14_999_999,
			wantSenderDelta: 5_000_009,
			wantLPTMantissa: 1_224_744_830_566_758,
			wantLPTExponent: -11,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			if !test.largeScale {
				env.DisableFeature("SingleAssetVault")
				env.DisableFeature("LendingProtocol")
			}
			env.FundWithIOUs(30, 0)

			create := amm.AMMCreate(
				env.Alice,
				amm.XRPAmount(10),
				amm.IOUAmount(env.GW, "USD", 10),
			).Build()
			jtx.RequireTxSuccess(t, env.Submit(create))
			env.Close()

			ammAccount := env.ReadAMMAccount(amm.XRP(), env.USD)
			if ammAccount == nil {
				t.Fatal("AMM account not found")
			}
			senderBefore := env.Balance(env.Carol)

			deposit := amm.AMMDeposit(env.Carol, amm.XRP(), env.USD).
				Amount(amm.XRPAmount(5)).
				SingleAsset().
				Build()
			jtx.RequireTxSuccess(t, env.Submit(deposit))

			if got := env.AMMPoolXRP(ammAccount); got != test.wantPoolDrops {
				t.Fatalf("AMM XRP balance = %d, want %d", got, test.wantPoolDrops)
			}
			if got := senderBefore - env.Balance(env.Carol); got != test.wantSenderDelta {
				t.Fatalf("sender balance delta = %d, want %d", got, test.wantSenderDelta)
			}

			ammData := env.ReadAMMData(amm.XRP(), env.USD)
			if ammData == nil {
				t.Fatal("AMM data not found")
			}
			if got := ammData.LPTokenBalance.Mantissa(); got != test.wantLPTMantissa {
				t.Fatalf("LPTokenBalance mantissa = %d, want %d", got, test.wantLPTMantissa)
			}
			if got := ammData.LPTokenBalance.Exponent(); got != test.wantLPTExponent {
				t.Fatalf("LPTokenBalance exponent = %d, want %d", got, test.wantLPTExponent)
			}
		})
	}
}

func TestAMMOfferCrossingSwapOutKeepsIOUPoolDifferencePrecision(t *testing.T) {
	tests := []struct {
		name              string
		largeScale        bool
		takerPaysMantissa int64
		wantCarolEUR      string
		wantPoolUSD       string
	}{
		{
			name:              "Large",
			largeScale:        true,
			takerPaysMantissa: 7_887_908_752_435_770,
			wantCarolEUR:      "2.068883916392308",
			wantPoolUSD:       "19975.96655714332",
		},
		{
			name:              "Large/DifferenceRoundedDown",
			largeScale:        true,
			takerPaysMantissa: 7_887_908_752_431_770,
			wantCarolEUR:      "2.068883916392308",
			wantPoolUSD:       "19975.96655714333",
		},
		{
			name:              "Small",
			largeScale:        false,
			takerPaysMantissa: 7_887_908_752_435_770,
			wantCarolEUR:      "2.068883916387223",
			wantPoolUSD:       "19975.96655714332",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			if !test.largeScale {
				env.DisableFeature("SingleAssetVault")
				env.DisableFeature("LendingProtocol")
			}
			env.Fund()
			for _, holder := range []*jtx.Account{env.Alice, env.Carol} {
				env.Trust(holder, env.GW, "USD", 1_000_000)
				env.Trust(holder, env.GW, "EUR", 1_000_000)
			}
			env.Close()
			env.PayIOUAmount(env.GW, env.Alice, tx.NewIssuedAmount(1_998_385_446_589_576, -11, "USD", env.GW.Address))
			env.PayIOUAmount(env.GW, env.Alice, tx.NewIssuedAmount(1_880_051_756_854_046, -11, "EUR", env.GW.Address))
			env.PayIOUAmount(env.GW, env.Carol, tx.NewIssuedAmount(95, -1, "EUR", env.GW.Address))
			env.Close()

			create := amm.AMMCreate(
				env.Alice,
				tx.NewIssuedAmount(1_998_385_446_589_576, -11, "USD", env.GW.Address),
				tx.NewIssuedAmount(1_880_051_756_854_046, -11, "EUR", env.GW.Address),
			).TradingFee(99).Build()
			jtx.RequireTxSuccess(t, env.Submit(create))
			env.Close()

			ammAccount := env.ReadAMMAccount(env.USD, env.EUR)
			require.NotNil(t, ammAccount)
			seq := env.Seq(env.Carol)
			ownerCount := env.OwnerCount(env.Carol)

			takerPays := tx.NewIssuedAmount(test.takerPaysMantissa, -15, "USD", env.GW.Address)
			offer := offerbuild.OfferCreate(
				env.Carol,
				takerPays,
				tx.NewIssuedAmount(98_035, -3, "EUR", env.GW.Address),
			).FillOrKill().Build()
			result := env.Submit(offer)
			jtx.RequireTxSuccess(t, result)
			require.Equal(t, ter.TesSUCCESS, result.Metadata.TransactionResult)
			require.Equal(t, uint64(10), result.Fee)
			require.Equal(t, seq+1, env.Seq(env.Carol))
			require.Equal(t, ownerCount, env.OwnerCount(env.Carol))
			offerbuild.RequireOfferCount(t, env.TestEnv, env.Carol, 0)

			require.Equal(t, test.wantCarolEUR, env.IOUBalance(env.Carol, env.GW, "EUR").Value())
			require.Equal(t, takerPays.Value(), env.IOUBalance(env.Carol, env.GW, "USD").Value())
			require.Equal(t, "18807.94868462407", env.AMMPoolIOUPrecise(ammAccount, env.GW, "EUR").Value())
			require.Equal(t, test.wantPoolUSD, env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD").Value())
		})
	}
}
