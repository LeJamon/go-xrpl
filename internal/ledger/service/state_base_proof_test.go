package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/stretchr/testify/require"
)

func closeAmendmentVote(t *testing.T, svc *Service, votes int, majority bool) *ledger.Ledger {
	t.Helper()
	id := amendment.FeatureFixBatchV1_2
	parent := svc.GetClosedLedger()
	in := amendmentvote.Inputs{
		UpcomingSeq:        parent.Sequence() + 1,
		TrustedValidations: 1,
		Votes:              map[[32]byte]int{id: votes},
		Stances:            map[[32]byte]amendmentvote.Stance{id: amendmentvote.VoteUp},
	}
	if majority {
		in.Majority = map[[32]byte]time.Time{id: parent.ParentCloseTime()}
	}
	blobs, err := amendmentvote.DoVoting(in)
	require.NoError(t, err)
	at := parent.CloseTime().Add(10 * time.Second)
	seq, err := svc.AcceptConsensusResult(t.Context(), parent, blobs, nil, at, true)
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	require.EqualValues(t, len(blobs), closed.TxCount())
	svc.SetValidatedLedgerAt(seq, closed.Hash(), at)
	svc.FlushPersists()
	require.Equal(t, closed.Hash(), svc.GetValidatedLedger().Hash())
	require.Eventually(t, func() bool {
		info := svc.GetServerInfo()
		return info.HavePublished && info.PublishedLedgerSeq == seq
	}, progressTimeout, time.Millisecond)
	return closed
}

func TestValidatedStateBaseLastMajorityLoss(t *testing.T) {
	all.RegisterAll()
	for _, restore := range []bool{false, true} {
		name := "resident only"
		if restore {
			name = "majority regained"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := newTestNodeStore(t, 100_000)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			svc := newFastLoadCheckpointService(t, db, newTestRepositories(t, ctx), true)
			svc.config.LedgerCacheSize = 1
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			svc.StopStateBaseRecertification()
			first := svc.GetClosedLedger().Sequence()

			closeLedger := func(votes int, majority bool) *ledger.Ledger {
				t.Helper()
				closed := closeAmendmentVote(t, svc, votes, majority)
				seq := closed.Sequence()
				info := svc.GetServerInfo()
				require.Equal(t, formatRange(first, seq), info.CompleteLedgers)
				require.True(t, info.HaveValidatedRange)
				require.Equal(t, first, info.ValidatedRangeMin)
				require.Equal(t, seq, info.ValidatedRangeMax)
				failures, _ := svc.ValidatedPersistFailures()
				require.Zero(t, failures)
				return closed
			}

			parent := closeLedger(1, false)
			require.NoError(t, svc.recertifyValidatedStateBase(ctx))
			cert, found := svc.currentValidatedStateBaseProof()
			require.True(t, found)
			require.Equal(t, parent.Hash(), cert.ledgerHash)
			for _, majority := range []bool{true, false} {
				child := closeLedger(0, majority)
				data, err := child.Read(keylet.Amendments())
				require.NoError(t, err)
				require.Equal(t, []byte{0x11, 0, 0x66, 0x22, 0, 0, 0, 0}, data)
				_, err = svc.loadStoredLedgerByHash(ctx, child.Hash())
				require.ErrorIs(t, err, shamap.ErrInvalidNodeData)
				require.False(t, svc.HasCompleteLedgerHash(child.Sequence(), child.Hash()))
				require.False(t, svc.lookupReplayProof(child.Header(), cert.nodeStoreFingerprint, false))
				proof, found := svc.currentValidatedStateBaseProof()
				require.True(t, found)
				require.Equal(t, cert, proof)
				_, release, available, err := svc.AcquireValidatedStateBase(ctx)
				require.NoError(t, err)
				require.False(t, available)
				require.Nil(t, release)
			}
			loss := parent.Sequence() + 1
			require.Nil(t, svc.historyComponent.ledgerBySequence(loss))
			require.False(t, svc.HasCompleteLedger(loss))
			missing, ok := svc.NewestMissingLedger(loss + 2)
			require.True(t, ok)
			require.Equal(t, first-1, missing)
			_, _, err := svc.PrepareStateRetention(ctx, parent.Sequence(), nil)
			require.ErrorContains(t, err, "requires resident state")
			require.False(t, svc.ReplayBlocked())

			if restore {
				recovered := closeLedger(1, false)
				require.NoError(t, svc.recertifyValidatedStateBase(ctx))
				root, release, available, err := svc.AcquireValidatedStateBase(ctx)
				require.NoError(t, err)
				require.True(t, available)
				release()
				require.Equal(t, recovered.Header().AccountHash, root)
				cold, err := svc.loadStoredLedgerByHash(ctx, recovered.Hash())
				require.NoError(t, err)
				require.Equal(t, recovered.Hash(), cold.Hash())
				require.Nil(t, svc.historyComponent.ledgerBySequence(recovered.Sequence()-1))
				seq, guard, err := svc.PrepareStateRetention(ctx, parent.Sequence(), nil)
				require.NoError(t, err)
				require.Equal(t, recovered.Sequence(), seq)
				unlock, err := guard(ctx)
				require.NoError(t, err)
				unlock()
			}
			svc.Stop()
			prepared, err := svc.PrepareFastLoadCheckpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, restore, prepared)
		})
	}
}

func newPendingStateBaseCandidate(t *testing.T) (*Service, *ledger.Ledger, []*ledger.Ledger) {
	t.Helper()
	ctx := t.Context()
	db := newTestNodeStore(t, 100_000)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tracked := &stateBaseLateTipDatabase{KVDatabase: db}
	repositories := newTestRepositories(t, ctx)
	writer := newFastLoadCheckpointService(t, tracked, repositories, true)
	require.NoError(t, writer.Start())
	persisted := make([]*ledger.Ledger, 0, 2)
	for range 2 {
		_, err := writer.AcceptLedger(ctx)
		require.NoError(t, err)
		persisted = append(persisted, writer.GetValidatedLedger())
	}
	writer.Stop()

	reader := newFastLoadCheckpointService(t, tracked, repositories, false)
	require.NoError(t, reader.Start())
	t.Cleanup(reader.Stop)
	current := reader.GetValidatedLedger()
	h := current.Header()
	h.LedgerIndex += 10
	h.ParentHash = current.Hash()
	h.Validated = false
	h.Hash = header.CalculateHash(h)
	stateMap, err := shamap.NewFromRootHashContext(ctx, shamap.TypeState, h.AccountHash, reader.shamapFamily)
	require.NoError(t, err)
	require.NoError(t, stateMap.StartSync())
	require.NoError(t, stateMap.FinishSyncContext(ctx))
	require.NoError(t, reader.StoreLedgerWithState(ctx, &h, stateMap, nil))
	reader.FlushPersists()
	candidate, err := reader.GetLedgerByHash(h.Hash)
	require.NoError(t, err)
	return reader, candidate, persisted
}

func TestValidatedStateBaseOlderPersistencePreservesNewerCandidate(t *testing.T) {
	for _, test := range []struct {
		name  string
		index int
	}{
		{name: "matching proof", index: 1},
		{name: "older mismatched proof", index: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, candidate, persisted := newPendingStateBaseCandidate(t)
			proofBefore, found := svc.currentValidatedStateBaseProof()
			require.True(t, found)
			require.NoError(t, svc.persistValidatedLedger(t.Context(), persisted[test.index], true))
			proofAfter, found := svc.currentValidatedStateBaseProof()
			require.True(t, found)
			require.Equal(t, proofBefore, proofAfter)
			pending, found := svc.currentValidatedStateBaseCandidate()
			require.True(t, found)
			require.Equal(t, candidate.Hash(), pending.ledgerHash)

			require.NoError(t, svc.SwitchToPreferredLedger(candidate))
			svc.SetValidatedLedgerAt(candidate.Sequence(), candidate.Hash(), time.Time{})
			svc.FlushPersists()
			root, release, available, err := svc.AcquireValidatedStateBase(t.Context())
			require.NoError(t, err)
			require.True(t, available)
			defer release()
			require.Equal(t, candidate.Header().AccountHash, root)
			_, found = svc.currentValidatedStateBaseCandidate()
			require.False(t, found)
		})
	}
}

func TestValidatedStateBaseSameSequencePersistencePreservesAlternateCandidate(t *testing.T) {
	for _, matchingProof := range []bool{true, false} {
		name := "mismatched proof"
		if matchingProof {
			name = "matching proof"
		}
		t.Run(name, func(t *testing.T) {
			svc, candidate, _ := newPendingStateBaseCandidate(t)
			h := candidate.Header()
			h.CloseFlags ^= header.LCFNoConsensusTime
			h.Hash = header.CalculateHash(h)
			stateMap, err := candidate.StateMapSnapshot()
			require.NoError(t, err)
			txMap, err := candidate.TxMapSnapshot()
			require.NoError(t, err)
			older, err := ledger.NewFromHeader(h, stateMap, txMap, drops.Fees{})
			require.NoError(t, err)
			require.NoError(t, older.SetValidated())
			if matchingProof {
				proof, found := svc.currentValidatedStateBaseProof()
				require.True(t, found)
				svc.rememberValidatedStateBase(h, proof.nodeStoreFingerprint)
				svc.rememberValidatedStateBaseCandidate(candidate.Header())
			}
			require.NoError(t, svc.persistValidatedLedger(t.Context(), older, true))
			pending, found := svc.currentValidatedStateBaseCandidate()
			require.True(t, found)
			require.Equal(t, candidate.Hash(), pending.ledgerHash)

			require.NoError(t, svc.SwitchToPreferredLedger(candidate))
			svc.SetValidatedLedgerAt(candidate.Sequence(), candidate.Hash(), time.Time{})
			svc.FlushPersists()
			root, release, available, err := svc.AcquireValidatedStateBase(t.Context())
			require.NoError(t, err)
			require.True(t, available)
			defer release()
			require.Equal(t, candidate.Header().AccountHash, root)
		})
	}
}

func TestValidatedStateBaseTipOnlyPublicationPromotesCandidate(t *testing.T) {
	for _, relational := range []bool{true, false} {
		name := "with relational database"
		if !relational {
			name = "nodestore only"
		}
		t.Run(name, func(t *testing.T) {
			svc, candidate, _ := newPendingStateBaseCandidate(t)
			if !relational {
				svc.relationalDB = nil
			}
			require.NoError(t, candidate.SetValidated())
			require.NoError(t, svc.persistValidatedLedger(t.Context(), candidate, false))
			require.True(t, svc.hasDurableCompleteLedger(candidate))
			require.NoError(t, svc.SwitchToPreferredLedger(candidate))
			svc.SetValidatedLedgerAt(candidate.Sequence(), candidate.Hash(), time.Time{})
			svc.FlushPersists()
			root, release, available, err := svc.AcquireValidatedStateBase(t.Context())
			require.NoError(t, err)
			require.True(t, available)
			defer release()
			require.Equal(t, candidate.Header().AccountHash, root)
		})
	}
}

type stateBaseLateTipDatabase struct {
	*nodestore.KVDatabase
	beforeSync func()
	failTip    atomic.Bool
	failSync   atomic.Bool
}

func (d *stateBaseLateTipDatabase) Store(ctx context.Context, node *nodestore.Node) error {
	if node.Hash == validatedTipKey && d.failTip.Load() {
		return errInjectedPersist
	}
	return d.KVDatabase.Store(ctx, node)
}

func (d *stateBaseLateTipDatabase) Sync(ctx context.Context) error {
	if d.beforeSync != nil {
		callback := d.beforeSync
		d.beforeSync = nil
		callback()
	}
	if d.failSync.Load() {
		return errInjectedPersist
	}
	return d.KVDatabase.Sync(ctx)
}

func TestValidatedPersistCountsTipPublicationOutcomes(t *testing.T) {
	svc, candidate, _ := newPendingStateBaseCandidate(t)
	require.NoError(t, candidate.SetValidated())
	require.NoError(t, svc.persistValidatedLedger(t.Context(), candidate, false))
	db := svc.nodeStore.database().(*stateBaseLateTipDatabase)
	db.failTip.Store(true)

	svc.enqueuePersist(candidate)
	svc.FlushPersists()
	failures, last := svc.ValidatedPersistFailures()
	require.EqualValues(t, 1, failures)
	require.Equal(t, candidate.Sequence(), last)
	require.True(t, svc.hasDurableCompleteLedger(candidate))

	promoted := &persistJob{
		l:               candidate,
		validated:       true,
		completionToken: svc.beginValidatedPersistence(candidate.Sequence(), candidate.Hash()),
	}
	db.beforeSync = func() { promoted.updatesTip.Store(true) }
	svc.runPersistJob(promoted)
	failures, last = svc.ValidatedPersistFailures()
	require.EqualValues(t, 2, failures)
	require.Equal(t, candidate.Sequence(), last)
	require.True(t, svc.hasDurableCompleteLedger(candidate))

	db.failTip.Store(false)
	db.failSync.Store(true)
	for _, wantFailures := range []uint64{3, 4} {
		svc.enqueuePersist(candidate)
		svc.FlushPersists()
		failures, _ = svc.ValidatedPersistFailures()
		require.EqualValues(t, wantFailures, failures)
	}
	db.failSync.Store(false)
	svc.enqueuePersist(candidate)
	svc.FlushPersists()
	failures, _ = svc.ValidatedPersistFailures()
	require.Zero(t, failures)
}

func TestShutdownRetriesFailedTipForAlreadyIndexedLedger(t *testing.T) {
	db := &stateBaseLateTipDatabase{KVDatabase: newTestNodeStore(t, 10_000)}
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repositories := newTestRepositories(t, t.Context())
	svc := startPersistedTestService(t, db, repositories)
	db.failTip.Store(true)
	seq, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	require.True(t, svc.hasDurableCompleteLedger(svc.GetValidatedLedger()))
	requireLedgerIndexed(t, repositories, seq, true)
	before, err := db.Fetch(t.Context(), validatedTipKey)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.Less(t, before.LedgerSeq, seq)

	db.failTip.Store(false)
	svc.Stop()
	after, err := db.Fetch(t.Context(), validatedTipKey)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.Equal(t, seq, after.LedgerSeq)
}

func TestValidatedStateBaseLateTipPublicationPromotesCandidate(t *testing.T) {
	svc, candidate, _ := newPendingStateBaseCandidate(t)
	require.NoError(t, candidate.SetValidated())
	job := &persistJob{
		l:               candidate,
		validated:       true,
		completionToken: svc.beginValidatedPersistence(candidate.Sequence(), candidate.Hash()),
	}
	svc.nodeStore.database().(*stateBaseLateTipDatabase).beforeSync = func() { job.updatesTip.Store(true) }
	svc.runPersistJob(job)
	proof, found := svc.currentValidatedStateBaseProof()
	require.True(t, found)
	require.Equal(t, candidate.Sequence(), proof.sequence)
	require.Equal(t, candidate.Hash(), proof.ledgerHash)
	_, found = svc.currentValidatedStateBaseCandidate()
	require.False(t, found)
}

func TestValidatedStateBaseMissingProofRequestsRecertification(t *testing.T) {
	f := newStateBaseRecertificationFixture(t)
	f.svc.validatedStateBaseMu.Lock()
	f.svc.validatedStateBaseProof = nil
	epoch := f.svc.stateBaseMutationEpoch
	f.svc.validatedStateBaseMu.Unlock()
	require.Zero(t, epoch)

	_, release, available, err := f.svc.AcquireValidatedStateBase(t.Context())
	require.ErrorContains(t, err, "no matching completeness proof")
	require.False(t, available)
	require.Nil(t, release)
	require.Eventually(t, func() bool {
		proof, found := f.svc.currentValidatedStateBaseProof()
		return found && proof.ledgerHash == f.validated.Hash() &&
			f.svc.fastLoadCheckpointState.Load() == fastLoadCheckpointEligible
	}, progressTimeout, 5*time.Millisecond)
}

func TestValidatedStateBaseMismatchingProofRequestsRecertification(t *testing.T) {
	f := newStateBaseRecertificationFixture(t)
	fingerprint, err := f.db.DurableFingerprint(t.Context())
	require.NoError(t, err)
	alternateHeader := f.validated.Header()
	alternateHeader.CloseFlags ^= header.LCFNoConsensusTime
	alternateHeader.Hash = header.CalculateHash(alternateHeader)
	alternateProof, ok := newValidatedStateBaseProof(alternateHeader, fingerprint)
	require.True(t, ok)
	f.svc.validatedStateBaseMu.Lock()
	f.svc.validatedStateBaseProof = &alternateProof
	f.svc.validatedStateBaseMu.Unlock()

	_, release, available, err := f.svc.AcquireValidatedStateBase(t.Context())
	require.ErrorContains(t, err, "no matching completeness proof")
	require.False(t, available)
	require.Nil(t, release)
	require.Eventually(t, func() bool {
		proof, found := f.svc.currentValidatedStateBaseProof()
		return found && proof.ledgerHash == f.validated.Hash()
	}, progressTimeout, 5*time.Millisecond)
}

func TestValidatedStateBaseNonConsecutivePromotionRequestsRecertification(t *testing.T) {
	svc, _, _ := newPendingStateBaseCandidate(t)
	current := svc.GetValidatedLedger()
	require.NotNil(t, current)
	h := current.Header()
	h.LedgerIndex += 2
	h.ParentHash = current.Hash()
	h.Validated = false
	h.Hash = header.CalculateHash(h)
	stateMap, err := current.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := current.TxMapSnapshot()
	require.NoError(t, err)
	target, err := ledger.NewFromHeader(h, stateMap, txMap, drops.Fees{})
	require.NoError(t, err)
	require.NoError(t, target.SetValidated())

	svc.mu.Lock()
	svc.validatedLedger = target
	svc.mu.Unlock()
	require.NoError(t, svc.persistValidatedLedger(t.Context(), target, false))
	require.NoError(t, svc.persistValidatedTip(t.Context(), target))
	require.Zero(t, svc.stateBaseMutationEpoch)
	require.Eventually(t, func() bool {
		proof, found := svc.currentValidatedStateBaseProof()
		return found && proof.sequence == target.Sequence() && proof.ledgerHash == target.Hash()
	}, progressTimeout, 5*time.Millisecond)
}

func TestValidatedStateBaseConsecutivePromotionPreservesProof(t *testing.T) {
	svc, _, _ := newPendingStateBaseCandidate(t)
	current := svc.GetValidatedLedger()
	require.NotNil(t, current)
	h := current.Header()
	h.LedgerIndex++
	h.ParentHash = current.Hash()
	h.Validated = false
	h.Hash = header.CalculateHash(h)
	stateMap, err := current.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := current.TxMapSnapshot()
	require.NoError(t, err)
	target, err := ledger.NewFromHeader(h, stateMap, txMap, drops.Fees{})
	require.NoError(t, err)
	require.NoError(t, target.SetValidated())

	svc.mu.Lock()
	svc.validatedLedger = target
	svc.mu.Unlock()
	require.NoError(t, svc.persistValidatedLedger(t.Context(), target, false))
	require.NoError(t, svc.persistValidatedTip(t.Context(), target))
	proof, found := svc.currentValidatedStateBaseProof()
	require.True(t, found)
	require.Equal(t, target.Sequence(), proof.sequence)
	require.Equal(t, target.Hash(), proof.ledgerHash)
	svc.recertificationMu.Lock()
	recertificationStarted := svc.recertificationWake != nil
	svc.recertificationMu.Unlock()
	require.False(t, recertificationStarted)
}
