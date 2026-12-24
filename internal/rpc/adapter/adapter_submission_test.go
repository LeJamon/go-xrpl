package adapter

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/require"
)

func TestAdaptSubmitResultCopiesLedgerState(t *testing.T) {
	source := &query.SubmitResult{
		Result: ter.TesSUCCESS,
		CurrentLedgerState: &query.SubmitLedgerState{
			ValidatedLedgerIndex:     17,
			OpenLedgerCost:           123,
			AccountSequenceNext:      9,
			AccountSequenceAvailable: 11,
		},
	}
	adapted := adaptSubmitResult(source, true)
	require.NotNil(t, adapted.CurrentLedgerState)
	require.NotSame(t, source.CurrentLedgerState, adapted.CurrentLedgerState)
	require.Equal(t, uint32(17), adapted.CurrentLedgerState.ValidatedLedgerIndex)
	require.Equal(t, uint64(123), adapted.CurrentLedgerState.OpenLedgerCost)
	require.Equal(t, uint32(9), adapted.CurrentLedgerState.AccountSequenceNext)
	require.Equal(t, uint32(11), adapted.CurrentLedgerState.AccountSequenceAvailable)

	source.CurrentLedgerState.OpenLedgerCost = 999
	adapted.CurrentLedgerState.AccountSequenceNext = 42
	require.Equal(t, uint64(123), adapted.CurrentLedgerState.OpenLedgerCost)
	require.Equal(t, uint32(9), source.CurrentLedgerState.AccountSequenceNext)
}

func TestAdaptSubmitResultPreservesFeeFailure(t *testing.T) {
	for _, code := range []ter.Result{ter.TefEXCEPTION, ter.TefINTERNAL} {
		t.Run(code.String(), func(t *testing.T) {
			adapted := adaptSubmitResult(&query.SubmitResult{Result: code}, false)
			require.Equal(t, code.String(), adapted.EngineResult)
			require.Equal(t, int(code), adapted.EngineResultCode)
			require.False(t, adapted.Applied)
			require.False(t, adapted.Queued)
			require.Nil(t, adapted.CurrentLedgerState)
		})
	}
}

func TestAdaptMalformedSubmission(t *testing.T) {
	result := adaptSubmitResult(&query.SubmitResult{Result: ter.TemMALFORMED}, false)
	require.False(t, result.Kept)
	require.False(t, result.Accepted())
}

func TestAdapterSubmissionSmoke(t *testing.T) {
	var relayed []byte
	adapter := NewLedgerServiceAdapter(newStandaloneService(t))
	var relayedHash [32]byte
	admitRelay := true
	adapter.SetTxBroadcaster(func(hash [32]byte, blob []byte, queued bool) bool {
		require.False(t, queued)
		relayedHash = hash
		relayed = append([]byte(nil), blob...)
		return admitRelay
	})
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	txn := accountset.AccountSet(master).Fee(10).Sequence(1).Build()
	env.SignWith(txn, master)
	txJSON, err := tx.ToJSON(txn)
	require.NoError(t, err)
	blob, err := tx.SerializeTransaction(txn)
	require.NoError(t, err)
	result, err := adapter.SubmitTransaction(txJSON, hex.EncodeToString(blob))
	require.NoError(t, err)
	require.Equal(t, "tesSUCCESS", result.EngineResult)
	require.True(t, result.Applied)
	require.True(t, result.Broadcast)
	require.True(t, result.Kept)
	require.Equal(t, blob, relayed)
	hash, err := tx.ComputeTransactionHash(txn)
	require.NoError(t, err)
	require.Equal(t, hash, relayedHash)

	repeated, err := adapter.SubmitTransaction(txJSON, hex.EncodeToString(blob))
	require.NoError(t, err)
	require.Equal(t, ter.TefPAST_SEQ.String(), repeated.EngineResult)
	require.False(t, repeated.Applied)
	require.True(t, repeated.Kept)

	admitRelay = false
	next := accountset.AccountSet(master).Fee(10).Sequence(2).Build()
	env.SignWith(next, master)
	nextBlob, err := tx.SerializeTransaction(next)
	require.NoError(t, err)
	suppressed, err := adapter.SubmitTransaction(nil, hex.EncodeToString(nextBlob))
	require.NoError(t, err)
	require.True(t, suppressed.Applied)
	require.False(t, suppressed.Broadcast)
}

func TestAdapterRelaysUnappliedSubmissionUnlessFull(t *testing.T) {
	master := jtx.MasterAccount()
	futureSequence := func() tx.Transaction {
		return accountset.AccountSet(master).Fee(10).Sequence(5).Build()
	}
	innerBatch := func() tx.Transaction {
		txn := futureSequence()
		txn.GetCommon().SetFlags(tx.TfInnerBatchTxn)
		return txn
	}
	zeroAmount := func() tx.Transaction {
		return payment.Pay(master, jtx.NewAccount("destination"), 0).Fee(10).Sequence(1).Build()
	}
	oversizedMemo := func() tx.Transaction {
		return payment.Pay(master, jtx.NewAccount("destination"), 100_000_000).
			Fee(10).Sequence(5).WithMemo("", strings.Repeat("ab", 1024), "").Build()
	}
	for _, tc := range []struct {
		name         string
		serverState  string
		build        func() tx.Transaction
		badSignature bool
		failHard     bool
		result       ter.Result
		relayed      bool
	}{
		{name: "disconnected", serverState: "disconnected", build: futureSequence, result: ter.TerPRE_SEQ, relayed: true},
		{name: "tracking", serverState: "tracking", build: futureSequence, result: ter.TerPRE_SEQ, relayed: true},
		{name: "tracking invalid amount", serverState: "tracking", build: zeroAmount, result: ter.TemBAD_AMOUNT, relayed: true},
		{name: "full", serverState: "full", build: futureSequence, result: ter.TerPRE_SEQ},
		{name: "validating", serverState: "validating", build: futureSequence, result: ter.TerPRE_SEQ},
		{name: "proposing", serverState: "proposing", build: futureSequence, result: ter.TerPRE_SEQ},
		{name: "tracking fail hard", serverState: "tracking", build: futureSequence, failHard: true, result: ter.TerPRE_SEQ},
		{name: "tracking bad signature", serverState: "tracking", build: futureSequence, badSignature: true, result: ter.TemBAD_SIGNATURE},
		{name: "tracking local check failure", serverState: "tracking", build: oversizedMemo, result: ter.TemMALFORMED},
		{name: "tracking inner batch transaction", serverState: "tracking", build: innerBatch, result: ter.TemINVALID_FLAG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newStandaloneService(t)
			svc.SetServerStateFunc(func() string { return tc.serverState })
			adapter := NewLedgerServiceAdapter(svc)
			var relayed [][]byte
			adapter.SetTxBroadcaster(func(_ [32]byte, blob []byte, queued bool) bool {
				require.False(t, queued)
				relayed = append(relayed, blob)
				return true
			})
			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			txn := tc.build()
			env.SignWith(txn, master)
			if tc.badSignature {
				txn.GetCommon().TxnSignature = "DEADBEEF"
			}
			txJSON, err := tx.ToJSON(txn)
			require.NoError(t, err)
			blob, err := tx.SerializeTransaction(txn)
			require.NoError(t, err)
			submit := adapter.SubmitTransaction
			if tc.failHard {
				submit = adapter.SubmitTransactionFailHard
			}
			result, err := submit(txJSON, hex.EncodeToString(blob))
			require.NoError(t, err)
			require.Equal(t, tc.result.String(), result.EngineResult)
			require.False(t, result.Applied)
			require.Equal(t, tc.relayed, result.Broadcast)
			if !tc.relayed {
				require.Empty(t, relayed)
				return
			}
			require.Equal(t, [][]byte{blob}, relayed)
		})
	}
}

func TestAdapterSubmissionQueueAndFailHardRelayDecisions(t *testing.T) {
	build := func(t *testing.T) (*service.Service, []byte, string) {
		t.Helper()
		queueCfg := txq.StandaloneConfig()
		queueCfg.MinimumTxnInLedgerStandalone = 1
		queueCfg.TargetTxnInLedger = 1
		svc, err := service.New(service.Config{
			Standalone:    true,
			GenesisConfig: genesis.DefaultConfig(),
			TxQ:           &queueCfg,
		})
		require.NoError(t, err)
		require.NoError(t, svc.Start())
		t.Cleanup(svc.Stop)
		env := jtx.NewTestEnv(t)
		env.SetVerifySignatures(true)
		master := jtx.MasterAccount()
		for sequence, name := range []string{"queue-primer-a", "queue-primer-b"} {
			txn := payment.Pay(master, jtx.NewAccount(name), 100_000_000).Fee(10).Sequence(uint32(sequence + 1)).Build()
			env.SignWith(txn, master)
			blob, err := tx.SerializeTransaction(txn)
			require.NoError(t, err)
			parsed, err := tx.ParseFromBinary(blob)
			require.NoError(t, err)
			prior, err := svc.SubmitTransaction(parsed, blob, false)
			require.NoError(t, err)
			require.Equal(t, ter.TesSUCCESS, prior.Result)
			require.True(t, prior.Applied)
		}
		destination := jtx.NewAccount("destination")
		txn := payment.Pay(master, destination, 100_000_000).Fee(10).Sequence(3).Build()
		env.SignWith(txn, master)
		txJSON, err := tx.ToJSON(txn)
		require.NoError(t, err)
		blob, err := tx.SerializeTransaction(txn)
		require.NoError(t, err)
		return svc, txJSON, hex.EncodeToString(blob)
	}

	t.Run("queued transaction is relayed and kept", func(t *testing.T) {
		svc, txJSON, blobHex := build(t)
		var relayed []byte
		adapter := NewLedgerServiceAdapter(svc)
		adapter.SetTxBroadcaster(func(_ [32]byte, blob []byte, queued bool) bool {
			require.True(t, queued)
			relayed = append([]byte(nil), blob...)
			return true
		})
		result, err := adapter.SubmitTransaction(txJSON, blobHex)
		require.NoError(t, err)
		require.Equal(t, "terQUEUED", result.EngineResult)
		require.False(t, result.Applied)
		require.True(t, result.Broadcast)
		require.True(t, result.Queued)
		require.True(t, result.Kept)
		require.NotEmpty(t, relayed)
	})

	t.Run("fail-hard rejection is neither relayed nor kept", func(t *testing.T) {
		svc, txJSON, blobHex := build(t)
		var relayed []byte
		adapter := NewLedgerServiceAdapter(svc)
		adapter.SetTxBroadcaster(func(_ [32]byte, blob []byte, queued bool) bool {
			require.True(t, queued)
			relayed = append([]byte(nil), blob...)
			return true
		})
		result, err := adapter.SubmitTransactionFailHard(txJSON, blobHex)
		require.NoError(t, err)
		require.False(t, result.Applied)
		require.False(t, result.Broadcast)
		require.False(t, result.Queued)
		require.False(t, result.Kept)
		require.Empty(t, relayed)
	})
}
