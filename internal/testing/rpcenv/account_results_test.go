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
	ctx := t.Context()
	for _, tc := range []struct {
		address string
		limit   uint32
		more    bool
	}{
		{alice.Address, 1, true},
		{alice.Address, 20, false},
		{empty.Address, 1, false},
	} {
		checkPage := func(items any, marker string) {
			t.Helper()
			require.NotNil(t, items)
			require.Equal(t, tc.more, marker != "")
			if tc.address == empty.Address {
				require.Empty(t, items)
			} else if !tc.more {
				require.NotEmpty(t, items)
			}
		}

		lines, err := env.adapter.GetAccountLines(ctx, tc.address, "validated", "", tc.limit, "")
		require.NoError(t, err)
		wantLines, err := production.GetAccountLines(ctx, tc.address, "validated", "", tc.limit, "")
		require.NoError(t, err)
		require.Equal(t, wantLines, lines)
		checkPage(lines.Lines, lines.Marker)

		offers, err := env.adapter.GetAccountOffers(ctx, tc.address, "validated", tc.limit, "")
		require.NoError(t, err)
		wantOffers, err := production.GetAccountOffers(ctx, tc.address, "validated", tc.limit, "")
		require.NoError(t, err)
		require.Equal(t, wantOffers, offers)
		checkPage(offers.Offers, offers.Marker)

		channels, err := env.adapter.GetAccountChannels(ctx, tc.address, "", "validated", tc.limit, "")
		require.NoError(t, err)
		wantChannels, err := production.GetAccountChannels(ctx, tc.address, "", "validated", tc.limit, "")
		require.NoError(t, err)
		require.Equal(t, wantChannels, channels)
		checkPage(channels.Channels, channels.Marker)
		require.Zero(t, channels.Limit)
		if tc.more {
			require.Equal(t, 1, len(lines.Lines)+len(offers.Offers)+len(channels.Channels))
		}

		objects, err := env.adapter.GetAccountObjects(ctx, tc.address, "validated", nil, tc.limit, "")
		require.NoError(t, err)
		wantObjects, err := production.GetAccountObjects(ctx, tc.address, "validated", nil, tc.limit, "")
		require.NoError(t, err)
		require.Equal(t, wantObjects, objects)
		checkPage(objects.AccountObjects, objects.Marker)
		if len(objects.AccountObjects) > 0 {
			objects.AccountObjects[0].Index = ""
			require.NotEmpty(t, wantObjects.AccountObjects[0].Index)
		}
	}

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
