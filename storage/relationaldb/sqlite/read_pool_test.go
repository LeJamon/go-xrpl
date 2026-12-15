package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

func TestWALReadPoolConfiguresEveryConnection(t *testing.T) {
	rm := setupTestDB(t)
	if rm.txReadDB == nil {
		t.Fatal("WAL database did not create a transaction read pool")
	}
	if got := rm.txReadDB.Raw().Stats().MaxOpenConnections; got != txReadPoolSize {
		t.Fatalf("read pool max open connections = %d, want %d", got, txReadPoolSize)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var writerCache int
	if err := rm.txDB.Raw().QueryRowContext(ctx, "PRAGMA cache_size").Scan(&writerCache); err != nil {
		t.Fatal(err)
	}
	if writerCache != -txWALCacheSizeKiB {
		t.Fatalf("writer cache_size = %d, want %d", writerCache, -txWALCacheSizeKiB)
	}
	connections := make([]*sql.Conn, 0, txReadPoolSize)
	for i := 0; i < txReadPoolSize; i++ {
		conn, err := rm.txReadDB.Raw().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		connections = append(connections, conn)
	}
	t.Cleanup(func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	})

	for i, conn := range connections {
		t.Run(fmt.Sprintf("connection-%d", i), func(t *testing.T) {
			assertReadPragma(t, conn, "journal_mode", "wal")
			assertReadPragma(t, conn, "query_only", "1")
			assertReadPragma(t, conn, "foreign_keys", "1")
			assertReadPragma(t, conn, "synchronous", "1")
			assertReadPragma(t, conn, "temp_store", "1")
			assertReadPragma(t, conn, "cache_size", "-12800")
		})
	}
	if _, err := connections[0].ExecContext(ctx, "CREATE TABLE read_pool_must_not_write(value INTEGER)"); err == nil {
		t.Fatal("read-only pool accepted a write")
	}
	for _, conn := range connections {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	rm.txReadDB.Raw().SetMaxIdleConns(0)
	for i := 0; i < 3; i++ {
		conn, err := rm.txReadDB.Raw().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		assertReadPragma(t, conn, "query_only", "1")
		assertReadPragma(t, conn, "foreign_keys", "1")
		assertReadPragma(t, conn, "synchronous", "1")
		assertReadPragma(t, conn, "temp_store", "1")
		assertReadPragma(t, conn, "cache_size", "-12800")
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWALReadsContinueDuringPublicationAndSeeOnlyCommittedRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rm := setupTestDB(t)
	original := makePersistValue(60)
	if err := rm.PersistValidatedLedger(ctx, original); err != nil {
		t.Fatal(err)
	}
	replacement := makePersistValue(60)
	replacement.Ledger.Hash[0] = 0xe1
	replacement.Transactions[0].Transaction.Hash[0] = 0xe2
	replacement.Transactions[0].Accounts[0][0] = 0xe3

	blocked := make(chan struct{})
	release := make(chan struct{})
	rm.persistHook = func(stage string, _ int) error {
		if stage == "commit" {
			close(blocked)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	persistDone := make(chan error, 1)
	go func() {
		persistDone <- rm.PersistValidatedLedger(ctx, replacement)
	}()
	select {
	case <-blocked:
	case err := <-persistDone:
		t.Fatalf("persistence finished before commit hook: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	ledger, err := rm.Ledger().GetLedgerInfoBySeq(ctx, original.Ledger.Sequence)
	if err != nil || ledger == nil || ledger.Hash != original.Ledger.Hash {
		t.Fatalf("ledger read missed the committed header: %v", err)
	}
	oldTx, _, err := rm.Transaction().GetTransaction(ctx, original.Transactions[0].Transaction.Hash, nil)
	if err != nil || oldTx == nil {
		t.Fatalf("transaction read missed the committed row: %v", err)
	}
	newTx, _, err := rm.Transaction().GetTransaction(ctx, replacement.Transactions[0].Transaction.Hash, nil)
	if err != nil || newTx != nil {
		t.Fatalf("uncommitted transaction lookup = %v, %v", newTx, err)
	}
	page, err := rm.AccountTransaction().GetOldestAccountTxsPage(ctx, relationaldb.AccountTxPageOptions{
		Account: original.Transactions[0].Accounts[0],
		Limit:   1,
	})
	if err != nil || page == nil || len(page.Transactions) != 1 || page.Transactions[0].Hash != original.Transactions[0].Transaction.Hash {
		t.Fatalf("account transaction read missed the committed row: %v", err)
	}

	close(release)
	if err := <-persistDone; err != nil {
		t.Fatal(err)
	}
	rm.persistHook = nil
	assertPersisted(t, rm, replacement)
}

func TestTransactionRepositoriesReadTheirOwnWrites(t *testing.T) {
	ctx := context.Background()
	rm := setupTestDB(t)
	value := makePersistValue(61)
	txInfo := value.Transactions[0].Transaction
	account := value.Transactions[0].Accounts[0]
	if err := rm.WithTransaction(ctx, func(repos relationaldb.TransactionRepositories) error {
		if err := repos.Transaction().SaveTransaction(ctx, txInfo); err != nil {
			return err
		}
		if err := repos.AccountTransaction().SaveAccountTransaction(ctx, account, txInfo); err != nil {
			return err
		}
		got, _, err := repos.Transaction().GetTransaction(ctx, txInfo.Hash, nil)
		if err != nil || got == nil || got.Hash != txInfo.Hash {
			return errors.New("transaction-bound transaction read missed its own write")
		}
		page, err := repos.AccountTransaction().GetOldestAccountTxsPage(ctx, relationaldb.AccountTxPageOptions{
			Account: account,
			Limit:   1,
		})
		if err != nil || page == nil || len(page.Transactions) != 1 || page.Transactions[0].Hash != txInfo.Hash {
			return errors.New("transaction-bound account read missed its own write")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := rm.Transaction().SaveTransaction(ctx, txInfo); err != nil {
		t.Fatal(err)
	}
	if err := rm.AccountTransaction().SaveAccountTransaction(ctx, account, txInfo); err != nil {
		t.Fatal(err)
	}
}

func TestNonWALUsesSingleTransactionDatabase(t *testing.T) {
	rm, err := NewRepositoryManager(context.Background(), t.TempDir(), Settings{JournalMode: "truncate"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rm.Close() })
	if rm.txReadDB != nil {
		t.Fatal("non-WAL database unexpectedly created a read pool")
	}
	if got := rm.txDB.Raw().Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("non-WAL writer max open connections = %d, want 1", got)
	}
}

func TestReadPoolOperationsFailAtClose(t *testing.T) {
	rm := setupTestDB(t)
	if err := rm.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := rm.Transaction().GetTxHistory(context.Background(), 0, 1)
	if !errors.Is(err, relationaldb.ErrDatabaseClosed) {
		t.Fatalf("transaction read after close = %v, want ErrDatabaseClosed", err)
	}
	_, err = rm.Ledger().GetMaxLedgerSeq(context.Background())
	if !errors.Is(err, relationaldb.ErrDatabaseClosed) {
		t.Fatalf("ledger read after close = %v, want ErrDatabaseClosed", err)
	}
}

func assertReadPragma(t *testing.T, conn *sql.Conn, name, want string) {
	t.Helper()
	var got string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(got, want) {
		t.Fatalf("PRAGMA %s = %q, want %q", name, got, want)
	}
}
