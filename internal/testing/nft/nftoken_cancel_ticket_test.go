package nft_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/ticket"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestNFTokenCancelOfferTicket(t *testing.T) {
	for _, rules := range []struct {
		name     string
		disabled []string
	}{
		{"current", nil},
		{"before cleanup", []string{"fixCleanup3_2_0"}},
		{"legacy", []string{"fixCleanup3_2_0", "Cosign", "Sponsor", "fixIncludeKeyletFields"}},
	} {
		t.Run(rules.name, func(t *testing.T) {
			testCancelWithTicket(t, rules.disabled)
		})
	}
}

func testCancelWithTicket(t *testing.T, disabled []string) {
	t.Helper()
	// Closed-ledger roots from rippled 3.5.0 for the signed transactions below.
	for _, tc := range []struct {
		name       string
		tickets    uint32
		withOffer  bool
		offerFirst bool
		txRoot     string
		stateRoot  string
	}{
		{
			name: "ticket alone", tickets: 1,
			txRoot:    "F0A365F8405561E2689223B03ACCB30E2F8577A0CFDF72F59E3BC345A4032E5F",
			stateRoot: "8370784C32D2FBB1218AB671DC85934CF3B2EE4536781041DC3BE1D7486F7E01",
		},
		{
			name: "offer then ticket", tickets: 1, withOffer: true, offerFirst: true,
			txRoot:    "299B6A5B3F41A79CD34DCB0E5B177095304E4C6FEFF00386B196E8DA3B5B8303",
			stateRoot: "3F6081C1DF6231B7754BA1DD8AE94F645E1F5AC0FDF2816E18B612323E149EA7",
		},
		{
			name: "ticket then offer", tickets: 1, withOffer: true,
			txRoot:    "593056648A4F53A3CB6DF93D3AD2854BF8D989AC99D26E4E774E2F276E6FFA6D",
			stateRoot: "2DAD7D95D03CC615A216694C1EA5E91EA83896F68D2FA7424944BF6D64CB5A23",
		},
		{
			name: "second ticket then offer", tickets: 2, withOffer: true,
			txRoot:    "B6CED96A364D5522C8DCC4A0DF6EF7D688DDA7817F706F52F09CA08C8C210DF6",
			stateRoot: "45EC90BE26963B6A8B15544E37C3D2BC1FB6B95849CA36F539260118C0CA9327",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			for _, feature := range disabled {
				env.DisableFeature(feature)
			}
			env.SetVerifySignatures(true)
			owner := jtx.NewAccount("auction-holder-11")
			env.FundAmountNoRipple(owner, 5_000_000_000)
			env.Close()
			env.EnableOpenLedgerReplay()

			var offer, offersDir keylet.Keylet
			if tc.withOffer {
				id := nft.GetNextNFTokenID(env, owner, 7, nftoken.NFTokenFlagTransferable, 0)
				token, err := protocol.Hash256FromHex(id)
				require.NoError(t, err)
				offersDir = keylet.NFTSells(token)
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(nft.NFTokenMint(owner, 7).Transferable().Build()))
				env.Close()
				offer = keylet.NFTokenOffer(owner.ID, env.Seq(owner))
				sell := nft.NFTokenCreateSellOffer(owner, id, tx.NewXRPAmount(50)).Build()
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(sell))
				env.Close()
			}
			first := env.Seq(owner) + 1
			jtx.RequireTxSuccess(t, env.SubmitSignedBinary(ticket.NewTicketCreate(owner.Address, tc.tickets)))
			env.Close()
			used := first + tc.tickets - 1
			ticketKey := keylet.Ticket(owner.ID, used)
			ids := []string{protocol.Hash256Hex(ticketKey.Key)}
			if tc.withOffer {
				ids = append(ids, protocol.Hash256Hex(offer.Key))
				if tc.offerFirst {
					ids[0], ids[1] = ids[1], ids[0]
				}
			}

			balance, seq, owners := env.Balance(owner), env.Seq(owner), env.OwnerCount(owner)
			cancel := nftoken.NewNFTokenCancelOffer(owner.Address, ids)
			result := env.SubmitSignedBinary(jtx.WithTicketSeq(cancel, used))
			jtx.RequireTxClaimed(t, result, jtx.TecNO_PERMISSION)
			require.False(t, result.ApplyInvoked)
			require.True(t, result.Applied)
			require.Equal(t, uint64(10), result.Fee)
			require.NotNil(t, result.Metadata)
			require.Equal(t, ter.TecNO_PERMISSION, result.Metadata.TransactionResult)
			require.Len(t, result.Metadata.AffectedNodes, 3)
			nodes := make(map[string]string)
			for _, node := range result.Metadata.AffectedNodes {
				nodes[node.LedgerIndex] = node.NodeType
			}
			require.Equal(t, map[string]string{
				protocol.Hash256Hex(keylet.Account(owner.ID).Key):  "ModifiedNode",
				protocol.Hash256Hex(keylet.OwnerDir(owner.ID).Key): "ModifiedNode",
				protocol.Hash256Hex(ticketKey.Key):                 "DeletedNode",
			}, nodes)
			env.Close()
			require.Equal(t, balance-10, env.Balance(owner))
			require.Equal(t, seq, env.Seq(owner))
			require.Equal(t, owners-1, env.OwnerCount(owner))
			require.Equal(t, tc.tickets-1, env.TicketCount(owner))
			jtx.RequireLedgerEntryNotExists(t, env, ticketKey)
			jtx.RequireOwnerDirectoryContains(t, env, owner, ticketKey.Key, false)
			if tc.tickets == 2 {
				jtx.RequireLedgerEntryExists(t, env, keylet.Ticket(owner.ID, first))
			}
			if tc.withOffer {
				jtx.RequireLedgerEntryExists(t, env, offer)
				jtx.RequireLedgerEntryExists(t, env, offersDir)
				jtx.RequireOwnerDirectoryContains(t, env, owner, offer.Key, true)
			}
			header := env.LastClosedLedger().Header()
			require.Equal(t, tc.txRoot, protocol.Hash256Hex(header.TxHash))
			require.Equal(t, tc.stateRoot, protocol.Hash256Hex(header.AccountHash))
		})
	}
}

func TestNFTokenCancelOfferTicketBuy(t *testing.T) {
	env := jtx.NewTestEnv(t)
	seller, buyer := jtx.NewAccount("seller"), jtx.NewAccount("buyer")
	env.Fund(seller, buyer)
	env.Close()
	id := nft.GetNextNFTokenID(env, seller, 7, nftoken.NFTokenFlagTransferable, 0)
	token, err := protocol.Hash256FromHex(id)
	require.NoError(t, err)
	jtx.RequireTxSuccess(t, env.SubmitSignedBinary(nft.NFTokenMint(seller, 7).Transferable().Build()))
	first := env.CreateTickets(buyer, 5)
	env.Close()
	offer := keylet.NFTokenOffer(buyer.ID, env.Seq(buyer))
	buy := nft.NFTokenCreateBuyOffer(buyer, id, tx.NewXRPAmount(50), seller).Build()
	jtx.RequireTxSuccess(t, env.SubmitSignedBinary(buy))
	env.Close()

	ticketID := func(seq uint32) string { return protocol.Hash256Hex(keylet.Ticket(buyer.ID, seq).Key) }
	offerID := protocol.Hash256Hex(offer.Key)
	seq, balance := env.Seq(buyer), env.Balance(buyer)
	ordinary := env.SubmitSignedBinary(nft.NFTokenCancelOffer(buyer, ticketID(first)).Build())
	jtx.RequireTxClaimed(t, ordinary, jtx.TecNO_PERMISSION)
	require.Equal(t, seq+1, env.Seq(buyer))
	require.Equal(t, uint32(5), env.TicketCount(buyer))

	cancel := func(use uint32, ids ...string) jtx.TxResult {
		t.Helper()
		return env.SubmitSignedBinary(jtx.WithTicketSeq(nft.NFTokenCancelOffer(buyer, ids...).Build(), use))
	}
	dup := cancel(first, ticketID(first), ticketID(first))
	jtx.RequireTxFail(t, dup, "temMALFORMED")
	require.False(t, dup.Applied)
	require.Zero(t, dup.Fee)
	require.Nil(t, dup.Metadata)
	require.Equal(t, balance-10, env.Balance(buyer))

	mixed := cancel(first, offerID, ticketID(first))
	jtx.RequireTxClaimed(t, mixed, jtx.TecNO_PERMISSION)
	require.False(t, mixed.ApplyInvoked)
	jtx.RequireLedgerEntryNotExists(t, env, keylet.Ticket(buyer.ID, first))
	jtx.RequireLedgerEntryExists(t, env, offer)
	jtx.RequireLedgerEntryExists(t, env, keylet.NFTBuys(token))
	jtx.RequireOwnerDirectoryContains(t, env, buyer, offer.Key, true)
	require.Equal(t, uint32(5), env.OwnerCount(buyer))
	require.Equal(t, uint32(4), env.TicketCount(buyer))
	jtx.RequireTxClaimed(t, cancel(first+1, offerID, ticketID(first+2)), jtx.TecNO_PERMISSION)
	jtx.RequireTxClaimed(t, cancel(first+2, protocol.Hash256Hex(keylet.Account(buyer.ID).Key)), jtx.TecNO_PERMISSION)
	jtx.RequireTxSuccess(t, cancel(first+3, ticketID(first)))
	jtx.RequireLedgerEntryExists(t, env, offer)
	jtx.RequireTxSuccess(t, cancel(first+4, offerID))
	jtx.RequireLedgerEntryNotExists(t, env, offer)
	jtx.RequireLedgerEntryNotExists(t, env, keylet.NFTBuys(token))
	require.Equal(t, seq+1, env.Seq(buyer))
	require.Equal(t, balance-60, env.Balance(buyer))
	require.Zero(t, env.TicketCount(buyer))
	require.Zero(t, env.OwnerCount(buyer))
}
