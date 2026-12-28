package service

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

// TestService_TableResync verifies that AcceptLedger folds the
// validated ledger's amendment set into the shared amendment table and that the
// node is not blocked when every enabled amendment is supported.
func TestService_TableResync(t *testing.T) {
	tbl := amendment.NewTable()
	cfg := DefaultConfig()
	cfg.Table = tbl

	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())

	require.False(t, svc.IsAmendmentBlocked(), "fresh node must not be amendment-blocked")

	closedSeq, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)

	validated := svc.GetClosedLedger()
	require.NotNil(t, validated)

	// Every amendment enabled in the validated ledger must now be reflected in
	// the table — proof the resync copied the SLE into the in-memory table.
	data, err := validated.Read(keylet.Amendments())
	require.NoError(t, err)
	if data != nil {
		sle, perr := pseudo.ParseAmendmentsSLE(data)
		require.NoError(t, perr)
		for _, id := range sle.Amendments {
			require.True(t, tbl.IsEnabled(id), "table must reflect validated-ledger amendment %x", id)
		}
	}

	// DoValidatedLedger ran, so a same-window resync is no longer needed.
	require.False(t, tbl.NeedValidatedLedger(closedSeq),
		"lastUpdateSeq must advance after the resync")

	require.False(t, svc.IsAmendmentBlocked(), "all genesis amendments are supported")
}

// TestService_SetAmendmentVote verifies operator veto/upvote mutate the table.
// (Persistence is exercised by the relationaldb repository tests; here
// RelationalDB is nil, so SetAmendmentVote applies in-memory and returns nil.)
func TestService_SetAmendmentVote(t *testing.T) {
	tbl := amendment.NewTable()
	cfg := DefaultConfig()
	cfg.Table = tbl
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())

	id := amendment.FeatureDID
	require.NoError(t, svc.SetAmendmentVote(context.Background(), id, true))
	require.True(t, tbl.IsVetoed(id))
	require.False(t, tbl.IsUpVoted(id))

	require.NoError(t, svc.SetAmendmentVote(context.Background(), id, false))
	require.True(t, tbl.IsUpVoted(id))
	require.False(t, tbl.IsVetoed(id))

	var s2 Service
	require.Error(t, s2.SetAmendmentVote(context.Background(), id, true),
		"no table configured must error")
}

type blockingVoteStore struct {
	relationaldb.RepositoryManager
	relationaldb.AmendmentVoteRepository
	release chan struct{}
	saved   []bool
}

func (s *blockingVoteStore) Amendment() relationaldb.AmendmentVoteRepository {
	return s
}

func (s *blockingVoteStore) SaveAmendmentVote(_ context.Context, vote relationaldb.AmendmentVoteRecord) error {
	if vote.Vetoed {
		<-s.release
	}
	s.saved = append(s.saved, vote.Vetoed)
	return nil
}

func TestConcurrentAmendmentVotesPersistInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockingVoteStore{release: make(chan struct{})}
		table := amendment.NewTable()
		svc, err := New(Config{Table: table, RelationalDB: store})
		require.NoError(t, err)
		id := amendment.FeatureFixBatchV1_2
		done := make(chan error, 2)
		go func() { done <- svc.SetAmendmentVote(context.Background(), id, true) }()
		synctest.Wait()
		go func() { done <- svc.SetAmendmentVote(context.Background(), id, false) }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		canceled := make(chan error, 1)
		go func() { canceled <- svc.SetAmendmentVote(ctx, id, false) }()
		synctest.Wait()
		cancel()
		cancelErr := <-canceled
		stillVetoed := table.IsVetoed(id)
		close(store.release)
		require.NoError(t, <-done)
		require.NoError(t, <-done)
		require.ErrorIs(t, cancelErr, context.Canceled)
		require.True(t, stillVetoed)
		require.True(t, table.IsUpVoted(id))
		require.Equal(t, []bool{true, false}, store.saved)
	})
}

// TestService_NilTable verifies the accessors are safe when no table
// is configured.
func TestService_NilTable(t *testing.T) {
	var s Service
	require.False(t, s.IsAmendmentBlocked())
	require.Nil(t, s.Table())
}
