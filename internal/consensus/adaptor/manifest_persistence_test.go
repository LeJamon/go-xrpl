package adaptor

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/stretchr/testify/require"
)

type recordingManifestStore struct {
	stored     manifest.StoredManifests
	events     []string
	replaceErr error
	closeErr   error
	onReplace  func()
}

func (s *recordingManifestStore) Load(context.Context) (manifest.StoredManifests, error) {
	return manifest.StoredManifests{}, nil
}

func (s *recordingManifestStore) Add(context.Context, manifest.StoredManifests) error {
	s.events = append(s.events, "add")
	return nil
}

func (s *recordingManifestStore) Replace(_ context.Context, stored manifest.StoredManifests) error {
	s.events = append(s.events, "replace")
	if s.onReplace != nil {
		s.onReplace()
	}
	s.stored = stored
	return s.replaceErr
}

func (s *recordingManifestStore) Close() error {
	s.events = append(s.events, "close")
	return s.closeErr
}

func TestComponentsStopPersistsRoleFilteredManifestsAndReportsFailures(t *testing.T) {
	validatorCache := manifest.NewCache()
	publisherCache := manifest.NewCache()

	_ = applyTokenManifest(t, validatorCache, 0x41, 0x42, 1)
	validatorRevocation := revokedManifest(t, 0x43)
	require.Equal(t, manifest.Accepted, validatorCache.ApplyManifest(validatorRevocation, manifest.Uncapped))
	require.Equal(t, manifest.Accepted, validatorCache.ApplyManifest(revokedManifest(t, 0x49), manifest.Uncapped))
	listed := validatorRevocation.MasterKey()
	a := New(Config{
		Validators:          []consensus.NodeID{consensus.CalcNodeID(listed)},
		ValidatorMasterKeys: [][33]byte{listed},
		ValidatorManifests:  validatorCache,
	})
	require.False(t, a.IsTrusted(consensus.CalcNodeID(listed)))

	configured := applyTokenManifest(t, publisherCache, 0x44, 0x45, 1)
	_ = applyTokenManifest(t, publisherCache, 0x46, 0x47, 1)
	publisherRevocation := revokedManifest(t, 0x48)
	require.Equal(t, manifest.Accepted, publisherCache.ApplyManifest(publisherRevocation, manifest.Uncapped))
	require.Equal(t, manifest.Accepted, publisherCache.ApplyManifest(revokedManifest(t, 0x4a), manifest.Uncapped))

	saveErr := errors.New("save failed")
	closeErr := errors.New("close failed")
	engineStopped := false
	store := &recordingManifestStore{
		replaceErr: saveErr,
		closeErr:   closeErr,
		onReplace: func() {
			require.True(t, engineStopped, "manifest snapshot ran before the engine stopped")
		},
	}
	engine := &mockEngine{stop: func() error {
		engineStopped = true
		return nil
	}}
	components := &Components{
		Adaptor:                 a,
		Engine:                  engine,
		ValidatorManifests:      validatorCache,
		PublisherManifests:      publisherCache,
		configuredPublisherKeys: [][33]byte{configured, publisherRevocation.MasterKey()},
		manifestStore:           store,
	}

	err := components.Stop()
	require.ErrorIs(t, err, saveErr)
	require.ErrorIs(t, err, closeErr)
	require.Equal(t, []string{"replace", "close"}, store.events)
	require.Equal(t, [][]byte{validatorRevocation.Serialized()}, store.stored.Validators)
	require.ElementsMatch(t, components.configuredPublisherKeys, manifestMasters(t, store.stored.Publishers))

	require.ErrorIs(t, components.Stop(), saveErr)
	require.Equal(t, []string{"replace", "close"}, store.events)
}

func TestAcceptedManifestOfListedValidatorIsSavedAtOnce(t *testing.T) {
	const listedSeed = 0x43
	revocation := revokedManifest(t, listedSeed)
	master := revocation.MasterKey()
	encoded, err := addresscodec.EncodeNodePublicKey(master[:])
	require.NoError(t, err)
	cfg := &config.Config{DatabasePath: t.TempDir()}
	cfg.Validators.Validators = []string{encoded}
	c, err := NewFromConfig(t.Context(), cfg, newTestService(t), nil, Resources{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Stop()) })

	savedWithoutStop := func() [][]byte {
		store, err := manifest.OpenSQLiteStore(t.Context(), cfg.LocalStateDir())
		require.NoError(t, err)
		defer store.Close()
		stored, err := store.Load(t.Context())
		require.NoError(t, err)
		require.Empty(t, stored.Publishers)
		return stored.Validators
	}

	unlisted := buildWireManifest(t, 1, 0x51, 0x52)
	first := buildWireManifest(t, 1, listedSeed, 0x44)
	rotation := buildWireManifest(t, 2, listedSeed, 0x45)
	require.True(t, c.Router.handleManifests(manifestMessage(t, 7, unlisted, first)))
	require.Equal(t, [][]byte{first}, savedWithoutStop())
	require.True(t, c.Router.handleManifests(manifestMessage(t, 7, rotation, first)))
	require.Equal(t, [][]byte{first, rotation}, savedWithoutStop())
	require.True(t, c.Router.handleManifests(manifestMessage(t, 7, revocation.Serialized())))

	saved := savedWithoutStop()
	require.Equal(t, [][]byte{first, rotation, revocation.Serialized()}, saved)
	restored := manifest.NewCache()
	restoreManifests("validator", restored, saved)
	require.True(t, restored.Revoked(master))
}

func TestRestoreManifestsRejectsInvalidRowsAndKeepsRevocation(t *testing.T) {
	revocation := revokedManifest(t, 0x49)
	cache := manifest.NewCache()
	restoreManifests("validator", cache, [][]byte{{0xff}, revocation.Serialized()})
	require.True(t, cache.Revoked(revocation.MasterKey()))
}

func TestSeedLocalManifestToleratesPersistedKeyCollisions(t *testing.T) {
	tests := []struct {
		name      string
		persisted []byte
		local     []byte
		want      manifest.Disposition
	}{
		{
			name:      "master already used as signing key",
			persisted: buildWireManifest(t, 1, 0x51, 0x52),
			local:     buildWireManifest(t, 1, 0x52, 0x53),
			want:      manifest.BadMasterKey,
		},
		{
			name:      "signing key already used",
			persisted: buildWireManifest(t, 1, 0x54, 0x55),
			local:     buildWireManifest(t, 1, 0x56, 0x55),
			want:      manifest.BadEphemeralKey,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			persisted, err := manifest.Deserialize(test.persisted)
			require.NoError(t, err)
			local, err := manifest.Deserialize(test.local)
			require.NoError(t, err)

			cache := manifest.NewCache()
			require.Equal(t, manifest.Accepted, cache.ApplyManifest(persisted, manifest.Uncapped))
			require.Equal(t, test.want, cache.ApplyManifest(local, manifest.Uncapped))
			require.NoError(t, seedLocalManifest(cache, local))
		})
	}

	invalidWire := buildWireManifest(t, 1, 0x57, 0x58)
	invalidWire[len(invalidWire)-1] ^= 1
	invalid, err := manifest.Deserialize(invalidWire)
	require.NoError(t, err)
	require.ErrorContains(t, seedLocalManifest(manifest.NewCache(), invalid), "disposition=invalid")
}

func TestNewFromConfigFailsWhenManifestStoreCannotLoad(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "manifests.db"))
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE ValidatorManifests (WrongColumn BLOB NOT NULL)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	components, err := NewFromConfig(context.Background(), &config.Config{DatabasePath: dir}, nil, nil, Resources{})
	require.Nil(t, components)
	require.ErrorContains(t, err, "load manifest store")
	require.ErrorContains(t, err, "RawData")
}

func TestNewFromConfigRejectsInvalidManifestCacheLimit(t *testing.T) {
	value := 49
	components, err := NewFromConfig(context.Background(), &config.Config{
		DatabasePath: t.TempDir(),
		Overlay:      config.OverlayConfig{MaxUntrustedCount: &value},
	}, nil, nil, Resources{})
	require.Nil(t, components)
	require.ErrorContains(t, err, "validate overlay config")
	require.ErrorContains(t, err, "max_untrusted_count")
}

func applyTokenManifest(t *testing.T, cache *manifest.Cache, masterSeed, signingSeed byte, sequence uint32) [33]byte {
	t.Helper()
	fixture := newTokenFixtureWithSeeds(t, masterSeed, signingSeed, sequence)
	identity, err := newValidatorIdentityFromToken(fixture.tokenBlock)
	require.NoError(t, err)
	require.Equal(t, manifest.Accepted, cache.ApplyManifest(identity.Manifest, manifest.Uncapped))
	return identity.MasterKey
}

func revokedManifest(t *testing.T, seed byte) *manifest.Manifest {
	t.Helper()
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	public := private.Public().(ed25519.PublicKey)
	master := append([]byte{0xed}, public...)
	fields := map[string]any{
		"PublicKey": hex.EncodeToString(master),
		"Sequence":  manifest.RevokedSequence,
	}
	fields["MasterSignature"] = hex.EncodeToString(ed25519.Sign(private, manifestSigningPreimage(t, fields)))
	wireHex, err := binarycodec.Encode(fields)
	require.NoError(t, err)
	wire, err := hex.DecodeString(wireHex)
	require.NoError(t, err)
	parsed, err := manifest.Deserialize(wire)
	require.NoError(t, err)
	return parsed
}

func manifestMasters(t *testing.T, rows [][]byte) [][33]byte {
	t.Helper()
	out := make([][33]byte, 0, len(rows))
	for _, row := range rows {
		parsed, err := manifest.Deserialize(row)
		require.NoError(t, err)
		out = append(out, parsed.MasterKey())
	}
	return out
}
