package openledger_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrustSetQueuePreclaim(t *testing.T) {
	g := genesis.DefaultConfig()
	g.Amendments = amendment.AllSupportedRules().EnabledIDs()
	env := jtx.NewTestEnvWithConfig(t, g)
	env.SetVerifySignatures(true)
	source := jtx.NewAccount("trust-qa")
	authSource := jtx.NewAccount("trust-auth")
	peer := jtx.NewAccount("queue-peer-b")
	missing := jtx.NewAccount("queue-peer-absent")
	for _, a := range []*jtx.Account{source, authSource, peer} {
		env.FundAmountNoRipple(a, 2_000_000_000)
	}
	env.Close()
	set := account.NewAccountSet(authSource.Address)
	set.SetFlag = new(uint32(account.AccountSetFlagRequireAuth))
	set.Fee = "10"
	require.Equal(t, "tesSUCCESS", env.SubmitSignedBinary(set).Code)
	parent := closedParent(t, env)
	owner, err := openledger.New(parent, openledger.Config{Rules: env.Rules()})
	require.NoError(t, err)
	cfg := openledger.ApplyConfig{
		Rules:            env.Rules(),
		BaseFee:          env.BaseFee(),
		ReserveBase:      env.ReserveBase(),
		ReserveIncrement: env.ReserveIncrement(),
		LedgerSequence:   env.Ledger().Sequence(),
	}
	sign := func(t *testing.T, txn tx.Transaction, signer *jtx.Account, seq uint32, fee string) openledger.PendingTx {
		t.Helper()
		txn.GetCommon().SetSequence(seq)
		txn.GetCommon().Fee = fee
		pending, err := openledger.ParsePendingTx(buildSignedBlobOL(t, env, txn, signer))
		require.NoError(t, err)
		return pending
	}
	loaded, err := env.Ledger().MutableSnapshot()
	require.NoError(t, err)
	fill := openledger.NewTxqAdapter(loaded, cfg)
	for i := range uint32(33) {
		p := sign(t, account.NewAccountSet(peer.Address), peer, env.Seq(peer)+i, "10")
		result, applied := fill.ApplyTransaction(p.Parsed)
		require.Equal(t, ter.TesSUCCESS, result)
		require.True(t, applied)
	}
	require.EqualValues(t, 33, fill.GetTxInLedger())
	const auth = trustset.TrustSetFlagSetfAuth
	const deep = trustset.TrustSetFlagSetDeepFreeze
	for _, tc := range []struct {
		name           string
		sender, issuer *jtx.Account
		flags          uint32
		result         ter.Result
	}{
		{"peer", source, peer, 0, ter.TesSUCCESS},
		{"peer auth", source, peer, auth, ter.TefNO_AUTH_REQUIRED},
		{"self", source, source, 0, ter.TemDST_IS_SRC},
		{"self auth", source, source, auth, ter.TefNO_AUTH_REQUIRED},
		{"self auth deep", source, source, auth | deep, ter.TefNO_AUTH_REQUIRED},
		{"missing auth", source, missing, auth, ter.TefNO_AUTH_REQUIRED},
		{"invalid flags", source, source, auth | 1, ter.TemINVALID_FLAG},
		{"required peer auth", authSource, peer, auth, ter.TesSUCCESS},
		{"required self", authSource, authSource, 0, ter.TemDST_IS_SRC},
		{"required self auth", authSource, authSource, auth, ter.TemDST_IS_SRC},
		{"required self auth deep", authSource, authSource, auth | deep, ter.TemDST_IS_SRC},
		{"required peer auth deep", authSource, peer, auth | deep, ter.TecNO_PERMISSION},
		{"required missing auth deep", authSource, missing, auth | deep, ter.TecNO_DST},
	} {
		for _, mode := range []struct {
			name           string
			base           *ledger.Ledger
			fee            string
			flags          tx.ApplyFlags
			belowThreshold bool
		}{
			{"congested", loaded, "10", 0, true},
			{"retry", loaded, "10", tx.TapRETRY, true},
			{"high fee", loaded, "12000", 0, false},
			{"low load", env.Ledger(), "10", 0, false},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				txn := trustset.NewTrustSet(tc.sender.Address, tx.NewIssuedAmount(100, 0, "USD", tc.issuer.Address))
				if tc.flags != 0 {
					txn.SetFlags(tc.flags)
				}
				seq := env.Seq(tc.sender)
				p := sign(t, txn, tc.sender, seq, mode.fee)
				opts := cfg
				opts.ApplyFlags = mode.flags
				view, err := owner.ForkCurrent(mode.base)
				require.NoError(t, err)
				before, err := mode.base.StateMapHash()
				require.NoError(t, err)
				adapter := openledger.NewTxqAdapter(view.Current(), opts)
				if tc.result == ter.TemINVALID_FLAG {
					require.Equal(t, tc.result, adapter.PreflightTransaction(p.Parsed))
				} else {
					require.Equal(t, ter.TesSUCCESS, adapter.PreflightTransaction(p.Parsed))
					assert.Equal(t, tc.result, adapter.PreclaimTransaction(p.Parsed, p.Account, env.Balance(tc.sender), seq))
				}
				q, err := txq.New(txq.DefaultConfig())
				require.NoError(t, err)
				claim := tc.result.IsSuccess() || tc.result.IsTec() && mode.flags == 0
				want := tc.result
				if mode.belowThreshold && claim {
					want = ter.TerQUEUED
				}
				out := view.SubmitDetailed(p, opts, q)
				assert.Equal(t, want, out.Result)
				assert.Equal(t, want == ter.TerQUEUED, out.Queued)
				require.Equal(t, claim && !mode.belowThreshold, out.Applied)
				if out.Queued {
					require.Len(t, q.AllTxs(), 1)
					require.Equal(t, p.Hash, q.AllTxs()[0].TxID)
				} else {
					require.Zero(t, q.Size())
				}
				if out.Applied {
					return
				}
				require.False(t, out.Changed)
				require.Zero(t, out.Fee)
				require.Empty(t, out.Metadata)
				if mode.belowThreshold && mode.flags == 0 {
					next := sign(t, account.NewAccountSet(tc.sender.Address), tc.sender, seq, "10")
					follow := view.SubmitDetailed(next, opts, q)
					expected := next
					if claim {
						expected = p
						assert.Equal(t, ter.TelCAN_NOT_QUEUE_FEE, follow.Result)
					} else {
						assert.Equal(t, ter.TerQUEUED, follow.Result)
					}
					require.Len(t, q.AllTxs(), 1)
					require.Equal(t, expected.Hash, q.AllTxs()[0].TxID)
					retained, ok := q.GetTxBlob(expected.Hash)
					require.True(t, ok)
					require.Equal(t, expected.Blob, retained)
				}
				after, err := view.Current().StateMapHash()
				require.NoError(t, err)
				require.Equal(t, before, after)
				require.Equal(t, mode.base.TxCount(), view.Current().TxCount())
			})
		}
	}
}
