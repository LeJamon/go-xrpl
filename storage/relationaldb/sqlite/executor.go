package sqlite

import (
	"context"
	"database/sql"

	"github.com/LeJamon/go-xrpl/storage/relationaldb/internal/sqlutil"
)

type executor = sqlutil.Executor

type readWriteExecutor struct {
	reader executor
	writer executor
}

func (e *readWriteExecutor) QueryRowContext(ctx context.Context, query string, args ...any) sqlutil.Scanner {
	return e.reader.QueryRowContext(ctx, query, args...)
}

func (e *readWriteExecutor) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return e.reader.QueryContext(ctx, query, args...)
}

func (e *readWriteExecutor) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return e.writer.ExecContext(ctx, query, args...)
}

// A single ledger publisher reuses the same three index statements.
// database/sql closes them when the transaction commits or rolls back.
type ledgerIndexWriter struct {
	*sqlutil.Tx
	statements map[string]*sql.Stmt
}

func (w *ledgerIndexWriter) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	stmt := w.statements[query]
	if stmt == nil {
		var err error
		stmt, err = w.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		w.statements[query] = stmt
	}
	return stmt.ExecContext(ctx, args...)
}
