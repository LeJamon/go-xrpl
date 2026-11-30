package nft_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestNFTokenCreateSellOffer_PreservesDirectoryLedgerIndex(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
	jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build()))
	env.Close()

	first := env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(1)).Build())
	jtx.RequireTxSuccess(t, first)
	env.Close()

	tokenID, err := protocol.Hash256FromHex(nftID)
	require.NoError(t, err)
	dirs := []keylet.Keylet{keylet.OwnerDir(alice.ID), keylet.NFTSells(tokenID)}
	for _, dir := range dirs {
		data, err := env.LedgerEntry(dir)
		require.NoError(t, err)
		fields, err := binarycodec.DecodeBytes(data)
		require.NoError(t, err)
		fields["LedgerIndex"] = protocol.Hash256Hex(dir.Key)
		updated, err := binarycodec.EncodeDecodedFields(fields)
		require.NoError(t, err)
		require.NoError(t, env.Ledger().Update(dir, updated))
	}

	offerKey := keylet.NFTokenOffer(alice.ID, env.Seq(alice))
	result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(2)).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	for _, dir := range dirs {
		data, err := env.LedgerEntry(dir)
		require.NoError(t, err)
		fields, err := binarycodec.DecodeBytes(data)
		require.NoError(t, err)
		require.Equal(t, protocol.Hash256Hex(dir.Key), fields["LedgerIndex"])

		page, err := state.ParseDirectoryNode(data)
		require.NoError(t, err)
		require.Contains(t, page.Indexes, offerKey.Key)
	}
}
