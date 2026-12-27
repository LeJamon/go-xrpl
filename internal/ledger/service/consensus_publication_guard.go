package service

import (
	"context"
	"errors"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
)

// ErrConsensusPublicationStale reports that a consensus-built successor no
// longer matches authenticated validation evidence at its sequence. The
// caller may retry the round after adopting the validated network ledger.
var ErrConsensusPublicationStale = errors.New("consensus publication stale")

// AcceptConsensusResultWithPublicationGuard returns the exact ledger published
// after the guard succeeds. Validated history may hold another hash at its sequence.
func (s *Service) AcceptConsensusResultWithPublicationGuard(
	ctx context.Context,
	parent *ledger.Ledger,
	txBlobs, disputedBlobs [][]byte,
	closeTime time.Time,
	closeTimeCorrect bool,
	roundTime time.Duration,
	guard func(*ledger.Ledger) (func(), error),
) (*ledger.Ledger, error) {
	return s.acceptConsensusResult(ctx, parent, txBlobs, disputedBlobs, closeTime, closeTimeCorrect, roundTime, guard)
}
