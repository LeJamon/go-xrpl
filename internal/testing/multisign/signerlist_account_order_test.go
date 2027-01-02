package multisign_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestSignerListSetAccountOrder(t *testing.T) {
	members := []*jtx.Account{jtx.NewAccount("signer-A"), jtx.NewAccount("signer-B"), jtx.NewAccount("signer-C")}
	slices.SortFunc(members, func(a, b *jtx.Account) int { return state.CompareAccountIDs(a.ID, b.ID) })
	low, middle, high := members[0], members[1], members[2]
	require.Greater(t, low.Address, high.Address, "Base58 and binary order must disagree")

	type signer struct {
		account *jtx.Account
		weight  uint16
	}
	tooMany := make([]signer, 33)
	for i := range tooMany {
		tooMany[i] = signer{high, 0}
	}
	for _, tc := range []struct {
		name        string
		owner       *jtx.Account
		quorum      uint32
		flags       uint32
		legacyFlags bool
		entries     []signer
		want        string
	}{
		{name: "SelfLower", owner: low, quorum: 1, entries: []signer{{low, 1}, {high, 0}}, want: "temBAD_SIGNER"},
		{name: "SelfHigher", owner: high, quorum: 1, entries: []signer{{low, 0}, {high, 1}}, want: "temBAD_WEIGHT"},
		{name: "SelfLowerBeforeQuorum", owner: low, quorum: 7, entries: []signer{{low, 1}, {middle, 2}, {high, 0}}, want: "temBAD_SIGNER"},
		{name: "SelfHigherBeforeQuorum", owner: high, quorum: 7, entries: []signer{{low, 0}, {middle, 2}, {high, 1}}, want: "temBAD_WEIGHT"},
		{name: "TwoZeroWeights", owner: middle, quorum: 1, entries: []signer{{middle, 1}, {high, 0}, {low, 0}}, want: "temBAD_WEIGHT"},
		{name: "ZeroWeightSelf", owner: low, quorum: 1, entries: []signer{{low, 0}}, want: "temBAD_WEIGHT"},
		{name: "Duplicate", owner: high, quorum: 1, entries: []signer{{low, 0}, {middle, 1}, {middle, 2}}, want: "temBAD_SIGNER"},
		{name: "Count", owner: low, quorum: 1, entries: tooMany, want: "temMALFORMED"},
		{name: "ZeroQuorum", owner: low, entries: []signer{{low, 1}, {high, 0}}, want: "temMALFORMED"},
		{name: "Flags", owner: low, flags: invalidTxFlag, quorum: 1, entries: []signer{{low, 1}, {high, 0}}, want: "temINVALID_FLAG"},
		{name: "LegacyFlags", owner: low, flags: invalidTxFlag, legacyFlags: true, quorum: 1, entries: []signer{{low, 1}, {high, 0}}, want: "temBAD_SIGNER"},
		{name: "Unreachable", owner: middle, quorum: 7, entries: []signer{{low, 1}, {high, 2}}, want: "temBAD_QUORUM"},
		{name: "Valid", owner: middle, quorum: 3, entries: []signer{{low, 1}, {high, 2}}, want: "tesSUCCESS"},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%t", tc.name, reverse), func(t *testing.T) {
				env := jtx.NewTestEnv(t)
				env.SetVerifySignatures(true)
				if tc.legacyFlags {
					env.DisableFeature("fixInvalidTxFlags")
				}
				env.Fund(members...)
				env.Close()
				env.EnableOpenLedgerReplay()
				tr := signerlist.NewSignerListSet(tc.owner.Address, tc.quorum)
				tr.SetFlags(tc.flags)
				for _, member := range tc.entries {
					tr.AddSigner(member.account.Address, member.weight)
				}
				if reverse {
					slices.Reverse(tr.SignerEntries)
				}
				checkSignedListOrder(t, env, tc.owner, tr, tc.want)
				if tc.want == "tesSUCCESS" {
					raw, err := env.LedgerEntry(keylet.SignerList(tc.owner.ID))
					require.NoError(t, err)
					list, err := state.ParseSignerList(raw)
					require.NoError(t, err)
					require.Equal(t, tc.quorum, list.SignerQuorum)
					require.Equal(t, []state.AccountSignerEntry{
						{Account: low.Address, SignerWeight: 1},
						{Account: high.Address, SignerWeight: 2},
					}, list.SignerEntries)
				}
			})
		}
	}
}

func checkSignedListOrder(t *testing.T, env *jtx.TestEnv, owner *jtx.Account, tr *signerlist.SignerListSet, want string) {
	t.Helper()
	seq, balance, owners := env.Seq(owner), env.Balance(owner), env.OwnerCount(owner)
	before, err := env.Ledger().StateMapHash()
	require.NoError(t, err)
	tr.SetSequence(seq)
	tr.Fee = fmt.Sprint(env.BaseFee())
	env.SignWith(tr, owner)
	wire, err := tx.SerializeTransaction(tr)
	require.NoError(t, err)
	parsed, err := tx.ParseFromBinary(wire)
	require.NoError(t, err)
	list := parsed.(*signerlist.SignerListSet)
	eng := engine.NewEngineForLedger(env.Ledger(), tx.EngineConfig{Rules: env.Rules(), BaseFee: env.BaseFee()})
	preflight := eng.Preflight(list)
	require.Equal(t, tr.SignerEntries, list.SignerEntries)
	result := env.SubmitWithOptions(list, jtx.SubmitOptions{SkipSignature: true})
	require.Equal(t, want, preflight.String())
	require.Equal(t, want, result.Code)
	require.Equal(t, tr.SignerEntries, list.SignerEntries)
	afterWire, err := tx.SerializeTransaction(list)
	require.NoError(t, err)
	require.Equal(t, wire, afterWire)
	if want != "tesSUCCESS" {
		require.False(t, result.Applied)
		require.Zero(t, result.Fee)
		require.Nil(t, result.Metadata)
		require.Equal(t, seq, env.Seq(owner))
		require.Equal(t, balance, env.Balance(owner))
		require.Equal(t, owners, env.OwnerCount(owner))
		require.Zero(t, env.Ledger().OpenTxCount())
		after, err := env.Ledger().StateMapHash()
		require.NoError(t, err)
		require.Equal(t, before, after)
		env.Close()
		require.Zero(t, env.LastClosedLedger().TxCount())
		return
	}
	require.Equal(t, env.BaseFee(), result.Fee)
	env.Close()
	require.Equal(t, balance-env.BaseFee(), env.Balance(owner))
	require.Equal(t, seq+1, env.Seq(owner))
	require.Equal(t, owners+1, env.OwnerCount(owner))
	id, err := tx.ComputeTransactionHash(tr)
	require.NoError(t, err)
	record, found, err := env.LastClosedLedger().GetTransaction(id)
	require.NoError(t, err)
	require.True(t, found)
	stored, _, err := tx.SplitTxWithMetaBlobStrict(record)
	require.NoError(t, err)
	require.Equal(t, wire, stored)
}
