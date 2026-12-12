package list_test

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/stretchr/testify/require"
)

func TestAggregator_AcceptedRevocationIsSavedAtOnce(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := manifest.OpenSQLiteStore(ctx, dir)
	require.NoError(t, err)
	adder, ok := store.(manifest.PublisherAdder)
	require.True(t, ok)

	pub := newPublisher(t, 0xa1, 0xa2)
	var saved int
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		SaveRevocation: func(raw []byte) error {
			saved++
			return adder.AddPublisher(ctx, raw)
		},
		Clock: fixedClock(),
	})
	require.NoError(t, err)

	revocation := buildRevocation(t, pub.masterPub, pub.masterPriv)
	wire := []byte(base64.StdEncoding.EncodeToString(revocation))
	for range 2 {
		disposition, _, _ := agg.ApplyList(wire, []byte("ignored"), []byte("ignored"), 1, "test://")
		require.Equal(t, list.Untrusted, disposition)
	}
	require.Equal(t, 1, saved, "a stale revocation is not saved again")

	// No clean stop: the store is closed without Replace, as after a crash.
	require.NoError(t, store.Close())
	reopened, err := manifest.OpenSQLiteStore(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	stored, err := reopened.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, [][]byte{revocation}, stored.Publishers)

	restored := manifest.NewCache()
	parsed, err := manifest.Deserialize(stored.Publishers[0])
	require.NoError(t, err)
	require.Equal(t, manifest.Accepted, restored.ApplyManifest(parsed, manifest.Uncapped))
	require.True(t, restored.Revoked(pub.masterPub))
}
