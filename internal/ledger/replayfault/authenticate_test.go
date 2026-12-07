package replayfault

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthenticateMarksOnlyMatchingFaultDurably(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	store, err := Open(path)
	require.NoError(t, err)
	target := [32]byte{0x42}
	require.NoError(t, recordTestFault(store, Fault{Class: ExecutionDisagreement, TargetHash: target, Sequence: 42}))
	stale := store.Snapshot()

	require.NoError(t, store.Authenticate(42, [32]byte{0x43}))
	require.NoError(t, store.Authenticate(41, target))
	require.False(t, store.Snapshot().Authenticated)

	require.NoError(t, store.Authenticate(42, target))
	require.True(t, store.Snapshot().Authenticated)
	require.True(t, store.Status().Fault.Authenticated)

	require.NoError(t, store.Update(stale.ID, *stale))
	require.True(t, store.Snapshot().Authenticated, "a stale update must not revoke authentication")

	reopened, err := Open(path)
	require.NoError(t, err)
	require.True(t, reopened.Snapshot().Authenticated)
}

func TestAuthenticateBeforeOrDuringReplayAuthenticatesFault(t *testing.T) {
	target := [32]byte{0x42}
	fault := Fault{Class: ExecutionDisagreement, TargetHash: target, Sequence: 42}

	before, err := Open("")
	require.NoError(t, err)
	require.NoError(t, before.Authenticate(42, target))
	require.NoError(t, recordTestFault(before, fault))
	require.True(t, before.Snapshot().Authenticated)

	during, err := Open("")
	require.NoError(t, err)
	id, err := during.BeginReplay(fault)
	require.NoError(t, err)
	require.NoError(t, during.Authenticate(42, target))
	require.NoError(t, during.FailReplay(id, fault))
	require.True(t, during.Snapshot().Authenticated)
}

func TestAuthenticatePersistsPendingReplayIntent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	store, err := Open(path)
	require.NoError(t, err)
	target := [32]byte{0x42}
	id, err := store.BeginReplay(Fault{TargetHash: target, Sequence: 42})
	require.NoError(t, err)
	require.NoError(t, store.Authenticate(42, target))

	restarted, err := Open(path)
	require.NoError(t, err)
	require.True(t, restarted.Blocked())
	require.Equal(t, id, restarted.Snapshot().ID)
	require.True(t, restarted.Snapshot().Authenticated)
}

func TestAuthenticateDuringBeginJournalWritePersistsPendingProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	store, err := Open(path)
	require.NoError(t, err)
	target := [32]byte{0x42}
	block, restore := installBlockedJournalHook(t, writeHook, 1)
	running := startBlockedJournalOperation(t, block, restore, func() error {
		_, err := store.BeginReplay(Fault{TargetHash: target, Sequence: 42})
		return err
	})
	waitForSignal(t, block.entered)

	authenticated := make(chan error, 1)
	go func() { authenticated <- store.Authenticate(42, target) }()
	select {
	case err := <-authenticated:
		t.Fatalf("Authenticate returned while BeginReplay journal write was blocked: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	block.unblock()
	require.NoError(t, waitForResult(t, running.result))
	require.NoError(t, waitForResult(t, authenticated))
	restarted, err := Open(path)
	require.NoError(t, err)
	require.True(t, restarted.Snapshot().Authenticated)
}

func TestAuthenticateRetriesAfterJournalFailureOnNextNotification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	store, err := Open(path)
	require.NoError(t, err)
	target := [32]byte{0x42}
	require.NoError(t, recordTestFault(store, Fault{TargetHash: target, Sequence: 42}))

	journalErr := errors.New("injected authentication journal failure")
	restore := installJournalError(t, writeHook, 1, journalErr)
	require.ErrorIs(t, store.Authenticate(42, target), journalErr)
	restore()
	require.True(t, store.Snapshot().Authenticated)

	// The validation tracker emits each (sequence, hash) notification once, so
	// an unrelated later quorum must retry the exact pending proof.
	require.NoError(t, store.Authenticate(43, [32]byte{0x43}))
	restarted, err := Open(path)
	require.NoError(t, err)
	require.True(t, restarted.Snapshot().Authenticated)

	pendingPath := filepath.Join(t.TempDir(), "pending-fault.json")
	pending, err := Open(pendingPath)
	require.NoError(t, err)
	pendingID, err := pending.BeginReplay(Fault{TargetHash: target, Sequence: 42})
	require.NoError(t, err)
	restorePending := installJournalError(t, writeHook, 1, journalErr)
	require.ErrorIs(t, pending.Authenticate(42, target), journalErr)
	restorePending()
	require.NoError(t, pending.CompleteReplay(pendingID))
	require.False(t, pending.Blocked())
	require.Nil(t, pending.Status().PersistenceError)
	require.Nil(t, pending.Snapshot())
}

func TestAuthenticateDoesNotEvictNewerQuorumOnOutOfOrderNotification(t *testing.T) {
	store, err := Open("")
	require.NoError(t, err)
	newerSeq := uint32(quorumWindow + 42)
	newerHash := [32]byte{0x42}
	require.NoError(t, store.Authenticate(newerSeq, newerHash))
	require.NoError(t, store.Authenticate(42, [32]byte{0x43}))
	require.NoError(t, recordTestFault(store, Fault{TargetHash: newerHash, Sequence: newerSeq}))
	require.True(t, store.Snapshot().Authenticated)
}

func TestAuthenticateQuorumWindowIsBounded(t *testing.T) {
	store, err := Open("")
	require.NoError(t, err)
	target := [32]byte{0x42}
	require.NoError(t, store.Authenticate(42, target))
	require.NoError(t, store.Authenticate(42+quorumWindow, [32]byte{0x43}))
	require.NoError(t, recordTestFault(store, Fault{TargetHash: target, Sequence: 42}))
	require.False(t, store.Snapshot().Authenticated)
}

func TestAuthenticateRetainsDistinctQuorumHashesAtSameSequence(t *testing.T) {
	store, err := Open("")
	require.NoError(t, err)
	target := [32]byte{0x42}
	require.NoError(t, store.Authenticate(42, target))
	require.NoError(t, store.Authenticate(42, [32]byte{0x43}))
	require.NoError(t, recordTestFault(store, Fault{Sequence: 42, TargetHash: target}))
	require.True(t, store.Snapshot().Authenticated)
}

func TestAuthenticateDoesNotInvalidateRecoveryInFlight(t *testing.T) {
	store, err := Open("")
	require.NoError(t, err)
	target := [32]byte{0x42}
	require.NoError(t, recordTestFault(store, Fault{TargetHash: target, Sequence: 42}))
	id := store.Snapshot().ID
	require.NoError(t, store.Revalidate(context.Background(), id, func(context.Context, Fault) error {
		return store.Authenticate(42, target)
	}))
	require.False(t, store.Blocked())
}
