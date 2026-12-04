package offer

import (
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	paymentPkg "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/stretchr/testify/require"
)

func TestPathfinderLimitsOfferInputWithoutRules(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice, bob, mm, gw := jtx.NewAccount("alice"), jtx.NewAccount("bob"), jtx.NewAccount("mm"), jtx.NewAccount("gw")
	for _, account := range []*jtx.Account{alice, bob, mm, gw} {
		env.FundAmount(account, uint64(jtx.XRP(10_000)))
	}
	env.Close()
	eur := func(value float64) tx.Amount { return tx.NewIssuedAmountFromFloat64(value, "EUR", gw.Address) }
	for _, account := range []*jtx.Account{alice, bob, mm} {
		env.Trust(account, eur(1_000))
	}
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, mm, eur(100)).Build()))
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(OfferCreate(mm, tx.NewXRPAmount(3_000_000), eur(1)).Build()))
	env.Close()

	closed := env.Ledger()
	closeTime := closed.CloseTime().Add(time.Duration(closed.CloseTimeResolution()) * time.Second)
	require.NoError(t, closed.Close(closeTime, 0))

	quotes := map[bool]string{}
	for _, reducedOffersV2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("fixReducedOffersV2=%v", reducedOffersV2), func(t *testing.T) {
			builder := amendment.NewRulesBuilder()
			for _, id := range closed.Rules().EnabledIDs() {
				builder.Enable(id)
			}
			if reducedOffersV2 {
				builder.Enable(amendment.FeatureFixReducedOffersV2)
			} else {
				builder.Disable(amendment.FeatureFixReducedOffersV2)
			}
			view, err := ledger.NewOpenWithRules(closed, closeTime, builder.Build())
			require.NoError(t, err)

			sendMax := tx.NewXRPAmount(1_234_567)
			request := pathfinder.NewPathRequest(alice.ID, bob.ID, eur(-1), &sendMax,
				[]paymentPkg.Issue{{Currency: "XRP"}}, true)
			request.SetSearchLevel(7)
			result := request.Execute(view)
			require.Len(t, result.Alternatives, 1)
			quotes[reducedOffersV2] = result.Alternatives[0].DestinationAmount.Value()
		})
	}
	require.Equal(t, "0.4115223333333334", quotes[false])
	require.Equal(t, quotes[false], quotes[true])
}

func TestPathfinderXRPSourceWithoutSendMax(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice, bob, gw := jtx.NewAccount("alice"), jtx.NewAccount("bob"), jtx.NewAccount("gw")
	for _, account := range []*jtx.Account{alice, bob, gw} {
		env.FundAmount(account, uint64(jtx.XRP(200_000)))
	}
	env.Close()
	destination := tx.NewIssuedAmount(1, 0, "USD", gw.Address)
	env.Trust(bob, destination)
	env.Close()
	price := tx.NewXRPAmount(100_000_000_000)
	jtx.RequireTxSuccess(t, env.Submit(OfferCreate(gw, price, destination).Build()))
	env.Close()

	limit := tx.NewXRPAmount(price.Drops() - 1)
	for _, tt := range []struct {
		name    string
		sendMax *tx.Amount
		count   int
	}{
		{"unlimited", nil, 1},
		{"exact", &price, 1},
		{"one drop short", &limit, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := pathfinder.NewPathRequest(alice.ID, bob.ID, destination, tt.sendMax,
				[]paymentPkg.Issue{{Currency: "XRP"}}, false)
			result := request.Execute(env.Ledger())
			require.Len(t, result.Alternatives, tt.count)
			if tt.count > 0 {
				require.Equal(t, price.Drops(), result.Alternatives[0].SourceAmount.Drops())
			}
		})
	}
}
