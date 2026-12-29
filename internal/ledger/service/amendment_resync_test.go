package service

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/backend"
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

func TestAmendmentResyncRetriesWithinWindow(t *testing.T) {
	id := [32]byte{0xab}
	data, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{
		Amendments: [][32]byte{amendment.FeatureDID},
		Majorities: []pseudo.MajorityEntry{{Amendment: id, CloseTime: 123}},
	})
	require.NoError(t, err)
	state := shamap.New(shamap.TypeState)
	require.NoError(t, state.Put(keylet.Amendments().Key, data))
	store := backend.NewMemory()
	require.NoError(t, state.StoreDirty(func(entries []shamap.FlushEntry) error {
		return store.StoreBatch(t.Context(), entries)
	}))
	first := replayAdmissionLedger(t, 257, [32]byte{1}, [32]byte{}, state, shamap.New(shamap.TypeTransaction))
	missing := admissionMissingFamily{Family: store, root: first.Header().AccountHash}
	first.SetStateMapFamily(missing)
	release := first.PrepareCleanResidencyRelease(missing)
	require.NotNil(t, release)
	release()
	_, err = first.Read(keylet.Amendments())
	require.Error(t, err)

	tbl := amendment.NewTable()
	svc, err := New(Config{Table: tbl})
	require.NoError(t, err)
	svc.syncTable(first)
	require.True(t, tbl.NeedValidatedLedger(258))
	require.False(t, tbl.IsEnabled(amendment.FeatureDID))

	next := replayAdmissionLedger(t, 258, [32]byte{2}, first.Hash(), state, shamap.New(shamap.TypeTransaction))
	svc.syncTable(next)
	require.False(t, tbl.NeedValidatedLedger(258))
	require.True(t, tbl.IsEnabled(amendment.FeatureDID))
	_, retained := tbl.EntryName(id)
	require.True(t, retained)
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

// TestService_NilTable verifies the accessors are safe when no table
// is configured.
func TestService_NilTable(t *testing.T) {
	var s Service
	require.False(t, s.IsAmendmentBlocked())
	require.Nil(t, s.Table())
}
