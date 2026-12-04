package node

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

func TestBuildTableRestoresPersistedAmendmentVotes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlite.NewRepositoryManager(ctx, dir, sqlite.Settings{})
	require.NoError(t, err)
	id := amendment.FeatureID("UnregisteredAmendment")
	record := relationaldb.AmendmentVoteRecord{Amendment: protocol.Hash256Hex(id), Name: "UnregisteredAmendment"}
	require.NoError(t, store.Amendment().SaveAmendmentVote(ctx, record))
	require.NoError(t, store.Close())

	reopened, err := sqlite.NewRepositoryManager(ctx, dir, sqlite.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	table := buildTable(ctx, config.AmendmentsConfig{}, reopened, xrpllog.Discard())
	f := table.FeatureByName(record.Name)
	require.NotNil(t, f)
	require.Equal(t, id, f.ID)
	require.False(t, f.IsSupported())
	require.True(t, table.IsUpVoted(id))
}
