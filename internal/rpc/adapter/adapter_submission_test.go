package adapter

import (
	"encoding/hex"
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
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	var relayed []byte
	adapter := NewLedgerServiceAdapter(svc)
	adapter.SetTxBroadcaster(func(blob []byte) { relayed = append([]byte(nil), blob...) })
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

	repeated, err := adapter.SubmitTransaction(txJSON, hex.EncodeToString(blob))
	require.NoError(t, err)
	require.Equal(t, ter.TefPAST_SEQ.String(), repeated.EngineResult)
	require.False(t, repeated.Applied)
	require.True(t, repeated.Kept)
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
		adapter.SetTxBroadcaster(func(blob []byte) { relayed = append([]byte(nil), blob...) })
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
		adapter.SetTxBroadcaster(func(blob []byte) { relayed = append([]byte(nil), blob...) })
		result, err := adapter.SubmitTransactionFailHard(txJSON, blobHex)
		require.NoError(t, err)
		require.False(t, result.Applied)
		require.False(t, result.Broadcast)
		require.False(t, result.Queued)
		require.False(t, result.Kept)
		require.Empty(t, relayed)
	})
}
