package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/stretchr/testify/require"
)

func validatorsWithRevocable(t *testing.T, others byte) (*manifest.Manifest, []consensus.NodeID, [][33]byte) {
	t.Helper()
	revocation := revokedManifest(t, 0x43)
	masters := make([][33]byte, 1, 1+int(others))
	masters[0] = revocation.MasterKey()
	for i := range others {
		masters = append(masters, [33]byte{0xED, i + 1})
	}
	nodes := make([]consensus.NodeID, len(masters))
	for i, master := range masters {
		nodes[i] = consensus.CalcNodeID(master)
	}
	return revocation, nodes, masters
}

func TestRevokedValidatorLeavesTrustedSetAtUNLRefresh(t *testing.T) {
	revocation, nodes, masters := validatorsWithRevocable(t, 5)
	cache := manifest.NewCache()
	a := New(Config{ValidatorManifests: cache, Validators: nodes, ValidatorMasterKeys: masters})
	published := 0
	a.OnTrustSettled(func() { published++ })
	published = 0

	a.RefreshUNLState()
	require.Zero(t, published, "an unchanged set is not published")
	require.Equal(t, 5, a.GetQuorum())

	require.Equal(t, manifest.Accepted, cache.ApplyManifest(revocation, manifest.Uncapped))
	require.True(t, a.IsTrusted(nodes[0]), "trust ends at the next refresh, not at manifest intake")
	a.RefreshUNLState()
	require.Equal(t, 1, published)

	require.Equal(t, masters[1:], a.GetTrustedMasterKeys())
	require.Equal(t, nodes[1:], a.GetTrustedValidators())
	require.Equal(t, 4, a.GetQuorum())
	require.False(t, a.IsTrusted(nodes[0]))
	require.True(t, a.IsListed(nodes[0]))
	listed, trusted := a.GetListedAndTrustedMasterKeys()
	require.Equal(t, masters, listed)
	require.Equal(t, masters[1:], trusted)
	require.False(t, a.IsUNLBlocked())
}

func TestListedAndTrustedMasterKeysDuringReload(t *testing.T) {
	publisher := [33]byte{0xed, 0x03}
	a := New(Config{})
	c := &Components{Adaptor: a}
	c.updatePublisherTrust(nil, nil, [][33]byte{publisher})
	keys := [][33]byte{{0xed, 0x01}, {0xed, 0x02}}
	set := func(i int) {
		key := keys[i%len(keys)]
		c.ReloadStaticValidators([]consensus.NodeID{consensus.CalcNodeID(key)}, [][33]byte{key})
	}
	set(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 500 {
			set(i)
		}
	}()
	defer func() { <-done }()
	for range 500 {
		listed, trusted := a.GetListedAndTrustedMasterKeys()
		require.Len(t, trusted, 1)
		require.Equal(t, [][33]byte{trusted[0], publisher}, listed)
	}
}

func TestRevokedValidatorIsNeverAddedToTrustedSet(t *testing.T) {
	revocation, nodes, masters := validatorsWithRevocable(t, 5)
	cache := manifest.NewCache()
	require.Equal(t, manifest.Accepted, cache.ApplyManifest(revocation, manifest.Uncapped))

	check := func(t *testing.T, a *Adaptor) {
		t.Helper()
		trusted, quorum := a.GetTrustedValidatorsAndQuorum()
		require.ElementsMatch(t, nodes[1:], trusted)
		require.Equal(t, 4, quorum)
	}
	t.Run("at startup", func(t *testing.T) {
		check(t, New(Config{ValidatorManifests: cache, Validators: nodes, ValidatorMasterKeys: masters}))
	})
	t.Run("static reload", func(t *testing.T) {
		c := &Components{Adaptor: New(Config{ValidatorManifests: cache})}
		c.ReloadStaticValidators(nodes, masters)
		check(t, c.Adaptor)
	})
	t.Run("publisher update", func(t *testing.T) {
		c := &Components{Adaptor: New(Config{ValidatorManifests: cache})}
		c.updatePublisherTrust(nodes, masters, masters)
		check(t, c.Adaptor)
	})
}

func TestUNLIsBlockedWhileEveryValidatorIsRevoked(t *testing.T) {
	revocation, nodes, masters := validatorsWithRevocable(t, 0)
	cache := manifest.NewCache()
	a := New(Config{ValidatorManifests: cache, Validators: nodes, ValidatorMasterKeys: masters})
	a.SetOperatingMode(consensus.OpModeFull)
	require.False(t, a.IsUNLBlocked())

	require.Equal(t, manifest.Accepted, cache.ApplyManifest(revocation, manifest.Uncapped))
	a.SetTrustedValidators(nodes, masters)
	require.True(t, a.IsUNLBlocked())
	require.Zero(t, a.GetQuorum())
	require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
	require.True(t, New(Config{ValidatorManifests: cache, Validators: nodes, ValidatorMasterKeys: masters}).IsUNLBlocked())

	replacement := [33]byte{0xED, 0x01}
	a.SetTrustedValidators([]consensus.NodeID{consensus.CalcNodeID(replacement)}, [][33]byte{replacement})
	require.False(t, a.IsUNLBlocked())
	require.Equal(t, 1, a.GetQuorum())
}
