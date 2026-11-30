package amm_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
)

func TestAMMPathfinderUsesRulesFreeNumberScale(t *testing.T) {
	amm.TestAMM(t, nil, 30, func(env *amm.AMMTestEnv, ammAccount *jtx.Account) {
		env.FundBob(30_000, 0)
		env.Trust(env.Bob, env.GW, "USD", 100_000)
		env.Close()

		closed := env.Ledger()
		closeTime := closed.CloseTime().Add(time.Duration(closed.CloseTimeResolution()) * time.Second)
		require.NoError(t, closed.Close(closeTime, 0))

		scales := []struct {
			name    string
			enable  [][32]byte
			disable [][32]byte
		}{
			{
				name:    "small",
				disable: [][32]byte{amendment.FeatureSingleAssetVault, amendment.FeatureLendingProtocol},
			},
			{
				name:    "large-legacy",
				enable:  [][32]byte{amendment.FeatureSingleAssetVault},
				disable: [][32]byte{amendment.FeatureFixCleanup3_2_0, amendment.FeatureFixCleanup3_3_0},
			},
			{
				name:   "large",
				enable: [][32]byte{amendment.FeatureSingleAssetVault, amendment.FeatureFixCleanup3_3_0},
			},
		}

		quotes := make(map[string]string, len(scales))
		for _, scale := range scales {
			builder := amendment.NewRulesBuilder()
			for _, id := range closed.Rules().EnabledIDs() {
				builder.Enable(id)
			}
			for _, id := range scale.enable {
				builder.Enable(id)
			}
			for _, id := range scale.disable {
				builder.Disable(id)
			}
			view, err := ledger.NewOpenWithRules(closed, closeTime, builder.Build())
			require.NoError(t, err)

			request := pathfinder.NewPathRequest(
				env.Alice.ID,
				env.Bob.ID,
				tx.NewXRPAmount(1_234_567),
				nil,
				[]payment.Issue{{Currency: "USD", Issuer: env.GW.ID}},
				false,
			)
			request.SetSearchLevel(7)
			result := request.Execute(view)
			require.Len(t, result.Alternatives, 1, scale.name)
			quotes[scale.name] = result.Alternatives[0].SourceAmount.Value()
		}

		require.Equal(t, quotes["large"], quotes["small"])
		require.Equal(t, quotes["large"], quotes["large-legacy"])
	})
}
