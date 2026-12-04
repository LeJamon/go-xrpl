package service

import (
	"context"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

type recordingAmendmentVotes struct {
	records   []relationaldb.AmendmentVoteRecord
	failSaves int
}

func (r *recordingAmendmentVotes) LoadAmendmentVotes(context.Context) ([]*relationaldb.AmendmentVoteRecord, error) {
	return nil, nil
}

func (r *recordingAmendmentVotes) SaveAmendmentVote(_ context.Context, record relationaldb.AmendmentVoteRecord) error {
	if r.failSaves > 0 {
		r.failSaves--
		return errors.New("transient amendment persistence failure")
	}
	r.records = append(r.records, record)
	return nil
}

func (r *recordingAmendmentVotes) DeleteAmendmentVote(context.Context, string) error { return nil }

type amendmentVoteRepositoryManager struct {
	relationaldb.RepositoryManager
	repo relationaldb.AmendmentVoteRepository
}

func (m *amendmentVoteRepositoryManager) Amendment() relationaldb.AmendmentVoteRepository {
	return m.repo
}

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

func TestService_SetAmendmentVoteUnknownPersistence(t *testing.T) {
	tbl := amendment.NewTable()
	repo := &recordingAmendmentVotes{}
	cfg := DefaultConfig()
	cfg.Table = tbl
	cfg.RelationalDB = &amendmentVoteRepositoryManager{repo: repo}
	svc, err := New(cfg)
	require.NoError(t, err)

	unknown := [32]byte{0xA1, 0xB2, 0xC3, 0xD4}
	// An unknown ID starts down, so rippled creates the dynamic record but does
	// not write a redundant down-vote.
	require.NoError(t, svc.SetAmendmentVote(context.Background(), unknown, true))
	require.NotNil(t, tbl.FeatureByID(unknown))
	require.Empty(t, repo.records)

	// Unvetoing that dynamic down-vote is a real transition and is persisted.
	require.NoError(t, svc.SetAmendmentVote(context.Background(), unknown, false))
	require.Len(t, repo.records, 1)
	require.Equal(t, protocol.Hash256Hex(unknown), repo.records[0].Amendment)
	require.False(t, repo.records[0].Vetoed)

	// A fresh unknown ID cannot be unvetoed and must not create or persist a
	// record merely because the request was well-formed.
	fresh := [32]byte{0xE1, 0xF2, 0x03, 0x14}
	require.NoError(t, svc.SetAmendmentVote(context.Background(), fresh, false))
	require.Nil(t, tbl.FeatureByID(fresh))
	require.Len(t, repo.records, 1)

	// A failed write remains pending and a repeated identical request retries it
	// even though the in-memory vote is already in the requested state.
	repo.failSaves = 1
	require.Error(t, svc.SetAmendmentVote(context.Background(), amendment.FeatureDID, false))
	require.NoError(t, svc.SetAmendmentVote(context.Background(), amendment.FeatureDID, false))
	require.Len(t, repo.records, 2)
	require.Equal(t, "DID", repo.records[1].Name)
}

// TestService_NilTable verifies the accessors are safe when no table
// is configured.
func TestService_NilTable(t *testing.T) {
	var s Service
	require.False(t, s.IsAmendmentBlocked())
	require.Nil(t, s.Table())
}
