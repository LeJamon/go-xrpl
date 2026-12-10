package rpcenv

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/credential"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/oracle"
	"github.com/LeJamon/go-xrpl/internal/testing/paychan"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
)

// A marker naming any owner-directory entry resumes the walk.
func TestAccountMarkerOnOwnerDirEntryTypes(t *testing.T) {
	env := New(t)
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	gw1 := jtx.NewAccount("gw1")
	gw2 := jtx.NewAccount("gw2")
	env.Fund(alice, bob, gw1, gw2)
	env.Close()

	env.Trust(alice, jtx.USD(gw1, 1000))
	jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreateXRP(alice, uint64(jtx.XRP(10)), jtx.USD(gw1, 1), false).Build()))
	jtx.RequireTxSuccess(t, env.Submit(credential.CredentialCreateText(alice, bob, "abcd").Build()))
	jtx.RequireTxSuccess(t, env.Submit(oracle.OracleSet(alice, 1, oracle.DefaultLastUpdateTime(env.TestEnv)).
		ProviderHex(32).AssetClassHex(8).AddPrice("XRP", "USD", 740, 1).Build()))
	mpt.NewMPTTesterNoFund(t, env.TestEnv, alice).Create(mpt.CreateOpts{})
	create := vault.NewVaultCreate(alice.Address, tx.Asset{Currency: "XRP"})
	create.Common.Fee = "50000000"
	jtx.RequireTxSuccess(t, env.Submit(create))
	jtx.RequireTxSuccess(t, env.Submit(paychan.ChannelCreate(alice, bob, jtx.XRP(1), 100, alice.PublicKeyHex()).Build()))
	env.Trust(alice, jtx.USD(gw2, 1000))
	jtx.RequireTxSuccess(t, env.Submit(offer.OfferCreateXRP(alice, uint64(jtx.XRP(10)), jtx.USD(gw2, 1), false).Build()))
	env.Close()

	objects, rpcErr := env.RPCAs("account_objects", map[string]any{"account": alice.Address, "ledger_index": "validated"}, types.RoleAdmin, types.ApiVersion2)
	require.Nil(t, rpcErr)
	entries := didJSONMap(t, objects)["account_objects"].([]any)

	for _, entryType := range []string{"Credential", "Oracle", "MPTokenIssuance", "Vault"} {
		position := -1
		for i, entry := range entries {
			if entry.(map[string]any)["LedgerEntryType"] == entryType {
				position = i
			}
		}
		require.NotEqual(t, -1, position, entryType)
		marker := entries[position].(map[string]any)["index"].(string) + ",0"
		tail := map[string]int{}
		for _, entry := range entries[position+1:] {
			tail[entry.(map[string]any)["LedgerEntryType"].(string)]++
		}

		for _, tc := range []struct {
			method, list, entryType string
		}{
			{"account_lines", "lines", "RippleState"},
			{"account_offers", "offers", "Offer"},
			{"account_channels", "channels", "PayChannel"},
		} {
			t.Run(entryType+"/"+tc.method, func(t *testing.T) {
				result, rpcErr := env.RPCAs(tc.method, map[string]any{"account": alice.Address, "marker": marker, "ledger_index": "validated"}, types.RoleAdmin, types.ApiVersion2)
				require.Nil(t, rpcErr, marker)
				require.Len(t, didJSONMap(t, result)[tc.list], tail[tc.entryType])
			})
		}
	}
}
