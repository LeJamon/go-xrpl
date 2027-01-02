package txq_test

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/rpcenv"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/ticket"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type clearIndexEnv struct {
	*jtx.TestEnv
	queue                *txq.TxQ
	alice, bob, dan, eve *jtx.Account
	firstTicket          uint32
}

func newClearIndexEnv(t *testing.T, buffer uint32, cosign bool) *clearIndexEnv {
	t.Helper()
	cfg := txq.DefaultConfig()
	cfg.MinimumLastLedgerBuffer = buffer
	cfg.MinimumTxnInLedger, cfg.MinimumTxnInLedgerStandalone = 1, 1
	cfg.TargetTxnInLedger, cfg.MaximumTxnInLedger = 1, 1

	g := genesis.DefaultConfig()
	g.Fees.ReserveBase, g.Fees.ReserveIncrement = 200_000_000, 50_000_000
	g.Amendments = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Build().EnabledIDs()
	if cosign {
		g.Amendments = append(g.Amendments, amendment.FeatureCosign)
	}
	e := &clearIndexEnv{
		TestEnv: jtx.NewTestEnvWithConfig(t, g), queue: mustNew(t, cfg),
		alice: jtx.NewAccount("alice"), bob: jtx.NewAccount("bob"),
		dan: jtx.NewAccount("dan"), eve: jtx.NewAccount("eve"),
	}
	if cosign {
		e.EnableFeature("Cosign")
	}
	e.SetVerifySignatures(true)
	e.EnableOpenLedgerReplay()
	for _, a := range []*jtx.Account{e.alice, e.bob, e.dan} {
		e.FundAmountNoRipple(a, 10_000_000_000)
	}
	e.Close()
	e.firstTicket = e.Seq(e.alice) + 1
	for _, a := range []*jtx.Account{e.alice, e.bob} {
		require.Equal(t, "tesSUCCESS", e.SubmitSignedBinary(ticket.NewTicketCreate(a.Address, 6)).Code)
	}
	e.Close()
	require.Equal(t, uint32(4), e.LedgerSeq())
	require.Equal(t, uint32(9), e.Seq(e.alice))
	for range 2 {
		e.submit(t, e.dan, account.NewAccountSet(e.dan.Address), e.Seq(e.dan), 10, ter.TesSUCCESS)
	}
	return e
}

func (e *clearIndexEnv) adapter() *openledger.TxqAdapter {
	return openledger.NewTxqAdapter(e.Ledger(), openledger.ApplyConfig{
		BaseFee: e.BaseFee(), ReserveBase: e.ReserveBase(), ReserveIncrement: e.ReserveIncrement(),
		LedgerSequence: e.LedgerSeq(), Rules: e.Rules(), FeeTrack: e.FeeTrack(),
		ParentCloseTime: protocol.ToRippleTime(e.LastClosedLedger().CloseTime()),
	})
}

func (e *clearIndexEnv) submit(t *testing.T, signer *jtx.Account, txn tx.Transaction, seq uint32, fee int, want ter.Result) {
	t.Helper()
	txn.GetCommon().SetSequence(seq)
	txn.GetCommon().Fee = fmt.Sprint(fee)
	e.SignWith(txn, signer)
	raw, err := tx.SerializeTransaction(txn)
	require.NoError(t, err)
	p, err := openledger.ParsePendingTx(raw)
	require.NoError(t, err)
	result := e.queue.Apply(e.adapter(), p.Parsed, p.Hash, p.Account)
	require.Equal(t, txq.ApplyResult{
		Result: want, Applied: want.IsSuccess() || want.IsTec(), Queued: want == ter.TerQUEUED,
	}, result)
}

func (e *clearIndexEnv) pair(t *testing.T, txn tx.Transaction, first bool, bid int, want ter.Result) {
	t.Helper()
	queued, incoming := txn, tx.Transaction(account.NewAccountSet(e.alice.Address))
	if !first {
		queued, incoming = incoming, queued
	}
	e.submit(t, e.alice, queued, 9, 10, ter.TerQUEUED)
	e.submit(t, e.alice, incoming, 10, bid, want)
}

func TestQueueClearLedgerIndexPayment(t *testing.T) {
	funding := func(e *clearIndexEnv) *payment.Payment {
		return payment.NewPayment(e.alice.Address, e.eve.Address, tx.NewXRPAmount(250_000_000))
	}
	t.Run("direct", func(t *testing.T) {
		e := newClearIndexEnv(t, 2, false)
		pay := funding(e)
		pay.SetLastLedgerSequence(4)
		e.submit(t, e.alice, pay, 9, 64_990, ter.TesSUCCESS)
		require.Equal(t, uint32(4), e.Seq(e.eve))
	})
	t.Run("below", func(t *testing.T) {
		e := newClearIndexEnv(t, 2, false)
		before := e.Balance(e.alice)
		e.pair(t, funding(e), true, 64_989, ter.TerQUEUED)
		require.False(t, e.Exists(e.eve))
		require.Equal(t, before, e.Balance(e.alice))
		queued := e.queue.AccountTxs(e.alice.ID)
		require.Len(t, queued, 2)
		require.False(t, queued[0].HasLastResult)
	})
	for _, tc := range []struct {
		name  string
		first bool
		bid   int
	}{
		{"queued", true, 64_990},
		{"incoming", false, 65_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClearIndexEnv(t, 2, false)
			before := e.Balance(e.alice)
			e.pair(t, funding(e), tc.first, tc.bid, ter.TesSUCCESS)
			require.Equal(t, uint32(4), e.LedgerSeq())
			require.EqualValues(t, 4, e.TxInLedger())
			require.Empty(t, e.queue.AllTxs())
			require.Equal(t, uint32(11), e.Seq(e.alice))
			require.Equal(t, before-250_000_000-10-uint64(tc.bid), e.Balance(e.alice))
			require.Equal(t, uint32(5), e.Seq(e.eve))
			result, rpcErr := rpcenv.Wrap(t, e.TestEnv).RPC("account_info", map[string]any{
				"account": e.eve.Address, "ledger_index": "current",
			})
			require.Nil(t, rpcErr)
			reply := result.(map[string]any)
			require.EqualValues(t, 4, reply["ledger_current_index"])
			data := reply["account_data"].(map[string]any)
			require.EqualValues(t, 5, data["Sequence"])
			require.Equal(t, "250000000", data["Balance"])

			if tc.first {
				e.Close()
				require.Equal(t, uint32(4), e.LastClosedLedger().Sequence())
				require.Equal(t, uint32(4), e.LastClosedLedger().TxCount())
				require.Equal(t, uint32(4), e.Seq(e.eve))
				return
			}
			for seq, want := range []ter.Result{ter.TefPAST_SEQ, ter.TesSUCCESS} {
				spend := payment.NewPayment(e.eve.Address, e.dan.Address, tx.NewXRPAmount(135))
				e.submit(t, e.eve, spend, uint32(seq+4), 80_000, want)
			}
			require.EqualValues(t, 250_000_000-80_135, e.Balance(e.eve))
		})
	}
}

func TestQueueClearLedgerIndexDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    bool
		deadline uint32
		buffer   uint32
	}{
		{"queued", true, 4, 0},
		{"incoming", false, 4, 0},
		{"inclusive", true, 5, 0},
		{"after_two_closes", true, 6, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClearIndexEnv(t, tc.buffer, false)
			before := e.Balance(e.alice)
			first, incoming := account.NewAccountSet(e.alice.Address), account.NewAccountSet(e.alice.Address)
			if tc.first {
				first.SetLastLedgerSequence(tc.deadline)
			} else {
				incoming.SetLastLedgerSequence(tc.deadline)
			}
			e.submit(t, e.alice, first, 9, 10, ter.TerQUEUED)
			if tc.buffer == 2 {
				for i := range 4 {
					e.submit(t, e.bob, account.NewAccountSet(e.bob.Address), uint32(9+i), 1500-i, ter.TerQUEUED)
				}
				for range 2 {
					e.Close()
					closed := e.LastClosedLedger()
					levels, err := txq.CollectFeeLevels(closed, tx.EngineConfig{
						BaseFee: e.BaseFee(), LedgerSequence: closed.Sequence(), Rules: e.Rules(),
					}, nil)
					require.NoError(t, err)
					e.queue.ProcessClosedLedger(&mockClosedLedgerContext{ledgerSeq: closed.Sequence(), feeLevels: levels}, false)
					e.queue.Accept(e.adapter())
				}
				require.Equal(t, uint32(6), e.LedgerSeq())
			}
			if tc.deadline > e.LedgerSeq() {
				e.submit(t, e.alice, incoming, 10, 64_990, ter.TesSUCCESS)
				require.Empty(t, e.queue.AllTxs())
				return
			}
			e.submit(t, e.alice, incoming, 10, 64_990, ter.TerQUEUED)
			require.Equal(t, tc.deadline, e.LedgerSeq())
			require.EqualValues(t, 2, e.TxInLedger())
			require.Equal(t, before, e.Balance(e.alice))
			require.Equal(t, uint32(9), e.Seq(e.alice))
			queued := e.queue.AccountTxs(e.alice.ID)
			require.Len(t, queued, 2)
			require.Equal(t, txq.NewSeqProxySequence(9), queued[0].SeqProxy)
			require.Equal(t, txq.NewSeqProxySequence(10), queued[1].SeqProxy)
			require.Equal(t, txq.RetriesAllowed-1, queued[0].RetriesRemaining)
			require.True(t, queued[0].HasLastResult)
			want := ter.TesSUCCESS
			if tc.first {
				want = ter.TefMAX_LEDGER
			}
			require.Equal(t, want, queued[0].LastResult)
			require.False(t, queued[1].HasLastResult)
			require.Equal(t, txq.RetriesAllowed, queued[1].RetriesRemaining)
		})
	}
}

func TestQueueClearLedgerIndexProposal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    bool
		deadline uint32
		want     ter.Result
	}{
		{"queued", true, 5, ter.TesSUCCESS},
		{"incoming", false, 5, ter.TecEXPIRED},
		{"future", false, 6, ter.TesSUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClearIndexEnv(t, 2, true)
			balance := e.Balance(e.alice)
			dir := keylet.OwnerDir(e.alice.ID)
			before, err := e.LedgerEntry(dir)
			require.NoError(t, err)
			inner := map[string]any{
				"TransactionType": "AccountSet", "Account": e.alice.Address, "Fee": "10", "SigningPubKey": "",
				"Sequence": uint32(0), "TicketSequence": e.firstTicket, "LastLedgerSequence": tc.deadline,
			}
			expiry := protocol.ToRippleTime(e.LastClosedLedger().CloseTime()) + 1000
			e.pair(t, proposal.NewTransactionProposalCreate(e.alice.Address, inner, expiry), tc.first, 64_990, tc.want)
			require.Equal(t, balance-65_000, e.Balance(e.alice))
			require.Equal(t, uint32(11), e.Seq(e.alice))
			require.Empty(t, e.queue.AllTxs())
			require.EqualValues(t, 4, e.TxInLedger())
			after, err := e.LedgerEntry(dir)
			require.NoError(t, err)
			exists := e.LedgerEntryExists(keylet.TransactionProposal(e.alice.ID, e.firstTicket))
			if tc.deadline == 5 {
				require.False(t, exists)
				require.EqualValues(t, 6, e.OwnerCount(e.alice))
				require.Equal(t, before, after)
			} else {
				require.True(t, exists)
				require.EqualValues(t, 11, e.OwnerCount(e.alice))
				require.NotEqual(t, before, after)
			}
		})
	}
}
