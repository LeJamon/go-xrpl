package nft_test

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	nft "github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestNFTokenBurnByIssuerOwnerAccountMetadata(t *testing.T) {
	for _, tc := range []struct {
		name        string
		heldTokens  int
		pageRemoved bool
	}{
		{name: "owner page kept", heldTokens: 2},
		{name: "owner page removed", heldTokens: 1, pageRemoved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableOpenLedgerReplay()
			issuer, owner, buyer := jtx.NewAccount("alice"), jtx.NewAccount("bob"), jtx.NewAccount("carol")
			env.Fund(issuer, owner, buyer)
			env.Close()

			flags := nftoken.NFTokenFlagTransferable | nftoken.NFTokenFlagBurnable
			held := make([]string, tc.heldTokens)
			for i := range held {
				held[i] = nft.GetNextNFTokenID(env, issuer, 0, flags, 0)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(issuer, 0).Transferable().Burnable().Build()))
				offer := nft.GetOfferIndex(env, issuer)
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(issuer, held[i], tx.NewXRPAmount(0)).Destination(owner).Build()))
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenAcceptSellOffer(owner, offer).Build()))
				env.Close()
			}

			ownerKey := keylet.Account(owner.ID)
			offerSortsFirst := false
			for range 8 {
				offerKey := keylet.NFTokenOffer(buyer.ID, env.Seq(buyer))
				offerSortsFirst = offerSortsFirst || bytes.Compare(offerKey.Key[:], ownerKey.Key[:]) < 0
				jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, held[0], tx.NewXRPAmount(1000), owner).Destination(owner).Build()))
			}
			env.Close()
			require.True(t, offerSortsFirst, "an offer key must sort before the owner's account key")

			before, err := state.ReadAccountRoot(env.Ledger(), owner.ID)
			require.NoError(t, err)
			require.Equal(t, uint32(1), before.OwnerCount)

			env.SetOpenLedger(false)
			res := env.Submit(nft.NFTokenBurn(issuer, held[0]).Owner(owner).Build())
			jtx.RequireTxSuccess(t, res)

			var nodes []tx.AffectedNode
			for _, node := range res.Metadata.AffectedNodes {
				if strings.EqualFold(node.LedgerIndex, hex.EncodeToString(ownerKey.Key[:])) {
					nodes = append(nodes, node)
				}
			}
			require.Len(t, nodes, 1)
			node := nodes[0]
			require.Equal(t, "ModifiedNode", node.NodeType)
			require.Equal(t, strings.ToUpper(hex.EncodeToString(before.PreviousTxnID[:])), node.PreviousTxnID())
			require.Equal(t, before.PreviousTxnLgrSeq, node.PreviousTxnLgrSeq())
			if tc.pageRemoved {
				require.Equal(t, map[string]any{"OwnerCount": uint32(1)}, node.PreviousFields())
				require.NotEmpty(t, node.FinalFields())
				require.Zero(t, env.OwnerCount(owner))
				return
			}
			require.Empty(t, node.PreviousFields())
			require.Empty(t, node.FinalFields())
			require.Equal(t, uint32(1), env.OwnerCount(owner))
		})
	}
}
