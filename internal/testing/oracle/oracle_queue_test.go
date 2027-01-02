package oracle_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	oracletest "github.com/LeJamon/go-xrpl/internal/testing/oracle"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/LeJamon/go-xrpl/protocol"
)

type oracleQueueLoad struct {
	name         string
	fill, target uint32
	fee          uint64
	escalated    bool
}

func TestOracleSetQueueAdmission(t *testing.T) {
	const closeTime = uint32(835360800)
	const now = uint32(protocol.RippleEpochUnix) + closeTime
	for _, mode := range []string{"create", "update", "low reserve"} {
		t.Run(mode, func(t *testing.T) {
			cfg := genesis.DefaultConfig()
			cfg.Fees.ReserveBase, cfg.Fees.ReserveIncrement = 200_000_000, 50_000_000
			cfg.Amendments = amendment.AllSupportedRules().EnabledIDs()
			slices.SortFunc(cfg.Amendments, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
			env := jtx.NewTestEnvWithConfig(t, cfg)
			env.SetVerifySignatures(true)
			owner, filler := jtx.NewAccount("feed-issuer-replay-a"), jtx.NewAccount("feed-filler-replay-b")
			funds := uint64(2_000_000_000)
			if mode == "low reserve" {
				funds = env.ReserveBase() + env.ReserveIncrement() - 1
			}
			env.FundAmountNoRipple(owner, funds)
			env.FundAmountNoRipple(filler, 3_000_000_000)
			env.CloseToParentCloseTime(closeTime - 120)
			doc := func(stamp uint32) *oracletest.OracleSetBuilder {
				return oracletest.OracleSet(owner, 7, stamp).Provider("41").AssetClass("42")
			}
			if mode == "update" {
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(doc(now-120).AddPrice("XRP", "USD", 740, 1).Build()))
			}
			env.CloseToParentCloseTime(closeTime)
			apply := openledger.ApplyConfig{
				BaseFee: env.BaseFee(), ReserveBase: env.ReserveBase(), ReserveIncrement: env.ReserveIncrement(),
				LedgerSequence: env.Ledger().Sequence(), ParentCloseTime: closeTime, Rules: env.Rules(), FeeTrack: env.FeeTrack(),
			}
			view, err := openledger.New(env.LastClosedLedger(), openledger.Config{Rules: env.Rules()})
			require.NoError(t, err)
			base, err := env.Ledger().MutableSnapshot()
			require.NoError(t, err)
			adapter := openledger.NewTxqAdapter(base, apply)
			seq := env.Seq(owner)
			follow := oracleQueuePending(t, env, owner, account.NewAccountSet(owner.Address), seq, 10)
			price := func() *oracletest.OracleSetBuilder { return doc(now).AddPrice("XRP", "USD", 740, 20) }
			if mode == "create" {
				valid := oracleQueuePending(t, env, owner, price().Build(), seq, 10)
				reserve := env.ReserveBase() + env.ReserveIncrement()
				assert.Equal(t, ter.TecINSUFFICIENT_RESERVE, adapter.PreclaimTransaction(valid.Parsed, owner.ID, reserve-1, seq))
				assert.Equal(t, ter.TesSUCCESS, adapter.PreclaimTransaction(valid.Parsed, owner.ID, reserve, seq))
			}
			for _, load := range []oracleQueueLoad{
				{"unloaded", 0, 2, 10, false},
				{"small queue", 3, 2, 10, true},
				{"default queue", 33, 32, 10, true},
				{"direct fee", 33, 32, 12_000, false},
			} {
				for i := adapter.GetTxInLedger(); i < load.fill; i++ {
					pending := oracleQueuePending(t, env, filler, account.NewAccountSet(filler.Address), env.Seq(filler)+i, 10)
					code, applied := adapter.ApplyTransaction(pending.Parsed)
					require.Equal(t, ter.TesSUCCESS, code)
					require.True(t, applied)
				}
				require.Equal(t, load.fill, adapter.GetTxInLedger())
				for _, tc := range []struct {
					name           string
					txn            tx.Transaction
					create, update ter.Result
				}{
					{"scale 21", doc(now).AddPrice("XRP", "USD", 740, 21).Build(), ter.TemMALFORMED, ter.TemMALFORMED},
					{"same asset", doc(now).AddPrice("XRP", "XRP", 740, 20).Build(), ter.TemMALFORMED, ter.TemMALFORMED},
					{"duplicate", price().AddPrice("XRP", "USD", 1, 1).Build(), ter.TemMALFORMED, ter.TemMALFORMED},
					{"delete only", doc(now).AddDelete("XRP", "USD").Build(), ter.TemMALFORMED, ter.TecARRAY_EMPTY},
					{"unpriced pair", price().AddDelete("EUR", "JPY").Build(), ter.TemMALFORMED, ter.TecTOKEN_PAIR_NOT_FOUND},
					{"no provider", oracletest.OracleSet(owner, 7, now).AssetClass("42").AddPrice("XRP", "USD", 740, 20).Build(), ter.TemMALFORMED, ter.TesSUCCESS},
					{"no asset class", oracletest.OracleSet(owner, 7, now).Provider("41").AddPrice("XRP", "USD", 740, 20).Build(), ter.TemMALFORMED, ter.TesSUCCESS},
					{"other provider", price().Provider("43").Build(), ter.TesSUCCESS, ter.TemMALFORMED},
					{"other asset class", price().AssetClass("44").Build(), ter.TesSUCCESS, ter.TemMALFORMED},
					{"scale 20", price().Build(), ter.TesSUCCESS, ter.TesSUCCESS},
					{"stale and bad scale", doc(now-301).AddPrice("XRP", "USD", 740, 21).Build(), ter.TecINVALID_UPDATE_TIME, ter.TecINVALID_UPDATE_TIME},
					{"repeated time", doc(now-120).AddPrice("XRP", "USD", 740, 20).Build(), ter.TesSUCCESS, ter.TecINVALID_UPDATE_TIME},
					{"absent delete", oracletest.OracleDelete(owner, 99).Build(), ter.TecNO_ENTRY, ter.TecNO_ENTRY},
				} {
					t.Run(load.name+"/"+tc.name, func(t *testing.T) {
						want := tc.create
						if mode == "update" {
							want = tc.update
						} else if mode == "low reserve" && want == ter.TesSUCCESS {
							want = ter.TecINSUFFICIENT_RESERVE
						}
						pending := oracleQueuePending(t, env, owner, tc.txn, seq, load.fee)
						require.Equal(t, ter.TesSUCCESS, adapter.PreflightTransactionWithFlags(pending.Parsed, tx.TapNONE))
						preclaim := adapter.PreclaimTransaction(pending.Parsed, owner.ID, env.Balance(owner), seq)
						assert.Equal(t, want.String(), preclaim.String())
						fork, err := view.ForkCurrent(base)
						require.NoError(t, err)
						requireOracleQueueOutcome(t, fork, apply, load, pending, follow, want)
					})
				}
			}
		})
	}
}

func requireOracleQueueOutcome(t *testing.T, fork *openledger.OpenLedger, apply openledger.ApplyConfig,
	load oracleQueueLoad, pending, follow openledger.PendingTx, want ter.Result) {
	t.Helper()
	conf := txq.DefaultConfig()
	conf.MinimumTxnInLedger = load.target
	queue, err := txq.New(conf)
	require.NoError(t, err)
	before, err := fork.Current().StateMapHash()
	require.NoError(t, err)
	beforeTx, err := fork.Current().TxMapHash()
	require.NoError(t, err)
	out := fork.SubmitDetailed(pending, apply, queue)
	if !load.escalated && !want.IsTem() {
		require.Equal(t, want, out.Result)
		require.True(t, out.Applied)
		require.Equal(t, load.fee, out.Fee)
		require.Empty(t, queue.AllTxs())
		return
	}
	unchanged := func(result openledger.SubmitOutcome) {
		t.Helper()
		require.False(t, result.Applied)
		require.False(t, result.Changed)
		require.Zero(t, result.Fee)
		require.Nil(t, result.Metadata)
		after, err := fork.Current().StateMapHash()
		require.NoError(t, err)
		require.Equal(t, before, after)
		afterTx, err := fork.Current().TxMapHash()
		require.NoError(t, err)
		require.Equal(t, beforeTx, afterTx)
	}
	unchanged(out)
	next, retained := ter.TerQUEUED, follow
	if want.IsTem() {
		assert.Equal(t, want.String(), out.Result.String())
		assert.False(t, out.Queued)
		assert.Empty(t, queue.AllTxs())
	} else {
		require.Equal(t, ter.TerQUEUED, out.Result)
		require.True(t, out.Queued)
		require.Len(t, queue.AllTxs(), 1)
		require.Equal(t, pending.Hash, queue.AllTxs()[0].TxID)
		next, retained = ter.TelCAN_NOT_QUEUE_FEE, pending
	}
	if load.escalated {
		replacement := fork.SubmitDetailed(follow, apply, queue)
		unchanged(replacement)
		assert.Equal(t, next.String(), replacement.Result.String())
		assert.Equal(t, next == ter.TerQUEUED, replacement.Queued)
		require.Len(t, queue.AllTxs(), 1)
		require.Equal(t, protocol.Hash256Hex(retained.Hash), protocol.Hash256Hex(queue.AllTxs()[0].TxID))
		blob, ok := queue.GetTxBlob(retained.Hash)
		require.True(t, ok)
		require.Equal(t, retained.Blob, blob)
	}
}

func oracleQueuePending(t *testing.T, env *jtx.TestEnv, signer *jtx.Account, txn tx.Transaction, seq uint32, fee uint64) openledger.PendingTx {
	t.Helper()
	txn.GetCommon().SetSequence(seq)
	txn.GetCommon().Fee = fmt.Sprint(fee)
	env.SignWith(txn, signer)
	blob, err := tx.SerializeTransaction(txn)
	require.NoError(t, err)
	pending, err := openledger.ParsePendingTx(blob)
	require.NoError(t, err)
	return pending
}
