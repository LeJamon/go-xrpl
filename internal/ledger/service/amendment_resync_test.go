package service

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/skiplist"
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

func amendmentState(t *testing.T, sle *pseudo.AmendmentsSLE) *shamap.SHAMap {
	t.Helper()
	data, err := pseudo.SerializeAmendmentsSLE(sle)
	require.NoError(t, err)
	state := shamap.New(shamap.TypeState)
	require.NoError(t, state.Put(keylet.Amendments().Key, data))
	return state
}

func provisionalAmendmentService(t *testing.T, startup *ledger.Ledger, candidates ...*ledger.Ledger) *Service {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Standalone = false
	cfg.Table = amendment.NewTable()
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	require.NoError(t, startup.SetValidated())
	update := svc.readAmendments(t.Context(), startup, false)
	svc.mu.Lock()
	svc.historyComponent.mu.Lock()
	svc.applyAmendments(update, true)
	svc.networkLedgerState = networkLedgerFastLoadProvisional
	svc.validatedLedger = startup
	svc.putHistoryLocked(startup)
	for _, l := range candidates {
		svc.closedLedger = l
		svc.putHistoryLocked(l)
	}
	svc.historyComponent.mu.Unlock()
	svc.mu.Unlock()
	return svc
}

func TestFastLoadAmendmentAncestry(t *testing.T) {
	unknown := [32]byte{0xab}
	for _, tc := range []struct {
		name      string
		seq       uint32
		ancestor  byte
		keepEntry bool
	}{
		{"child", 513, 1, true},
		{"skipped child", 514, 1, true},
		{"different ancestor", 514, 2, false},
		{"empty ancestor hash", 514, 0, true},
		{"unavailable ancestry", 515, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := amendmentState(t, &pseudo.AmendmentsSLE{
				Majorities: []pseudo.MajorityEntry{{Amendment: unknown, CloseTime: 123}},
			})
			startup := replayAdmissionLedger(t, 512, [32]byte{1}, [32]byte{}, initial, shamap.New(shamap.TypeTransaction))
			state := amendmentState(t, &pseudo.AmendmentsSLE{Amendments: [][32]byte{amendment.FeatureAMM}})
			parent := startup.Hash()
			if tc.seq > 513 {
				parent = [32]byte{3}
				if tc.seq == 514 {
					hashes := make([][32]byte, 256)
					hashes[254], hashes[255] = [32]byte{tc.ancestor}, parent
					require.NoError(t, skiplist.Write(state, keylet.LedgerHashes().Key, nil, hashes, 513))
				}
			}
			tip := replayAdmissionLedger(t, tc.seq, [32]byte{4}, parent, state, shamap.New(shamap.TypeTransaction))
			svc := provisionalAmendmentService(t, startup, tip)
			_, projected := svc.Table().FirstUnsupportedExpected()
			require.True(t, projected)
			svc.SetValidatedLedger(tc.seq, tip.Hash())
			require.Same(t, tip, svc.GetValidatedLedger())
			require.True(t, svc.Table().IsEnabled(amendment.FeatureAMM))
			_, projected = svc.Table().FirstUnsupportedExpected()
			require.False(t, projected)
			_, retained := svc.Table().EntryName(unknown)
			require.Equal(t, tc.keepEntry, retained)
		})
	}
}

func TestFastLoadAmendmentAncestryThroughAnchor(t *testing.T) {
	unsupported := [32]byte{0xab}
	for _, tc := range []struct {
		name      string
		ancestor  byte
		backfill  bool
		keepBlock bool
	}{
		{"same chain", 1, false, true},
		{"different chain", 2, false, false},
		{"missing anchor", 2, true, false},
		{"missing anchor on same chain", 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := amendmentState(t, &pseudo.AmendmentsSLE{Amendments: [][32]byte{unsupported}})
			startup := replayAdmissionLedger(t, 257, [32]byte{1}, [32]byte{}, initial, shamap.New(shamap.TypeTransaction))
			anchor, anchorState, anchorTx := acquiredLedgerFixture(t, 512, 3)
			hashes := make([][32]byte, 256)
			hashes[1], hashes[255] = [32]byte{tc.ancestor}, anchor.ParentHash
			require.NoError(t, skiplist.Write(anchorState, keylet.LedgerHashes().Key, nil, hashes, 511))
			root, err := anchorState.Hash()
			require.NoError(t, err)
			anchor.AccountHash = root
			anchor.Hash = header.CalculateHash(*anchor)
			var candidates []*ledger.Ledger
			if !tc.backfill {
				candidates = append(candidates, replayAdmissionLedger(t, 512, anchor.Hash, anchor.ParentHash, anchorState, anchorTx))
			}
			enabled := &pseudo.AmendmentsSLE{Amendments: [][32]byte{amendment.FeatureAMM}}
			state := amendmentState(t, enabled)
			hashes = make([][32]byte, 256)
			hashes[254], hashes[255] = anchor.Hash, [32]byte{4}
			require.NoError(t, skiplist.Write(state, keylet.LedgerHashes().Key, nil, hashes, 513))
			tip := replayAdmissionLedger(t, 514, [32]byte{5}, hashes[255], state, shamap.New(shamap.TypeTransaction))
			nextState := amendmentState(t, enabled)
			hashes[253], hashes[254], hashes[255] = anchor.Hash, tip.ParentHash(), tip.Hash()
			require.NoError(t, skiplist.Write(nextState, keylet.LedgerHashes().Key, nil, hashes, 514))
			next := replayAdmissionLedger(t, 515, [32]byte{6}, tip.Hash(), nextState, shamap.New(shamap.TypeTransaction))
			svc := provisionalAmendmentService(t, startup, append(candidates, tip, next)...)
			require.True(t, svc.IsAmendmentBlocked())
			svc.SetValidatedLedger(tip.Sequence(), tip.Hash())
			require.Same(t, tip, svc.GetValidatedLedger())
			require.True(t, svc.Table().IsEnabled(amendment.FeatureAMM))
			if tc.backfill {
				require.True(t, svc.Table().IsEnabled(unsupported))
				require.True(t, svc.IsAmendmentBlocked())
				require.NoError(t, svc.IngestHistoricalLedgerWithState(t.Context(), anchor, anchorState, anchorTx))
				svc.SetValidatedLedger(next.Sequence(), next.Hash())
				require.Same(t, next, svc.GetValidatedLedger())
				require.True(t, svc.Table().IsEnabled(amendment.FeatureAMM))
			}
			require.Equal(t, tc.keepBlock, svc.Table().IsEnabled(unsupported))
			require.Equal(t, tc.keepBlock, svc.IsAmendmentBlocked())
			require.Equal(t, tc.keepBlock, svc.Table().HasUnsupportedEnabled())
			require.False(t, svc.Table().NeedValidatedLedger(515))
		})
	}
}

func TestFastLoadAmendmentActivationWithUnavailableAncestor(t *testing.T) {
	initial := amendmentState(t, &pseudo.AmendmentsSLE{Amendments: [][32]byte{amendment.FeatureDID}})
	startup := replayAdmissionLedger(t, 257, [32]byte{1}, [32]byte{}, initial, shamap.New(shamap.TypeTransaction))
	unsupported := [32]byte{0xab}
	enabled := &pseudo.AmendmentsSLE{Amendments: [][32]byte{unsupported}}
	state := amendmentState(t, enabled)
	hashes := make([][32]byte, 256)
	hashes[254], hashes[255] = [32]byte{2}, [32]byte{3}
	key := keylet.LedgerHashes().Key
	require.NoError(t, skiplist.Write(state, key, nil, hashes, 258))
	store := backend.NewMemory()
	require.NoError(t, state.StoreDirty(func(entries []shamap.FlushEntry) error {
		entries = slices.DeleteFunc(entries, func(entry shamap.FlushEntry) bool {
			return bytes.HasSuffix(entry.Data, key[:])
		})
		return store.StoreBatch(t.Context(), entries)
	}))
	tip := replayAdmissionLedger(t, 259, [32]byte{4}, hashes[255], state, shamap.New(shamap.TypeTransaction))
	tip.SetStateMapFamily(store)
	release := tip.PrepareCleanResidencyRelease(store)
	require.NotNil(t, release)
	release()
	_, _, err := tip.HashOfSeqContext(t.Context(), startup.Sequence())
	require.ErrorIs(t, err, shamap.ErrNodeNotInStore)

	nextState := amendmentState(t, enabled)
	hashes[253], hashes[254], hashes[255] = [32]byte{2}, tip.ParentHash(), tip.Hash()
	require.NoError(t, skiplist.Write(nextState, key, nil, hashes, 259))
	next := replayAdmissionLedger(t, 260, [32]byte{5}, tip.Hash(), nextState, shamap.New(shamap.TypeTransaction))
	svc := provisionalAmendmentService(t, startup, tip, next)
	var blocks []bool
	svc.SetOnAmendmentBlocked(func(activation bool) {
		require.Same(t, tip, svc.GetValidatedLedger())
		blocks = append(blocks, activation)
	})
	require.False(t, svc.IsAmendmentBlocked())
	svc.SetValidatedLedger(tip.Sequence(), tip.Hash())
	require.Same(t, tip, svc.GetValidatedLedger())
	require.True(t, svc.Table().IsEnabled(amendment.FeatureDID))
	require.True(t, svc.Table().IsEnabled(unsupported))
	require.True(t, svc.IsAmendmentBlocked())
	svc.SetValidatedLedger(next.Sequence(), next.Hash())
	require.Same(t, next, svc.GetValidatedLedger())
	require.False(t, svc.Table().IsEnabled(amendment.FeatureDID))
	require.True(t, svc.Table().IsEnabled(unsupported))
	require.True(t, svc.IsAmendmentBlocked())
	require.Equal(t, []bool{false}, blocks)
}

func TestAmendmentResyncRetriesWithinWindow(t *testing.T) {
	id := [32]byte{0xab}
	state := amendmentState(t, &pseudo.AmendmentsSLE{
		Amendments: [][32]byte{amendment.FeatureDID},
		Majorities: []pseudo.MajorityEntry{{Amendment: id, CloseTime: 123}},
	})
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
	_, err := first.Read(keylet.Amendments())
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

	initial := amendmentState(t, &pseudo.AmendmentsSLE{Amendments: [][32]byte{id}})
	startup := replayAdmissionLedger(t, 257, [32]byte{3}, [32]byte{}, initial, shamap.New(shamap.TypeTransaction))
	svc = provisionalAmendmentService(t, startup, first, next)
	svc.SetValidatedLedger(first.Sequence(), first.Hash())
	require.Same(t, first, svc.GetValidatedLedger())
	require.True(t, svc.IsAmendmentBlocked())
	require.True(t, svc.Table().IsEnabled(id))
	require.True(t, svc.Table().NeedValidatedLedger(258))
	svc.SetValidatedLedger(next.Sequence(), next.Hash())
	require.Same(t, next, svc.GetValidatedLedger())
	require.False(t, svc.IsAmendmentBlocked())
	require.False(t, svc.Table().IsEnabled(id))
	require.True(t, svc.Table().IsEnabled(amendment.FeatureDID))
	require.False(t, svc.Table().NeedValidatedLedger(258))
}

func TestDelayedAmendmentReadCannotOverwriteNewerValidation(t *testing.T) {
	id := [32]byte{0xbc}
	initial := amendmentState(t, &pseudo.AmendmentsSLE{Amendments: [][32]byte{id}})
	startup := replayAdmissionLedger(t, 512, [32]byte{1}, [32]byte{}, initial, shamap.New(shamap.TypeTransaction))
	state := amendmentState(t, &pseudo.AmendmentsSLE{
		Majorities: []pseudo.MajorityEntry{{Amendment: id, CloseTime: 123}},
	})
	family := &acceptanceBlockingFamily{
		Family: backend.NewMemory(), entered: make(chan struct{}), release: make(chan struct{}),
	}
	require.NoError(t, state.StoreDirty(func(entries []shamap.FlushEntry) error {
		return family.StoreBatch(t.Context(), entries)
	}))
	replacement := replayAdmissionLedger(t, 512, [32]byte{2}, [32]byte{}, state, shamap.New(shamap.TypeTransaction))
	replacement.SetStateMapFamily(family)
	release := replacement.PrepareCleanResidencyRelease(family)
	require.NotNil(t, release)
	release()
	childState := amendmentState(t, &pseudo.AmendmentsSLE{Amendments: [][32]byte{amendment.FeatureAMM}})
	child := replayAdmissionLedger(t, 513, [32]byte{3}, replacement.Hash(), childState, shamap.New(shamap.TypeTransaction))
	svc := provisionalAmendmentService(t, startup, replacement, child)
	defer family.unblock()
	family.armed.Store(true)
	validate := func(l *ledger.Ledger) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			svc.SetValidatedLedger(l.Sequence(), l.Hash())
			close(done)
		}()
		return done
	}
	older := validate(replacement)
	select {
	case <-family.entered:
	case <-time.After(progressTimeout):
		t.Fatal("replacement did not reach the amendment read")
	}
	require.True(t, svc.IsAmendmentBlocked())
	require.True(t, svc.Table().IsEnabled(id))
	select {
	case <-validate(child):
	case <-time.After(progressTimeout):
		t.Fatal("the stalled amendment read blocked the child validation")
	}
	family.unblock()
	select {
	case <-older:
	case <-time.After(progressTimeout):
		t.Fatal("the older validation did not finish")
	}
	require.Same(t, child, svc.GetValidatedLedger())
	require.False(t, svc.IsAmendmentBlocked())
	require.True(t, svc.Table().IsEnabled(amendment.FeatureAMM))
	_, projected := svc.Table().FirstUnsupportedExpected()
	require.False(t, projected)
	_, retained := svc.Table().EntryName(id)
	require.False(t, retained)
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
