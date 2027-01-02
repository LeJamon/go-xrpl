package service

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

func submitTestPayment(t *testing.T, svc *Service, destination string, sequence uint32, failHard bool) ([]byte, [32]byte, ter.Result) {
	t.Helper()
	blob, hash := startupPaymentBlob(t, destination, sequence)
	return blob, hash, submitTestBlob(t, svc, blob, failHard)
}

func submitTestBlob(t *testing.T, svc *Service, blob []byte, failHard bool) ter.Result {
	t.Helper()
	parsed, err := tx.ParseFromBinary(blob)
	require.NoError(t, err)
	result, err := svc.SubmitTransaction(parsed, blob, failHard)
	require.NoError(t, err)
	return result.Result
}

func TestRefusedTransactionCanBeLookedUp(t *testing.T) {
	svc := startPersistedTestService(t, newTestNodeStore(t, 10_000), newTestRepositories(t, t.Context()))
	_, _, result := submitTestPayment(t, svc, "applied", 1, false)
	require.Equal(t, ter.TecNO_DST_INSUF_XRP, result)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)

	requireFound := func(t *testing.T, blob []byte, hash [32]byte) {
		t.Helper()
		found, err := svc.GetTransaction(hash)
		requireHeldTxOnly(t, found, err, blob)
		found, searched, err := svc.GetTransactionWithRange(t.Context(), hash, 1, 2)
		requireHeldTxOnly(t, found, err, blob)
		require.Equal(t, relationaldb.TxSearchAll, searched)
	}
	t.Run("past sequence", func(t *testing.T) {
		blob, hash, result := submitTestPayment(t, svc, "past", 1, false)
		require.Equal(t, ter.TefPAST_SEQ, result)
		requireFound(t, blob, hash)
	})
	t.Run("future sequence with fail_hard", func(t *testing.T) {
		blob, hash, result := submitTestPayment(t, svc, "future", 9, true)
		require.Equal(t, ter.TerPRE_SEQ, result)
		requireFound(t, blob, hash)
	})
	t.Run("payment to the sender", func(t *testing.T) {
		blob, hash, result := submitTestPayment(t, svc, "masterpassphrase", 2, false)
		require.Equal(t, ter.TemREDUNDANT, result)
		requireFound(t, blob, hash)
	})
	t.Run("from a peer", func(t *testing.T) {
		blob, hash := startupPaymentBlob(t, "peer", 1)
		_, err := svc.SubmitOpenLedgerTx(blob, false)
		require.NoError(t, err)
		requireFound(t, blob, hash)
	})
}

func TestValidatedTransactionIsNotReportedAsPending(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(*testing.T, Config) Config
		found bool
	}{
		{"with a relational database", func(t *testing.T, cfg Config) Config {
			cfg.RelationalDB = newTestRepositories(t, context.Background())
			return cfg
		}, true},
		{"without one", func(_ *testing.T, cfg Config) Config { return cfg }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.LedgerCacheSize = 8
			svc, err := New(tc.start(t, cfg))
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)

			blob, hash, result := submitTestPayment(t, svc, "applied", 1, false)
			require.Equal(t, ter.TecNO_DST_INSUF_XRP, result)
			for range cfg.LedgerCacheSize + 2 {
				_, err := svc.AcceptLedger(t.Context())
				require.NoError(t, err)
			}
			svc.FlushPersists()

			requireNotPending := func() {
				t.Helper()
				found, err := svc.GetTransaction(hash)
				if !tc.found {
					require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
					return
				}
				require.NoError(t, err)
				require.True(t, found.Validated)
			}
			requireNotPending()
			require.Equal(t, ter.TefPAST_SEQ, submitTestBlob(t, svc, blob, false))
			requireNotPending()
		})
	}
}

func TestSavedTransactionIsNotPendingOnceItsRowIsGone(t *testing.T) {
	db := newTestRepositories(t, t.Context())
	svc := startPersistedTestService(t, newTestNodeStore(t, 10_000), db)
	blob, hash, result := submitTestPayment(t, svc, "applied", 1, false)
	require.Equal(t, ter.TecNO_DST_INSUF_XRP, result)
	seq, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	svc.FlushPersists()
	found, err := svc.GetTransaction(hash)
	require.NoError(t, err)
	require.True(t, found.Validated)

	require.NoError(t, db.Transaction().DeleteTransactionsByLedgerSeq(t.Context(), relationaldb.LedgerIndex(seq)))
	_, err = svc.GetTransaction(hash)
	require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
	require.Equal(t, ter.TefPAST_SEQ, submitTestBlob(t, svc, blob, false))
	_, err = svc.GetTransaction(hash)
	require.ErrorIs(t, err, svcerr.ErrTxnNotFound)
}

func TestProcessedTransactionsAgeOut(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	hash := func(i int) [32]byte { return [32]byte{byte(i), byte(i >> 8), byte(i >> 16)} }

	t.Run("since the last use", func(t *testing.T) {
		var processed processedTransactions
		processed.add(hash(1), []byte{1}, start)
		processed.add(hash(2), []byte{2}, start)
		if _, ok := processed.get(hash(1), start.Add(time.Minute)); !ok {
			t.Fatal("new entry missing")
		}
		processed.sweep(start.Add(processedTxMaxAge))
		if _, ok := processed.entries[hash(1)]; !ok {
			t.Error("entry used a minute later was dropped")
		}
		if _, ok := processed.entries[hash(2)]; ok {
			t.Error("unused entry was kept")
		}
	})
	t.Run("sooner past the target size", func(t *testing.T) {
		var processed processedTransactions
		for i := range 2 * processedTxTarget {
			processed.add(hash(i), nil, start)
		}
		processed.sweep(start.Add(processedTxMaxAge/2 - time.Second))
		if got := len(processed.entries); got != 2*processedTxTarget {
			t.Errorf("entries before half the age = %d, want %d", got, 2*processedTxTarget)
		}
		processed.sweep(start.Add(processedTxMaxAge / 2))
		if got := len(processed.entries); got != 0 {
			t.Errorf("entries at half the age = %d, want 0", got)
		}
	})
}
