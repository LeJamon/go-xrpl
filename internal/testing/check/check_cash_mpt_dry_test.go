package check_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	checkbuilder "github.com/LeJamon/go-xrpl/internal/testing/check"
	mptbuilder "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestCheckCashMPTZeroOutput(t *testing.T) {
	withoutCleanup := []string{"fixCleanup3_2_0", "fixCleanup3_3_0", "fixCleanup3_4_0", "fixCleanup3_5_0"}
	legacy := append(withoutCleanup, "SingleAssetVault", "LendingProtocol", "Sponsor", "BatchV1_1", "PermissionDelegationV1_1")
	for _, tc := range []struct {
		name                                string
		sendMax                             int64
		fee                                 uint16
		disabled                            []string
		held, locked, sponsored, lowReserve bool
		atLimit, changeFee, golden          bool
		want                                string
	}{
		{name: "positive target", sendMax: 2, fee: 25_000, golden: true, want: jtx.TecPATH_DRY},
		{name: "large target", sendMax: 100, fee: 25_000, want: jtx.TecPATH_DRY},
		{name: "minimum fee", sendMax: 100, fee: 1, want: jtx.TecPATH_DRY},
		{name: "maximum fee", sendMax: 2, fee: 50_000, want: jtx.TecPATH_DRY},
		{name: "issuance at capacity", sendMax: 100, fee: 25_000, atLimit: true, want: jtx.TecPATH_DRY},
		{name: "fee added after creation", sendMax: 100, changeFee: true, want: jtx.TecPATH_DRY},
		{name: "existing holding", sendMax: 2, fee: 25_000, held: true, want: jtx.TecPATH_DRY},
		{name: "reserve sponsored", sendMax: 2, fee: 25_000, sponsored: true, want: jtx.TecPATH_DRY},
		{name: "before cleanup", sendMax: 2, fee: 25_000, disabled: withoutCleanup, want: jtx.TecPATH_DRY},
		{name: "legacy", sendMax: 2, fee: 25_000, disabled: legacy, want: jtx.TecPATH_DRY},
		{name: "zero target", sendMax: 1, fee: 25_000, want: jtx.TecPATH_PARTIAL},
		{name: "locked destination", sendMax: 2, fee: 25_000, held: true, locked: true, want: jtx.TecLOCKED},
		{name: "insufficient reserve", sendMax: 2, fee: 25_000, lowReserve: true, want: jtx.TecINSUFFICIENT_RESERVE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			env.EnableOpenLedgerReplay()
			env.EnableFeature("MPTokensV2")
			if tc.changeFee {
				env.EnableFeature("DynamicMPT")
			}
			for _, name := range tc.disabled {
				env.DisableFeature(name)
			}
			env.Close()
			issuer, alice, bob := jtx.NewAccount("cash-review-issuer"), jtx.NewAccount("alice"), jtx.NewAccount("bob")
			env.Fund(issuer, alice, bob)
			env.Close()
			submit := func(tr tx.Transaction) {
				t.Helper()
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
				env.Close()
			}
			issuanceID := keylet.MakeMPTID(env.Seq(issuer), issuer.ID)
			id := protocol.UpperHex(issuanceID[:])
			amount := func(n int64) tx.Amount { return state.NewMPTAmountWithIssuanceID(n, issuer.Address, id) }
			issue := mpt.NewMPTokenIssuanceCreate(issuer.Address)
			issue.MaximumAmount = new(uint64(10_000))
			if tc.atLimit {
				issue.MaximumAmount = new(uint64(1))
			}
			flags := mptbuilder.TfMPTCanTransfer
			if tc.locked {
				flags |= mptbuilder.TfMPTCanLock
			}
			issue.SetFlags(flags)
			issue.TransferFee = optionalCheckMPTFee(tc.fee)
			submit(issue)
			submit(mpt.NewMPTokenAuthorize(alice.Address, id))
			submit(payment.PayIssued(issuer, alice, amount(1)).Build())
			if tc.held {
				submit(mpt.NewMPTokenAuthorize(bob.Address, id))
			}
			if tc.sponsored {
				set := sponsor.NewSponsorshipSet(issuer.Address)
				set.Sponsee = bob.Address
				set.RemainingOwnerCountDelta = new(int32(1))
				submit(set)
			}
			check := keylet.Check(alice.ID, env.Seq(alice))
			submit(checkbuilder.CheckCreate(alice, bob, amount(tc.sendMax)).Build())
			if tc.changeFee {
				change := mpt.NewMPTokenIssuanceSet(issuer.Address, id)
				change.TransferFee = new(uint16(25_000))
				submit(change)
			}
			if tc.locked {
				lock := mpt.NewMPTokenIssuanceSet(issuer.Address, id)
				lock.Holder = bob.Address
				lock.SetFlags(mptbuilder.TfMPTLock)
				submit(lock)
			}
			if tc.lowReserve {
				remaining := env.ReserveBase() + env.ReserveIncrement() - 1
				submit(payment.Pay(bob, alice, env.Balance(bob)-remaining-env.BaseFee()).Build())
			}

			seq, balance, owners := env.Seq(bob), env.Balance(bob), env.OwnerCount(bob)
			cash := checkbuilder.CheckCashDeliverMin(bob, protocol.Hash256Hex(check.Key), amount(1)).Build()
			if tc.sponsored {
				cash.Sponsor = issuer.Address
				cash.SponsorFlags = new(tx.SpfSponsorReserve)
			}
			result := env.SubmitSignedBinary(cash)
			env.Close()
			if tc.golden {
				requireDryMPTLedger(t, env, cash)
			}
			jtx.RequireTxClaimed(t, result, tc.want)
			require.Equal(t, uint64(10), result.Fee)
			require.NotNil(t, result.Metadata)
			require.Equal(t, result.Result, result.Metadata.TransactionResult)
			require.Nil(t, result.Metadata.DeliveredAmount)
			require.Len(t, result.Metadata.AffectedNodes, 1)
			node := result.Metadata.AffectedNodes[0]
			require.Equal(t, "ModifiedNode", node.NodeType)
			require.Equal(t, "AccountRoot", node.LedgerEntryType)
			require.Equal(t, protocol.Hash256Hex(keylet.Account(bob.ID).Key), node.LedgerIndex)
			jtx.RequireSequence(t, env, bob, seq+1)
			jtx.RequireBalance(t, env, bob, balance-result.Fee)
			jtx.RequireOwnerCount(t, env, bob, owners)
			jtx.RequireLedgerEntryExists(t, env, check)
			jtx.RequireOwnerDirectoryContains(t, env, alice, check.Key, true)
			jtx.RequireOwnerDirectoryContains(t, env, bob, check.Key, true)
			require.Equal(t, tc.held, env.LedgerEntryExists(keylet.MPTokenByID(issuanceID, bob.ID)))
			data, err := env.LedgerEntry(keylet.MPTokenByID(issuanceID, alice.ID))
			require.NoError(t, err)
			holding, err := state.ParseMPToken(data)
			require.NoError(t, err)
			require.Equal(t, uint64(1), holding.MPTAmount)
		})
	}
}

func requireDryMPTLedger(t *testing.T, env *jtx.TestEnv, cash tx.Transaction) {
	t.Helper()
	closed := env.LastClosedLedger()
	id, err := tx.ComputeTransactionHash(cash)
	require.NoError(t, err)
	require.Equal(t, "7D801E399F8E5485C3D84C2BC5EFA42E7B55280CB35ECD71D6650E1589656FF0", protocol.Hash256Hex(id))
	raw, found, err := closed.GetTransaction(id)
	require.NoError(t, err)
	require.True(t, found)
	_, meta, err := tx.SplitTxWithMetaBlobStrict(raw)
	require.NoError(t, err)
	const wantMeta = "201C00000000F8E51100612500000007554C4FF9CC1191D3DCA19A7ACE3ECABCE55B4F3CEB0A6A9B" +
		"F6A33BD78EE46A769D56DE3BE7FDF6864FB024807B36BFCB4607E7CDA7D4C155C7AFB4B0973D6389" +
		"38BFE6240000000462400000003B9ACA00E1E7220080000024000000052D0000000062400000003B" +
		"9AC9F68114F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90FE1E1F1031080"
	assert.Equal(t, wantMeta, protocol.UpperHex(meta))
	h := closed.Header()
	assert.Equal(t, "19DB8295834AC6CFF9257E4E564050385B3C71A9E52658F4BE7A799E9C1AA3C5", protocol.Hash256Hex(h.ParentHash))
	assert.Equal(t, "837A3B763A90F26FDD595FA9C2B390F33B1064AD94923309FA5CA7051499293E", protocol.Hash256Hex(h.AccountHash))
	assert.Equal(t, "E47D53FD26A94A6C0463ABBF1652EB5F57CD6824A54635B70DACDABC1C8D0668", protocol.Hash256Hex(h.TxHash))
	assert.Equal(t, "52E12C5CC2BC7D428F9022923155DF3B7AA4DA12FCF6E0F4A3850B201670E6F8", protocol.Hash256Hex(h.Hash))
}
