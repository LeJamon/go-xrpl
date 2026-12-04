package rpcenv

import (
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestAccountObjectsTerminalNFTPageMarker(t *testing.T) {
	env := New(t)
	owner := jtx.NewAccount("owner")
	env.Fund(owner)
	env.Close()

	index := protocol.Hash256Hex(keylet.NFTokenPageMax(owner.ID).Key)
	query := func(marker string) []map[string]any {
		t.Helper()
		result, rpcErr := env.RPC("account_objects", map[string]any{
			"account": owner.Address, "ledger_index": "validated", "type": "nft_page", "marker": marker,
		})
		require.Nil(t, rpcErr)
		response := result.(map[string]any)
		require.NotContains(t, response, "marker")
		return response["account_objects"].([]map[string]any)
	}

	marker := "0," + index
	require.Empty(t, query(marker))

	jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(owner, 0).Build()))
	env.Close()
	for _, cursor := range []string{marker, marker + "\x00ignored"} {
		objects := query(cursor)
		require.Len(t, objects, 1)
		require.Equal(t, "NFTokenPage", objects[0]["LedgerEntryType"])
		require.Equal(t, index, objects[0]["index"])
		require.Len(t, objects[0]["NFTokens"], 1)
	}
}
