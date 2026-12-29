package multisign_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestSignerListSetMemberName(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		for _, replace := range []bool{false, true} {
			for _, tc := range []struct {
				name      string
				first     string
				second    string
				badWeight bool
				badFlag   bool
				badMemo   bool
				want      ter.Result
			}{
				{name: "Named", first: "SignerEntry", second: "SignerEntry", want: ter.TesSUCCESS},
				{name: "First", first: "TemplateEntry", second: "SignerEntry", want: ter.TemMALFORMED},
				{name: "Second", first: "SignerEntry", second: "TemplateEntry", want: ter.TemMALFORMED},
				{name: "BeforeWeight", first: "SignerEntry", second: "TemplateEntry", badWeight: true, want: ter.TemMALFORMED},
				{name: "AfterFlags", first: "TemplateEntry", second: "SignerEntry", badFlag: true, want: ter.TemINVALID_FLAG},
				{name: "UnrelatedMemo", first: "SignerEntry", second: "SignerEntry", badMemo: true, want: ter.TesSUCCESS},
			} {
				name := fmt.Sprintf("cleanup=%t/replace=%t/%s", cleanup, replace, tc.name)
				t.Run(name, func(t *testing.T) {
					env := jtx.NewTestEnv(t)
					env.SetVerifySignatures(true)
					if !cleanup {
						env.DisableFeature("fixCleanup3_5_0")
					}
					owner, a, b := jtx.NewAccount("array-owner"), jtx.NewAccount("array-one"), jtx.NewAccount("array-two")
					env.Fund(owner, a, b)
					env.Close()
					if replace {
						seed := signerlist.NewSignerListSet(owner.Address, 1)
						seed.AddSigner(a.Address, 1)
						jtx.RequireTxSuccess(t, env.SubmitSignedBinary(seed))
						env.Close()
					}
					weight := 1
					if tc.badWeight {
						weight = 0
					}
					fields := map[string]any{
						"TransactionType": "SignerListSet",
						"Account":         owner.Address, "Fee": "10", "Sequence": env.Seq(owner),
						"SignerQuorum": 2,
						"SignerEntries": []any{
							map[string]any{tc.first: map[string]any{"SignerWeight": weight, "Account": a.Address}},
							map[string]any{tc.second: map[string]any{"SignerWeight": 2, "Account": b.Address}},
						},
					}
					if tc.badFlag {
						fields["Flags"] = invalidTxFlag
					}
					want := tc.want
					if tc.badMemo {
						fields["Memos"] = []any{map[string]any{"TemplateEntry": map[string]any{"MemoData": "AB"}}}
						if cleanup {
							want = ter.TemMALFORMED
						}
					}
					data, err := json.Marshal(fields)
					require.NoError(t, err)
					tr, err := tx.ParseJSON(data)
					require.NoError(t, err)
					env.SignWith(tr, owner)
					wire, err := tx.SerializeTransaction(tr)
					require.NoError(t, err)
					pending, err := openledger.ParsePendingTx(wire)
					require.NoError(t, err)
					local := ter.TesSUCCESS
					if tc.first != "SignerEntry" || tc.second != "SignerEntry" || tc.badMemo {
						local = ter.TemMALFORMED
					}
					require.Equal(t, local, tx.PassesTransactionLocalChecks(pending.Parsed))
					checkSignerMemberCandidate(t, env, owner, pending, want)
					current, err := tx.CurrentTransactionFields(pending.Parsed)
					require.NoError(t, err)
					encoded, err := binarycodec.EncodeDecodedFields(current)
					require.NoError(t, err)
					require.Equal(t, wire, encoded)
					if tc.name == "Named" {
						jtx.RequireTxSuccess(t, env.SubmitWithOptions(pending.Parsed, jtx.SubmitOptions{SkipSignature: true}))
						env.Close()
						jtx.RequireTxSuccess(t, env.SubmitSignedBinary(signerlist.NewSignerListSet(owner.Address, 0)))
						env.Close()
						require.False(t, env.LedgerEntryExists(keylet.SignerList(owner.ID)))
					}
				})
			}
		}
	}
}

func checkSignerMemberCandidate(t *testing.T, env *jtx.TestEnv, owner *jtx.Account, pending openledger.PendingTx, want ter.Result) {
	t.Helper()
	parent := env.LastClosedLedger()
	cfg := openledger.BuildConfig{
		CloseTime: parent.CloseTime().Add(10 * time.Second),
		Apply: openledger.ApplyConfig{
			BaseFee: env.BaseFee(), ReserveBase: env.ReserveBase(), ReserveIncrement: env.ReserveIncrement(), Rules: env.Rules(),
		},
	}
	eng := engine.NewEngineForLedger(env.Ledger(), tx.EngineConfig{Rules: env.Rules(), BaseFee: env.BaseFee()})
	preflight := eng.Preflight(pending.Parsed)
	built, err := openledger.BuildClosedLedger(parent, []openledger.PendingTx{pending}, cfg)
	require.NoError(t, err)
	require.Equal(t, want.String(), preflight.String())
	child := built.Ledger
	leaf, found, err := child.GetTransaction(pending.Hash)
	require.NoError(t, err)
	if want != ter.TesSUCCESS {
		require.False(t, found)
		require.Empty(t, leaf)
		require.Zero(t, child.TxCount())
		empty, err := openledger.BuildClosedLedger(parent, nil, cfg)
		require.NoError(t, err)
		require.Equal(t, empty.Ledger.Header(), child.Header())
		for _, key := range []keylet.Keylet{keylet.Account(owner.ID), keylet.SignerList(owner.ID), keylet.OwnerDir(owner.ID)} {
			before, err := parent.Read(key)
			require.NoError(t, err)
			after, err := child.Read(key)
			require.NoError(t, err)
			require.Equal(t, before, after)
		}
		return
	}
	require.True(t, found)
	require.Equal(t, parent.Header().Drops-env.BaseFee(), child.Header().Drops)
	raw, err := child.Read(keylet.SignerList(owner.ID))
	require.NoError(t, err)
	list, err := state.ParseSignerList(raw)
	require.NoError(t, err)
	require.Equal(t, uint32(2), list.SignerQuorum)
	require.Len(t, list.SignerEntries, 2)
}
