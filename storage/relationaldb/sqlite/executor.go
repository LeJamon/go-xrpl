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
