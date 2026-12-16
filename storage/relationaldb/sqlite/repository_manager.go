package sqlite

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/internal/sqlutil"
	_ "modernc.org/sqlite"
)

// RepositoryManager owns SQLite relational repositories and their lifecycle.
type RepositoryManager struct {
	ledgerDB *sqlutil.DB
	txDB     *sqlutil.DB
	gate     sqlutil.OperationGate

	ledgerRepo             *ledgerRepository
	transactionRepo        *transactionRepository
	accountTransactionRepo *accountTransactionRepository
	validationRepo         relationaldb.ValidationRepository
	amendmentVoteRepo      *amendmentVoteRepository

	persistMu   sync.Mutex
	persistHook func(stage string, index int) error
}

// Settings controls SQLite connection pragmas.
type Settings struct {
	JournalMode      string
	Synchronous      string
	TempStore        string
	PageSize         int
	JournalSizeLimit int
}

var _ relationaldb.RepositoryManager = (*RepositoryManager)(nil)

// NewRepositoryManager opens and migrates SQLite repositories in dbDir.
func NewRepositoryManager(ctx context.Context, dbDir string, settings Settings) (*RepositoryManager, error) {
	if dbDir == "" {
		return nil, relationaldb.NewConfigurationError("new_repository_manager", "database directory is required", nil)
	}
	normalized, err := settings.normalized()
	if err != nil {
		return nil, relationaldb.NewConfigurationError("new_repository_manager", "invalid SQLite settings", err)
	}
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return nil, relationaldb.NewConnectionError("new_repository_manager", "create database directory", err)
	}

	ledgerRaw, err := sql.Open("sqlite", filepath.Join(dbDir, "ledger.db"))
	if err != nil {
		return nil, relationaldb.NewConnectionError("new_repository_manager", "open ledger database", err)
	}
	txRaw, err := sql.Open("sqlite", filepath.Join(dbDir, "transaction.db"))
	if err != nil {
		_ = ledgerRaw.Close()
		return nil, relationaldb.NewConnectionError("new_repository_manager", "open transaction database", err)
	}
	cleanup := func() {
		_ = ledgerRaw.Close()
		_ = txRaw.Close()
	}
	for _, db := range []*sql.DB{ledgerRaw, txRaw} {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		if err := applyPragmas(ctx, db, normalized); err != nil {
			cleanup()
			return nil, relationaldb.NewConnectionError("new_repository_manager", "apply SQLite pragmas", err)
		}
	}
	if err := migrate(ctx, ledgerRaw, ledgerMigrations); err != nil {
		cleanup()
		return nil, relationaldb.NewSchemaError("new_repository_manager", "migrate ledger database", err)
	}
	if err := migrateTransactions(ctx, txRaw, filepath.Join(dbDir, "ledger.db"), transactionMigrations); err != nil {
		cleanup()
		return nil, relationaldb.NewSchemaError("new_repository_manager", "migrate transaction database", err)
	}
	for _, db := range []*sql.DB{ledgerRaw, txRaw} {
		if err := ensureRepositoryIdentity(ctx, db); err != nil {
			cleanup()
			return nil, relationaldb.NewSchemaError("new_repository_manager", "initialize repository identity", err)
		}
	}

	rm := &RepositoryManager{
		ledgerDB: sqlutil.NewDB(ledgerRaw),
		txDB:     sqlutil.NewDB(txRaw),
	}
	rm.ledgerRepo = newLedgerRepository(rm.txDB)
	rm.transactionRepo = newTransactionRepository(rm.txDB)
	rm.accountTransactionRepo = newAccountTransactionRepository(rm.txDB)
	rm.validationRepo = sqlutil.NewGatedValidationRepository(&rm.gate, newValidationRepository(rm.ledgerDB))
	rm.amendmentVoteRepo = newAmendmentVoteRepository(rm.ledgerDB)
	return rm, nil
}

func ensureRepositoryIdentity(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS repository_metadata (
		singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
		instance_id BLOB NOT NULL CHECK(length(instance_id) = 16)
	)`); err != nil {
		return err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO repository_metadata(singleton, instance_id) VALUES (1, ?)`, id[:]); err != nil {
		return err
	}
	return tx.Commit()
}

// SchemaFingerprint binds both SQLite files, their stable identities, and
// their live migration versions.
func (rm *RepositoryManager) SchemaFingerprint(ctx context.Context) ([32]byte, error) {
	end, err := rm.gate.Begin()
	if err != nil {
		return [32]byte{}, err
	}
	defer end()
	payload := []byte("sqlite-schema-v1")
	for _, db := range []*sqlutil.DB{rm.ledgerDB, rm.txDB} {
		var version uint32
		if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return [32]byte{}, err
		}
		var id []byte
		if err := db.QueryRowContext(ctx,
			`SELECT instance_id FROM repository_metadata WHERE singleton = 1`).Scan(&id); err != nil {
			return [32]byte{}, err
		}
		if len(id) != 16 {
			return [32]byte{}, errors.New("invalid SQLite repository identity")
		}
		payload = binary.BigEndian.AppendUint32(payload, version)
		payload = append(payload, id...)
	}
	return sha256.Sum256(payload), nil
}

func (s Settings) normalized() (Settings, error) {
	s.JournalMode = strings.ToLower(defaultString(s.JournalMode, "wal"))
	s.Synchronous = strings.ToLower(defaultString(s.Synchronous, "normal"))
	s.TempStore = strings.ToLower(defaultString(s.TempStore, "file"))
	if !slices.Contains([]string{"delete", "truncate", "persist", "memory", "wal", "off"}, s.JournalMode) {
		return Settings{}, fmt.Errorf("invalid journal mode %q", s.JournalMode)
	}
	if !slices.Contains([]string{"off", "normal", "full", "extra"}, s.Synchronous) {
		return Settings{}, fmt.Errorf("invalid synchronous mode %q", s.Synchronous)
	}
	if !slices.Contains([]string{"default", "file", "memory"}, s.TempStore) {
		return Settings{}, fmt.Errorf("invalid temp store %q", s.TempStore)
	}
	if s.PageSize != 0 && (s.PageSize < 512 || s.PageSize > 65536 || s.PageSize&(s.PageSize-1) != 0) {
		return Settings{}, fmt.Errorf("page size must be a power of two between 512 and 65536")
	}
	if s.JournalSizeLimit < 0 {
		return Settings{}, fmt.Errorf("journal size limit must be non-negative")
	}
	return s, nil
}

func applyPragmas(ctx context.Context, db *sql.DB, settings Settings) error {
	statements := []string{}
	if settings.PageSize > 0 {
		statements = append(statements, fmt.Sprintf("PRAGMA page_size = %d", settings.PageSize))
	}
	statements = append(statements,
		"PRAGMA journal_mode = "+settings.JournalMode,
		"PRAGMA synchronous = "+settings.Synchronous,
		"PRAGMA cache_size = -64000",
		"PRAGMA temp_store = "+settings.TempStore,
		"PRAGMA foreign_keys = ON",
	)
	if settings.JournalSizeLimit > 0 {
		statements = append(statements, fmt.Sprintf("PRAGMA journal_size_limit = %d", settings.JournalSizeLimit))
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// Close waits for active operations and closes both databases.
func (rm *RepositoryManager) Close() error {
	if rm == nil {
		return nil
	}
	return rm.gate.Close(func() error {
		return errors.Join(rm.ledgerDB.Close(), rm.txDB.Close())
	})
}

// Ledger returns the ledger repository.
func (rm *RepositoryManager) Ledger() relationaldb.LedgerRepository {
	return rm.ledgerRepo
}

// Transaction returns the transaction repository.
func (rm *RepositoryManager) Transaction() relationaldb.TransactionRepository {
	return rm.transactionRepo
}

// AccountTransaction returns the account transaction repository.
func (rm *RepositoryManager) AccountTransaction() relationaldb.AccountTransactionRepository {
	return rm.accountTransactionRepo
}

// Validation returns the validation archive repository.
func (rm *RepositoryManager) Validation() relationaldb.ValidationRepository {
	return rm.validationRepo
}

// Amendment returns the amendment vote repository.
func (rm *RepositoryManager) Amendment() relationaldb.AmendmentVoteRepository {
	return rm.amendmentVoteRepo
}

// WithTransaction invokes fn with transaction-bound repositories.
// The callback must access indexes through those repositories and perform any
// ledger queries outside the callback, as they share the same connection.
func (rm *RepositoryManager) WithTransaction(ctx context.Context, fn func(relationaldb.TransactionRepositories) error) (err error) {
	end, err := rm.gate.Begin()
	if err != nil {
		return err
	}
	defer end()
	return rm.withTransaction(ctx, func(tx *sqlutil.Tx) error {
		return fn(newTransactionRepositories(tx))
	})
}

func (rm *RepositoryManager) withTransaction(ctx context.Context, fn func(*sqlutil.Tx) error) (err error) {
	tx, err := rm.txDB.BeginTx(ctx, nil)
	if err != nil {
		return relationaldb.NewTransactionError("begin", "begin transaction", err)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			_ = tx.Rollback()
			panic(recovered)
		}
	}()
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return relationaldb.NewTransactionError("commit", "commit transaction", err)
	}
	return nil
}

// PersistValidatedLedger commits the header and its complete indexes atomically.
func (rm *RepositoryManager) PersistValidatedLedger(ctx context.Context, value relationaldb.ValidatedLedger) error {
	if err := value.Validate(); err != nil {
		return err
	}
	end, err := rm.gate.Begin()
	if err != nil {
		return err
	}
	defer end()
	rm.persistMu.Lock()
	defer rm.persistMu.Unlock()

	return rm.withTransaction(ctx, func(tx *sqlutil.Tx) error {
		if err := newAccountTransactionRepository(tx).deleteByLedgerSequence(ctx, value.Ledger.Sequence); err != nil {
			return err
		}
		if err := newTransactionRepository(tx).deleteTransactionRows(ctx, value.Ledger.Sequence); err != nil {
			return err
		}
		writer := &ledgerIndexWriter{Tx: tx, statements: make(map[string]*sql.Stmt)}
		accounts := newAccountTransactionRepository(writer)
		transactions := newTransactionRepository(writer)
		index := 0
		for _, indexed := range value.Transactions {
			if err := accounts.deleteByTransactionID(ctx, indexed.Transaction.Hash); err != nil {
				return err
			}
			if err := transactions.SaveTransaction(ctx, indexed.Transaction); err != nil {
				return err
			}
			index++
			if rm.persistHook != nil {
				if err := rm.persistHook("index", index); err != nil {
					return err
				}
			}
			for _, account := range indexed.Accounts {
				if err := accounts.SaveAccountTransaction(ctx, account, indexed.Transaction); err != nil {
					return err
				}
				index++
				if rm.persistHook != nil {
					if err := rm.persistHook("index", index); err != nil {
						return err
					}
				}
			}
		}
		if rm.persistHook != nil {
			if err := rm.persistHook("ledger", len(value.Transactions)); err != nil {
				return err
			}
		}
		if err := newLedgerRepository(tx).SaveValidatedLedger(ctx, value.Ledger); err != nil {
			return err
		}
		if rm.persistHook != nil {
			return rm.persistHook("commit", len(value.Transactions))
		}
		return nil
	})
}
