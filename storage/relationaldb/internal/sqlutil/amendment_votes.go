package sqlutil

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// WarnIgnoredVotes reports configuration that no longer controls a persistent store.
func WarnIgnoredVotes(votes []relationaldb.AmendmentVoteRecord) {
	var upvotes, vetoes int
	for _, vote := range votes {
		if vote.Vetoed {
			vetoes++
		} else {
			upvotes++
		}
	}
	if upvotes+vetoes > 0 {
		slog.Warn("Ignoring configured amendment votes because the vote table already exists",
			"upvotes", upvotes, "vetoes", vetoes)
	}
}

// MigrateAmendmentVotes preserves vote tables created before schema versioning.
func MigrateAmendmentVotes(
	ctx context.Context,
	tx *sql.Tx,
	existsQuery string,
	create func(context.Context, *sql.Tx) error,
	votes []relationaldb.AmendmentVoteRecord,
) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, existsQuery).Scan(&exists); err != nil {
		return err
	}
	if exists {
		WarnIgnoredVotes(votes)
		return nil
	}
	if err := create(ctx, tx); err != nil {
		return err
	}
	for _, vote := range votes {
		if err := vote.Validate(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO feature_votes (amendment, name, vetoed) VALUES ($1, $2, $3)
			ON CONFLICT (amendment) DO NOTHING`, vote.Amendment, vote.Name, vote.Vetoed); err != nil {
			return err
		}
	}
	return nil
}
