package replayfault

import (
	"context"
	"path/filepath"
	"testing"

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

func TestAuthenticateQuorumWindowIsBounded(t *testing.T) {
	store, err := Open("")
	require.NoError(t, err)
	target := [32]byte{0x42}
	require.NoError(t, store.Authenticate(42, target))
	require.NoError(t, store.Authenticate(42+quorumWindow, [32]byte{0x43}))
	require.NoError(t, recordTestFault(store, Fault{TargetHash: target, Sequence: 42}))
	require.False(t, store.Snapshot().Authenticated)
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
