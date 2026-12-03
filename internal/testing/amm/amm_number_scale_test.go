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
		disableFixAMMv1_1 bool
		takerPaysMantissa int64
		wantCarolEUR      string
		wantPoolEUR       string
		wantPoolUSD       string
	}{
		{
			name:              "Large",
			largeScale:        true,
			takerPaysMantissa: 7_887_908_752_435_770,
			wantCarolEUR:      "2.068883916392308",
			wantPoolEUR:       "18807.94868462407",
			wantPoolUSD:       "19975.96655714332",
		},
		{
			name:              "Large/DifferenceRoundedDown",
			largeScale:        true,
			takerPaysMantissa: 7_887_908_752_431_770,
			wantCarolEUR:      "2.068883916392308",
			wantPoolEUR:       "18807.94868462407",
			wantPoolUSD:       "19975.96655714333",
		},
		{
			name:              "Small",
			largeScale:        false,
			takerPaysMantissa: 7_887_908_752_435_770,
			wantCarolEUR:      "2.068883916387223",
			wantPoolEUR:       "18807.94868462407",
			wantPoolUSD:       "19975.96655714332",
		},
		{
			name:              "PreFixAMMv1_1/Large",
			largeScale:        true,
			disableFixAMMv1_1: true,
			takerPaysMantissa: 7_887_908_752_435_770,
			wantCarolEUR:      "2.068883916392318",
			wantPoolEUR:       "18807.94868462407",
			wantPoolUSD:       "19975.96655714332",
		},
		{
			name:              "PreFixAMMv1_1/Large/DifferenceRoundedUp",
			largeScale:        true,
			disableFixAMMv1_1: true,
			takerPaysMantissa: 7_887_908_752_431_770,
			wantCarolEUR:      "2.068883916401738",
			wantPoolEUR:       "18807.94868462406",
			wantPoolUSD:       "19975.96655714333",
		},
		{
			name:              "PreFixAMMv1_1/Small",
			disableFixAMMv1_1: true,
			takerPaysMantissa: 7_887_908_752_435_770,
			wantCarolEUR:      "2.068883916387223",
			wantPoolEUR:       "18807.94868462407",
			wantPoolUSD:       "19975.96655714332",
		},
		{
			name:              "PreFixAMMv1_1/Small/DifferenceRoundedUp",
			disableFixAMMv1_1: true,
			takerPaysMantissa: 7_887_908_752_431_770,
			wantCarolEUR:      "2.068883916397233",
			wantPoolEUR:       "18807.94868462406",
			wantPoolUSD:       "19975.96655714333",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			if !test.largeScale {
				env.DisableFeature("SingleAssetVault")
				env.DisableFeature("LendingProtocol")
			}
			if test.disableFixAMMv1_1 {
				env.DisableFeature("fixAMMv1_1")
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
			require.Equal(t, test.wantPoolEUR, env.AMMPoolIOUPrecise(ammAccount, env.GW, "EUR").Value())
			require.Equal(t, test.wantPoolUSD, env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD").Value())
		})
	}
}

func newWideXRPPoolEnv(t *testing.T, largeScale, disableFixAMMv1_1 bool, poolDrops, carolUSD int64) (*amm.AMMTestEnv, *jtx.Account) {
	t.Helper()
	env := amm.NewAMMTestEnv(t)
	if !largeScale {
		env.DisableFeature("SingleAssetVault")
		env.DisableFeature("LendingProtocol")
	}
	if disableFixAMMv1_1 {
		env.DisableFeature("fixAMMv1_1")
	}
	env.Fund()
	env.FundAmount(env.Bob, uint64(poolDrops)+uint64(jtx.XRP(100_000)))
	env.Close()
	for _, holder := range []*jtx.Account{env.Bob, env.Carol} {
		env.Trust(holder, env.GW, "USD", 1e15)
	}
	env.Close()
	env.PayIOUAmount(env.GW, env.Bob, tx.NewIssuedAmount(1_000_000, 0, "USD", env.GW.Address))
	env.PayIOUAmount(env.GW, env.Carol, tx.NewIssuedAmount(carolUSD, 0, "USD", env.GW.Address))
	env.Close()

	create := amm.AMMCreate(
		env.Bob,
		tx.NewXRPAmount(poolDrops),
		tx.NewIssuedAmount(1_000_000, 0, "USD", env.GW.Address),
	).TradingFee(99).Build()
	jtx.RequireTxSuccess(t, env.Submit(create))
	env.Close()

	ammAccount := env.ReadAMMAccount(amm.XRP(), env.USD)
	require.NotNil(t, ammAccount)
	return env, ammAccount
}

func requireCarolOfferCrossed(t *testing.T, env *amm.AMMTestEnv, offer tx.Transaction) {
	t.Helper()
	seq := env.Seq(env.Carol)
	ownerCount := env.OwnerCount(env.Carol)
	result := env.Submit(offer)
	jtx.RequireTxSuccess(t, result)
	require.Equal(t, ter.TesSUCCESS, result.Metadata.TransactionResult)
	require.Equal(t, uint64(10), result.Fee)
	require.Equal(t, seq+1, env.Seq(env.Carol))
	require.Equal(t, ownerCount, env.OwnerCount(env.Carol))
	offerbuild.RequireOfferCount(t, env.TestEnv, env.Carol, 0)
}

func TestAMMOfferCrossingOnWideXRPPoolMatchesAmountTypeRounding(t *testing.T) {
	tests := []struct {
		name              string
		largeScale        bool
		disableFixAMMv1_1 bool
		poolDrops         int64
		xrpIn             bool
		withoutBookOffer  bool
		sell              bool
		offerDrops        int64
		offerUSD          int64
		wantCarolUSD      string
		wantPoolDrops     uint64
		wantPoolUSD       string
	}{
		{
			name:          "Small",
			poolDrops:     12_345_678_901_234_567,
			offerDrops:    1_000_000_000_003,
			offerUSD:      1_000,
			wantCarolUSD:  "918.9131617691515",
			wantPoolDrops: 12_344_678_901_234_564,
			wantPoolUSD:   "1000081.086838231",
		},
		{
			name:          "Small/DifferenceRepresentable",
			poolDrops:     12_345_678_901_234_567,
			offerDrops:    1_000_000_000_007,
			offerUSD:      1_000,
			wantCarolUSD:  "918.9131617681505",
			wantPoolDrops: 12_344_678_901_234_560,
			wantPoolUSD:   "1000081.086838232",
		},
		{
			name:              "PreFixAMMv1_1/Small/DifferenceExact",
			disableFixAMMv1_1: true,
			poolDrops:         12_345_678_901_234_561,
			offerDrops:        7_777_777_777_006,
			offerUSD:          1_000,
			wantCarolUSD:      "368.9781325322069",
			wantPoolDrops:     12_337_901_123_457_555,
			wantPoolUSD:       "1000631.021867468",
		},
		{
			name:              "PreFixAMMv1_1/Small",
			disableFixAMMv1_1: true,
			poolDrops:         12_345_678_901_234_567,
			offerDrops:        1_000_000_000_003,
			offerUSD:          1_000,
			wantCarolUSD:      "918.9131617691515",
			wantPoolDrops:     12_344_678_901_234_564,
			wantPoolUSD:       "1000081.086838231",
		},
		{
			name:          "Small/PoolRoundedUp",
			poolDrops:     12_345_678_901_234_561,
			offerDrops:    1_000_000_000_007,
			offerUSD:      1_000,
			wantCarolUSD:  "918.9131617681505",
			wantPoolDrops: 12_344_678_901_234_554,
			wantPoolUSD:   "1000081.086838232",
		},
		{
			name:          "Small/PoolRoundedUp/DifferenceRoundedUp",
			poolDrops:     12_345_678_901_234_561,
			offerDrops:    1_000_000_000_003,
			offerUSD:      1_000,
			wantCarolUSD:  "918.9131617681505",
			wantPoolDrops: 12_344_678_901_234_558,
			wantPoolUSD:   "1000081.086838232",
		},
		{
			name:              "PreFixAMMv1_1/Small/PoolRoundedToNearest",
			disableFixAMMv1_1: true,
			poolDrops:         12_345_678_901_234_561,
			offerDrops:        1_000_000_000_003,
			offerUSD:          1_000,
			wantCarolUSD:      "918.9131617691515",
			wantPoolDrops:     12_344_678_901_234_558,
			wantPoolUSD:       "1000081.086838231",
		},
		{
			name:          "Small/Sell",
			poolDrops:     12_345_678_901_234_567,
			sell:          true,
			offerDrops:    1_000_000,
			offerUSD:      50,
			wantCarolUSD:  "950",
			wantPoolDrops: 12_345_062_259_202_207,
			wantPoolUSD:   "1000050",
		},
		{
			name:          "Small/Sell/PoolRoundedUp",
			poolDrops:     12_345_678_901_234_561,
			sell:          true,
			offerDrops:    1_000_000,
			offerUSD:      50,
			wantCarolUSD:  "950",
			wantPoolDrops: 12_345_062_259_202_201,
			wantPoolUSD:   "1000050",
		},
		{
			name:              "PreFixAMMv1_1/Small/Sell/PoolRoundedToNearest",
			disableFixAMMv1_1: true,
			poolDrops:         12_345_678_901_234_561,
			sell:              true,
			offerDrops:        1_000_000,
			offerUSD:          50,
			wantCarolUSD:      "950",
			wantPoolDrops:     12_345_062_259_202_181,
			wantPoolUSD:       "1000050",
		},
		{
			name:          "Small/XRPIn",
			poolDrops:     12_345_678_901_234_561,
			xrpIn:         true,
			offerDrops:    25_000_000_000,
			offerUSD:      2,
			wantCarolUSD:  "1002",
			wantPoolDrops: 12_345_703_617_110_469,
			wantPoolUSD:   "999998",
		},
		{
			name:             "Small/XRPIn/WithoutBookOffer",
			poolDrops:        12_345_678_901_234_561,
			xrpIn:            true,
			withoutBookOffer: true,
			offerDrops:       25_000_000_000,
			offerUSD:         2,
			wantCarolUSD:     "1002",
			wantPoolDrops:    12_345_703_617_110_469,
			wantPoolUSD:      "999998",
		},
		{
			name:          "Small/XRPIn/Sell/PoolRoundedUp",
			poolDrops:     12_345_678_901_234_561,
			xrpIn:         true,
			sell:          true,
			offerDrops:    20_000_000_000,
			offerUSD:      1,
			wantCarolUSD:  "1001.6183935945",
			wantPoolDrops: 12_345_698_901_234_561,
			wantPoolUSD:   "999998.3816064055",
		},
		{
			name:          "Small/XRPIn/Sell/PoolRoundedDown",
			poolDrops:     12_345_678_901_234_567,
			xrpIn:         true,
			sell:          true,
			offerDrops:    20_000_000_000,
			offerUSD:      1,
			wantCarolUSD:  "1001.6183935945",
			wantPoolDrops: 12_345_698_901_234_567,
			wantPoolUSD:   "999998.3816064055",
		},
		{
			name:          "Large",
			largeScale:    true,
			poolDrops:     12_345_678_901_234_567,
			offerDrops:    1_000_000_000_003,
			offerUSD:      1_000,
			wantCarolUSD:  "918.9131617693056",
			wantPoolDrops: 12_344_678_901_234_564,
			wantPoolUSD:   "1000081.086838231",
		},
		{
			name:              "PreFixAMMv1_1/Large",
			largeScale:        true,
			disableFixAMMv1_1: true,
			poolDrops:         12_345_678_901_234_567,
			offerDrops:        1_000_000_000_003,
			offerUSD:          1_000,
			wantCarolUSD:      "918.9131617693066",
			wantPoolDrops:     12_344_678_901_234_564,
			wantPoolUSD:       "1000081.086838231",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env, ammAccount := newWideXRPPoolEnv(t, test.largeScale, test.disableFixAMMv1_1, test.poolDrops, 1_000)
			if test.xrpIn && !test.withoutBookOffer {
				jtx.RequireTxSuccess(t, env.Submit(offerbuild.OfferCreate(
					env.GW,
					tx.NewXRPAmount(1_240_000_000_000),
					tx.NewIssuedAmount(100, 0, "USD", env.GW.Address),
				).Build()))
				env.Close()
			}
			balance := env.Balance(env.Carol)

			xrpAmount := tx.NewXRPAmount(test.offerDrops)
			usdAmount := tx.NewIssuedAmount(test.offerUSD, 0, "USD", env.GW.Address)
			builder := offerbuild.OfferCreate(env.Carol, xrpAmount, usdAmount)
			if test.xrpIn {
				builder = offerbuild.OfferCreate(env.Carol, usdAmount, xrpAmount)
			}
			builder = builder.FillOrKill()
			if test.sell {
				builder = builder.Sell()
			}
			requireCarolOfferCrossed(t, env, builder.Build())

			require.Equal(t, balance+uint64(test.poolDrops)-test.wantPoolDrops-10, env.Balance(env.Carol))
			require.Equal(t, test.wantCarolUSD, env.IOUBalance(env.Carol, env.GW, "USD").Value())
			require.Equal(t, test.wantPoolDrops, env.AMMPoolXRP(ammAccount))
			require.Equal(t, test.wantPoolUSD, env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD").Value())
		})
	}
}

func TestAMMOfferCrossingTakerGetsSizingDoublesXRPPoolExactly(t *testing.T) {
	tests := []struct {
		name              string
		largeScale        bool
		wantCarolUSD      string
		wantPoolDrops     uint64
		wantBobOfferDrops int64
		wantBobOfferUSD   string
	}{
		{
			name:              "Small",
			wantCarolUSD:      "4646.234724022818",
			wantPoolDrops:     9_848_931_523_175_995,
			wantBobOfferDrops: 484_999_999_010,
			wantBobOfferUSD:   "49.99999989793814",
		},
		{
			name:              "Large",
			largeScale:        true,
			wantCarolUSD:      "4646.234724023287",
			wantPoolDrops:     9_848_931_523_175_992,
			wantBobOfferDrops: 484_999_999_013,
			wantBobOfferUSD:   "49.99999989824742",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env, ammAccount := newWideXRPPoolEnv(t, test.largeScale, false, 10_000_000_000_000_005, 20_000)
			jtx.RequireTxSuccess(t, env.Submit(offerbuild.OfferCreate(
				env.Bob,
				tx.NewIssuedAmount(50, 0, "USD", env.GW.Address),
				tx.NewXRPAmount(485_000_000_000),
			).Build()))
			env.Close()
			balance := env.Balance(env.Carol)

			const takerPaysDrops = 151_068_476_825_000
			requireCarolOfferCrossed(t, env, offerbuild.OfferCreate(
				env.Carol,
				tx.NewXRPAmount(takerPaysDrops),
				tx.NewIssuedAmount(20_000, 0, "USD", env.GW.Address),
			).Build())

			require.Equal(t, balance+takerPaysDrops-10, env.Balance(env.Carol))
			require.Equal(t, test.wantCarolUSD, env.IOUBalance(env.Carol, env.GW, "USD").Value())
			require.Equal(t, test.wantPoolDrops, env.AMMPoolXRP(ammAccount))
			require.Equal(t, "1015353.765275875", env.AMMPoolIOUPrecise(ammAccount, env.GW, "USD").Value())
			bobOffers := env.AccountOffers(env.Bob)
			require.Len(t, bobOffers, 1)
			require.Equal(t, test.wantBobOfferDrops, bobOffers[0].TakerGets.Drops())
			require.Equal(t, test.wantBobOfferUSD, bobOffers[0].TakerPays.Value())
		})
	}
}
