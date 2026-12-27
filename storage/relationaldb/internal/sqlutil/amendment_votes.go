package sqlutil

import (
	"context"
	"database/sql"

	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// SeedAmendmentVotes imports configured preferences in the transaction that creates feature_votes.
func SeedAmendmentVotes(ctx context.Context, tx *sql.Tx, votes []relationaldb.AmendmentVoteRecord) error {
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
