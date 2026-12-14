package rpcenv

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/paychan"
	"github.com/stretchr/testify/require"
)

type accountResultsBackend struct {
	rpcadapter.Backend
	target    *ledger.Ledger
	validated bool
}

func (b *accountResultsBackend) ResolveLedger(context.Context, string) (*ledger.Ledger, bool, error) {
	return b.target, b.validated, nil
}

func TestAccountResultAdaptersPreserveParityAndWireShape(t *testing.T) {
	env := New(t)
	alice := jtx.NewAccount("alice")
	gateway := jtx.NewAccount("gateway")
	empty := jtx.NewAccount("empty")
	env.Fund(alice, gateway, empty)
	env.Close()

	env.Trust(alice, jtx.USD(gateway, 1000))
	jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreateXRP(alice, uint64(jtx.XRP(10)), jtx.USD(gateway, 1), false).Build()))
	jtx.RequireTxSuccess(t, env.Submit(paychan.ChannelCreate(alice, gateway, jtx.XRP(1), 100, alice.PublicKeyHex()).Build()))
	env.Close()

	production := rpcadapter.NewLedgerServiceAdapter(&accountResultsBackend{
		target:    env.LastClosedLedger(),
		validated: true,
	})
	ctx := context.Background()

	lines, err := env.adapter.GetAccountLines(ctx, alice.Address, "validated", "", 1, "")
	require.NoError(t, err)
	productionLines, err := production.GetAccountLines(ctx, alice.Address, "validated", "", 1, "")
	require.NoError(t, err)
	require.Equal(t, productionLines, lines)
	require.NotNil(t, lines.Lines)
	require.NotEmpty(t, lines.Marker)

	offers, err := env.adapter.GetAccountOffers(ctx, alice.Address, "validated", 1, "")
	require.NoError(t, err)
	productionOffers, err := production.GetAccountOffers(ctx, alice.Address, "validated", 1, "")
	require.NoError(t, err)
	require.Equal(t, productionOffers, offers)
	require.NotNil(t, offers.Offers)
	require.NotEmpty(t, offers.Marker)

	channels, err := env.adapter.GetAccountChannels(ctx, alice.Address, "", "validated", 1, "")
	require.NoError(t, err)
	productionChannels, err := production.GetAccountChannels(ctx, alice.Address, "", "validated", 1, "")
	require.NoError(t, err)
	require.Equal(t, productionChannels, channels)
	require.NotNil(t, channels.Channels)
	require.NotEmpty(t, channels.Marker)
	require.Zero(t, channels.Limit, "query results keep the legacy zero limit; handlers use the request limit")

	objects, err := env.adapter.GetAccountObjects(ctx, alice.Address, "validated", nil, 1, "")
	require.NoError(t, err)
	productionObjects, err := production.GetAccountObjects(ctx, alice.Address, "validated", nil, 1, "")
	require.NoError(t, err)
	require.Equal(t, productionObjects, objects)
	require.NotNil(t, objects.AccountObjects)
	require.NotEmpty(t, objects.Marker)

	emptyLines, err := env.adapter.GetAccountLines(ctx, empty.Address, "validated", "", 1, "")
	require.NoError(t, err)
	emptyProductionLines, err := production.GetAccountLines(ctx, empty.Address, "validated", "", 1, "")
	require.NoError(t, err)
	require.Equal(t, emptyProductionLines, emptyLines)
	require.NotNil(t, emptyLines.Lines)

	emptyOffers, err := env.adapter.GetAccountOffers(ctx, empty.Address, "validated", 1, "")
	require.NoError(t, err)
	emptyProductionOffers, err := production.GetAccountOffers(ctx, empty.Address, "validated", 1, "")
	require.NoError(t, err)
	require.Equal(t, emptyProductionOffers, emptyOffers)
	require.NotNil(t, emptyOffers.Offers)

	emptyChannels, err := env.adapter.GetAccountChannels(ctx, empty.Address, "", "validated", 1, "")
	require.NoError(t, err)
	emptyProductionChannels, err := production.GetAccountChannels(ctx, empty.Address, "", "validated", 1, "")
	require.NoError(t, err)
	require.Equal(t, emptyProductionChannels, emptyChannels)
	require.NotNil(t, emptyChannels.Channels)
	require.Zero(t, emptyChannels.Limit)

	emptyObjects, err := env.adapter.GetAccountObjects(ctx, empty.Address, "validated", nil, 1, "")
	require.NoError(t, err)
	emptyProductionObjects, err := production.GetAccountObjects(ctx, empty.Address, "validated", nil, 1, "")
	require.NoError(t, err)
	require.Equal(t, emptyProductionObjects, emptyObjects)
	require.NotNil(t, emptyObjects.AccountObjects)

	for _, test := range []struct {
		method string
		array  string
	}{
		{method: "account_lines", array: "lines"},
		{method: "account_offers", array: "offers"},
		{method: "account_channels", array: "channels"},
		{method: "account_objects", array: "account_objects"},
	} {
		t.Run(test.method+" empty page", func(t *testing.T) {
			result, rpcErr := env.RPC(test.method, map[string]any{
				"account":      empty.Address,
				"ledger_index": "validated",
			})
			require.Nil(t, rpcErr)
			response := result.(map[string]any)
			require.NotNil(t, response[test.array])
			require.Len(t, response[test.array], 0)
			require.NotContains(t, response, "marker")
			if test.method == "account_channels" {
				require.NotContains(t, response, "limit")
			}
		})
	}

	result, rpcErr := env.RPC("account_channels", map[string]any{
		"account":      alice.Address,
		"ledger_index": "validated",
		"limit":        1,
	})
	require.Nil(t, rpcErr)
	response := result.(map[string]any)
	require.Equal(t, uint32(1), response["limit"])
	require.NotEmpty(t, response["marker"])
}
