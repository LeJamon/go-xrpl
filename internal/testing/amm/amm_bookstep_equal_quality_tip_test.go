package amm_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	offerbuild "github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestAMMBookStep_TipBehindFilledDemand(t *testing.T) {
	const (
		tradingFee      = 1000
		equalMantissa   = 2_969_118_171_902_940
		slightlyWorse   = 2_969_118_171_900_000
		bobStartingUSD  = 1000
		ammStartingPool = 10_000
	)
	for _, tc := range []struct {
		name         string
		ownTip       bool
		getsMantissa int64
		removed      bool
	}{
		{name: "own tip at equal quality", ownTip: true, getsMantissa: equalMantissa, removed: true},
		{name: "own tip at worse quality", ownTip: true, getsMantissa: slightlyWorse},
		{name: "other tip at equal quality", getsMantissa: equalMantissa},
		{name: "other tip at worse quality", getsMantissa: slightlyWorse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			env.FundWithIOUs(30_000, 0)
			env.FundBob(1000, bobStartingUSD)
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice,
				amm.XRPAmount(ammStartingPool), amm.IOUAmount(env.GW, "USD", ammStartingPool)).
				TradingFee(tradingFee).Build()))
			env.Close()

			maker := env.Carol
			if tc.ownTip {
				maker = env.Bob
			}
			tipKey := keylet.Offer(maker.ID, env.Seq(maker))
			jtx.RequireTxSuccess(t, env.Submit(offerbuild.OfferCreate(maker,
				state.NewXRPAmountFromInt(3_000_000),
				tx.NewIssuedAmount(tc.getsMantissa, -15, "USD", env.GW.Address)).Build()))
			env.Close()
			tip, pageKey := requireRestingOffer(t, env, tipKey)
			page, err := env.LedgerEntry(pageKey)
			require.NoError(t, err)
			ownerCount := env.OwnerCount(maker)

			result := env.Submit(offerbuild.OfferCreate(env.Bob,
				amm.IOUAmount(env.GW, "USD", 1), state.NewXRPAmountFromInt(1_100_000)).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()

			jtx.RequireIOUBalance(t, env.TestEnv, env.Bob, env.GW, "USD", bobStartingUSD+1)
			if tc.removed {
				jtx.RequireLedgerEntryNotExists(t, env.TestEnv, tipKey)
				jtx.RequireLedgerEntryNotExists(t, env.TestEnv, pageKey)
				jtx.RequireOwnerCount(t, env.TestEnv, maker, ownerCount-1)
				offerbuild.RequireOfferCount(t, env.TestEnv, env.Bob, 0)
				return
			}
			tipAfter, err := env.LedgerEntry(tipKey)
			require.NoError(t, err)
			require.Equal(t, tip, tipAfter)
			pageAfter, err := env.LedgerEntry(pageKey)
			require.NoError(t, err)
			require.Equal(t, page, pageAfter)
			jtx.RequireOwnerCount(t, env.TestEnv, maker, ownerCount)
			for _, node := range result.Metadata.AffectedNodes {
				require.NotContains(t, []string{
					protocol.UpperHex(tipKey.Key[:]), protocol.UpperHex(pageKey.Key[:]),
				}, node.LedgerIndex)
			}
		})
	}
}

func TestAMMBookStep_UnauthorizedTipBehindFilledDemand(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorized bool
	}{
		{name: "unauthorized owner"},
		{name: "authorized owner", authorized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			env.Fund()
			env.FundBob(1000, 0)
			eurIssuer := jtx.NewAccount("eurIssuer")
			env.FundAmount(eurIssuer, uint64(jtx.XRP(30_000)))
			env.Close()
			env.Trust(env.Alice, eurIssuer, "EUR", 100_000)
			env.Trust(env.Carol, eurIssuer, "EUR", 100_000)
			env.Close()
			env.PayIOU(eurIssuer, env.Alice, "EUR", 10_000)
			env.PayIOU(eurIssuer, env.Carol, "EUR", 1000)
			env.Close()

			tipKey := keylet.Offer(env.Carol.ID, env.Seq(env.Carol))
			jtx.RequireTxSuccess(t, env.Submit(offerbuild.OfferCreate(env.Carol,
				tx.NewIssuedAmount(33, -1, "USD", env.GW.Address),
				tx.NewIssuedAmount(3_265_933_019_682_460, -15, "EUR", eurIssuer.Address)).Build()))
			env.Close()

			env.EnableRequireAuth(env.GW)
			env.Close()
			holders := []*jtx.Account{env.Alice, env.Bob}
			if tc.authorized {
				holders = append(holders, env.Carol)
			}
			for _, holder := range holders {
				env.AuthorizeTrustLine(env.GW, holder, "USD")
				env.Trust(holder, env.GW, "USD", 100_000)
			}
			env.Close()
			env.PayIOU(env.GW, env.Alice, "USD", 10_000)
			env.PayIOU(env.GW, env.Bob, "USD", 100)
			env.Close()
			jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice,
				amm.IOUAmount(env.GW, "USD", 10_000), amm.IOUAmount(eurIssuer, "EUR", 10_000)).
				TradingFee(1000).Build()))
			env.Close()
			pool := amm.AMMAccount(t, env, env.USD, tx.Asset{Currency: "EUR", Issuer: eurIssuer.Address})
			env.AuthorizeTrustLine(env.GW, pool, "USD")
			env.Close()
			tip, pageKey := requireRestingOffer(t, env, tipKey)
			ownerCount := env.OwnerCount(env.Carol)

			jtx.RequireTxSuccess(t, env.Submit(offerbuild.OfferCreate(env.Bob,
				amm.IOUAmount(eurIssuer, "EUR", 1),
				tx.NewIssuedAmount(11, -1, "USD", env.GW.Address)).Build()))
			env.Close()

			jtx.RequireIOUBalance(t, env.TestEnv, env.Bob, eurIssuer, "EUR", 1)
			offerbuild.RequireOfferCount(t, env.TestEnv, env.Bob, 0)
			if !tc.authorized {
				jtx.RequireLedgerEntryNotExists(t, env.TestEnv, tipKey)
				jtx.RequireLedgerEntryNotExists(t, env.TestEnv, pageKey)
				jtx.RequireOwnerCount(t, env.TestEnv, env.Carol, ownerCount-1)
				return
			}
			tipAfter, err := env.LedgerEntry(tipKey)
			require.NoError(t, err)
			require.Equal(t, tip, tipAfter)
			jtx.RequireOwnerCount(t, env.TestEnv, env.Carol, ownerCount)
		})
	}
}

func requireRestingOffer(t *testing.T, env *amm.AMMTestEnv, key keylet.Keylet) ([]byte, keylet.Keylet) {
	t.Helper()
	data, err := env.LedgerEntry(key)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	offer, err := state.ParseLedgerOffer(data)
	require.NoError(t, err)
	page := keylet.Keylet{Key: offer.BookDirectory}
	jtx.RequireLedgerEntryExists(t, env.TestEnv, page)
	return data, page
}
