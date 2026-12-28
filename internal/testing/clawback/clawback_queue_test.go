package clawback_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	mptbuilder "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/clawback"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClawbackHolderAdmission(t *testing.T) {
	t.Run("allowed", func(t *testing.T) { testClawbackAdmission(t, true) })
	t.Run("denied", func(t *testing.T) { testClawbackAdmission(t, false) })
}

func testClawbackAdmission(t *testing.T, allow bool) {
	t.Helper()
	const closeTime = 835360800
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	issuer, filler := jtx.NewAccount("claw-qa"), jtx.NewAccount("claw-qb")
	env.FundAmountNoRipple(issuer, 2_000_000_000)
	env.FundAmountNoRipple(filler, 3_000_000_000)
	env.CloseToParentCloseTime(closeTime - 120)
	submit := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
	}
	flags := uint32(mptbuilder.TfMPTCanTransfer)
	if allow {
		submit(accountset.AccountSet(issuer).AllowClawback().Build())
		flags |= mptbuilder.TfMPTCanClawback
	}
	id := mptbuilder.MakeMPTIDHexFromAddr(env.Seq(issuer), issuer.Address)
	create := mpt.NewMPTokenIssuanceCreate(issuer.Address)
	create.SetFlags(flags)
	submit(create)
	amount := func(n int64) tx.Amount { return state.NewMPTAmountWithIssuanceID(n, issuer.Address, id) }
	absent, funded := jtx.NewAccount("claw-holder-unfunded"), jtx.NewAccount("claw-holder-funded")
	zero, positive := jtx.NewAccount("claw-holder-zero"), jtx.NewAccount("claw-holder-positive")
	env.FundAmountNoRipple(funded, 2_000_000_000)
	for _, h := range []*jtx.Account{zero, positive} {
		env.FundAmountNoRipple(h, 2_000_000_000)
		submit(trustset.TrustSet(h, issuer.IOU("USD", 100)).Build())
		submit(mpt.NewMPTokenAuthorize(h.Address, id))
	}
	submit(payment.PayIssued(issuer, positive, issuer.IOU("USD", 15)).Build())
	submit(payment.PayIssued(issuer, positive, amount(15)).Build())
	env.CloseToParentCloseTime(closeTime)

	open, err := openledger.New(env.LastClosedLedger(), openledger.Config{Rules: env.Rules()})
	require.NoError(t, err)
	for range 33 {
		env.Noop(filler)
	}
	cfg := openledger.ApplyConfig{
		BaseFee: env.BaseFee(), ReserveBase: env.ReserveBase(), ReserveIncrement: env.ReserveIncrement(),
		LedgerSequence: env.LedgerSeq(), Rules: env.Rules(), FeeTrack: env.FeeTrack(), ParentCloseTime: closeTime,
	}
	sign := func(tr tx.Transaction, fee string) openledger.PendingTx {
		t.Helper()
		tr.GetCommon().SetSequence(env.Seq(issuer))
		tr.GetCommon().Fee = fee
		env.SignWith(tr, issuer)
		blob, err := tx.SerializeTransaction(tr)
		require.NoError(t, err)
		p, err := openledger.ParsePendingTx(blob)
		require.NoError(t, err)
		return p
	}
	equal := sign(account.NewAccountSet(issuer.Address), "10")
	higher := sign(account.NewAccountSet(issuer.Address), "13")
	run := func(name string, tr tx.Transaction, want ter.Result) {
		t.Helper()
		candidate := sign(tr, "10")
		t.Run(name+"/ordinary", func(t *testing.T) {
			checkClawbackAdmission(t, open, env.Ledger(), cfg, candidate, equal, higher, want)
		})
		t.Run(name+"/retry", func(t *testing.T) {
			retry := cfg
			retry.ApplyFlags = tx.TapRETRY
			checkClawbackAdmission(t, open, env.Ledger(), retry, candidate, equal, higher, want)
		})
	}
	for _, tc := range []struct {
		name     string
		holder   *jtx.Account
		iou, mpt ter.Result
	}{
		{"absent", absent, ter.TerNO_ACCOUNT, ter.TerNO_ACCOUNT},
		{"no holding", funded, ter.TecNO_LINE, ter.TecOBJECT_NOT_FOUND},
		{"zero", zero, ter.TecINSUFFICIENT_FUNDS, ter.TecINSUFFICIENT_FUNDS},
		{"positive", positive, ter.TesSUCCESS, ter.TesSUCCESS},
	} {
		if !allow && tc.holder != absent {
			tc.iou, tc.mpt = ter.TecNO_PERMISSION, ter.TecNO_PERMISSION
		}
		run("IOU/"+tc.name, clawback.NewClawback(issuer.Address, tc.holder.IOU("USD", 5)), tc.iou)
		run("MPT/"+tc.name, clawback.NewMPTokenClawback(issuer.Address, tc.holder.Address, amount(5)), tc.mpt)
	}
	missingID := mptbuilder.MakeMPTIDHexFromAddr(env.Seq(issuer), issuer.Address)
	missing := state.NewMPTAmountWithIssuanceID(5, issuer.Address, missingID)
	run("MPT/absent holder and issuance", clawback.NewMPTokenClawback(issuer.Address, absent.Address, missing), ter.TerNO_ACCOUNT)
	run("MPT/absent issuance", clawback.NewMPTokenClawback(issuer.Address, funded.Address, missing), ter.TecOBJECT_NOT_FOUND)
}

func checkClawbackAdmission(t *testing.T, open *openledger.OpenLedger, full *ledger.Ledger,
	cfg openledger.ApplyConfig, candidate, equal, higher openledger.PendingTx, want ter.Result,
) {
	t.Helper()
	view := openledger.NewTxqAdapter(full, cfg)
	balance, err := view.GetAccountBalance(candidate.Account)
	require.NoError(t, err)
	require.Equal(t, ter.TesSUCCESS, view.PreflightTransactionWithFlags(candidate.Parsed, cfg.ApplyFlags))
	preclaim := view.PreclaimTransactionWithFlags(candidate.Parsed, candidate.Account, balance, candidate.Sequence, cfg.ApplyFlags)
	assert.Equal(t, want.String(), preclaim.String(), "preclaim")

	claims := want == ter.TesSUCCESS || (want.IsTec() && cfg.ApplyFlags == tx.TapNONE)
	direct, err := open.ForkCurrent(open.Current())
	require.NoError(t, err)
	q, err := txq.New(txq.DefaultConfig())
	require.NoError(t, err)
	result := direct.SubmitDetailed(candidate, cfg, q)
	require.Equal(t, want, result.Result)
	require.Equal(t, claims, result.Applied)
	require.Equal(t, claims, result.Changed)
	require.Empty(t, q.AllTxs())
	if claims {
		require.Equal(t, uint64(10), result.Fee)
		require.NotNil(t, result.Metadata)
		require.Equal(t, want, result.Metadata.TransactionResult)
		issuer, err := tx.ReadAccountRoot(direct.Current(), candidate.Account)
		require.NoError(t, err)
		require.NotNil(t, issuer)
		require.Equal(t, balance-10, issuer.Balance)
		require.Equal(t, candidate.Sequence+1, issuer.Sequence)
	} else {
		require.Zero(t, result.Fee)
		require.Nil(t, result.Metadata)
		require.Same(t, open.Current(), direct.Current())
	}

	pressured, err := open.ForkCurrent(full)
	require.NoError(t, err)
	require.Equal(t, uint32(33), view.GetTxInLedger())
	require.Equal(t, txq.FeeLevel(136125), q.RequiredFeeLevel(view.GetTxInLedger()))
	stateRoot, err := full.StateMapHash()
	require.NoError(t, err)
	txRoot, err := full.TxMapHash()
	require.NoError(t, err)
	check := func(p openledger.PendingTx, code ter.Result, retained *openledger.PendingTx) {
		t.Helper()
		out := pressured.SubmitDetailed(p, cfg, q)
		assert.Equal(t, code.String(), out.Result.String(), "queue admission")
		assert.Equal(t, code == ter.TerQUEUED, out.Queued)
		require.False(t, out.Changed)
		require.False(t, out.Applied)
		require.Zero(t, out.Fee)
		require.Nil(t, out.Metadata)
		stateAfter, err := pressured.Current().StateMapHash()
		require.NoError(t, err)
		require.Equal(t, stateRoot, stateAfter)
		txsAfter, err := pressured.Current().TxMapHash()
		require.NoError(t, err)
		require.Equal(t, txRoot, txsAfter)
		if retained == nil {
			assert.Empty(t, q.AllTxs())
			_, found := q.GetTxBlob(p.Hash)
			assert.False(t, found)
			return
		}
		require.Len(t, q.AllTxs(), 1)
		assert.Equal(t, retained.Hash, q.AllTxs()[0].TxID)
		blob, found := q.GetTxBlob(retained.Hash)
		require.True(t, found)
		require.Equal(t, retained.Blob, blob)
	}
	if claims {
		check(candidate, ter.TerQUEUED, &candidate)
		check(equal, ter.TelCAN_NOT_QUEUE_FEE, &candidate)
	} else {
		check(candidate, want, nil)
		check(equal, ter.TerQUEUED, &equal)
	}
	check(higher, ter.TerQUEUED, &higher)
}
