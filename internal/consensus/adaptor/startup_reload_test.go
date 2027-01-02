package adaptor

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func TestComponentsValidateValidatorReload(t *testing.T) {
	var publisherA [33]byte
	publisherA[0] = 0xED
	var publisherB [33]byte
	publisherB[0] = 0x02

	staticOnly := &Components{}
	if err := staticOnly.ValidateValidatorReload(nil, nil, 0, 1); err != nil {
		t.Fatalf("static trust rejected: %v", err)
	}
	if err := staticOnly.ValidateValidatorReload(nil, nil, 0, 0); err == nil {
		t.Fatal("empty trust reload accepted")
	}

	published := &Components{
		configuredPublisherKeys:      [][33]byte{publisherA},
		configuredPublisherSites:     []string{"https://vl.example"},
		configuredPublisherThreshold: 1,
	}
	if err := published.ValidateValidatorReload([][33]byte{publisherA}, []string{"https://vl.example"}, 1, 0); err != nil {
		t.Fatalf("unchanged publisher trust rejected: %v", err)
	}
	if err := published.ValidateValidatorReload([][33]byte{publisherB}, []string{"https://vl.example"}, 1, 0); err == nil {
		t.Fatal("publisher key change accepted without restart")
	}
	if err := published.ValidateValidatorReload([][33]byte{publisherA}, []string{"https://other.example"}, 1, 0); err == nil {
		t.Fatal("publisher site change accepted without restart")
	}
	if err := published.ValidateValidatorReload([][33]byte{publisherA}, []string{"https://vl.example"}, 2, 0); err == nil {
		t.Fatal("publisher threshold change accepted without restart")
	}
}

func TestComponentsSerializesStaticAndPublisherTrustUpdates(t *testing.T) {
	masterKey := func(seed byte) [33]byte {
		var key [33]byte
		key[0] = 0xED
		key[32] = seed
		return key
	}

	oldPublisherMaster := masterKey(1)
	newPublisherMaster := masterKey(2)
	staticMaster := masterKey(3)
	oldPublisher := consensus.CalcNodeID(oldPublisherMaster)
	newPublisher := consensus.CalcNodeID(newPublisherMaster)
	staticValidator := consensus.CalcNodeID(staticMaster)

	a := New(Config{})
	c := &Components{Adaptor: a}
	c.updatePublisherTrust(
		[]consensus.NodeID{oldPublisher},
		[][33]byte{oldPublisherMaster},
		[][33]byte{oldPublisherMaster},
	)

	entered := make(chan struct{})
	release := make(chan struct{})
	var blockNext atomic.Bool
	a.OnTrustChanged(func([]consensus.NodeID, int) {
		if blockNext.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
	})
	blockNext.Store(true)

	reloadDone := make(chan struct{})
	go func() {
		c.ReloadStaticValidators(
			[]consensus.NodeID{staticValidator},
			[][33]byte{staticMaster},
		)
		close(reloadDone)
	}()
	<-entered

	if c.trustMergeMu.TryLock() {
		c.trustMergeMu.Unlock()
		close(release)
		t.Fatal("trust merge mutex was released before the adaptor update completed")
	}

	publisherDone := make(chan struct{})
	publisherObservedContention := make(chan bool)
	go func() {
		if c.trustMergeMu.TryLock() {
			c.trustMergeMu.Unlock()
			publisherObservedContention <- false
			close(publisherDone)
			return
		}
		publisherObservedContention <- true
		c.updatePublisherTrust(
			[]consensus.NodeID{newPublisher},
			[][33]byte{newPublisherMaster},
			[][33]byte{newPublisherMaster},
		)
		close(publisherDone)
	}()
	if !<-publisherObservedContention {
		close(release)
		<-reloadDone
		<-publisherDone
		t.Fatal("publisher update did not contend with the in-flight reload")
	}
	close(release)
	<-reloadDone
	<-publisherDone

	trusted := make(map[consensus.NodeID]struct{})
	for _, node := range a.GetTrustedValidators() {
		trusted[node] = struct{}{}
	}
	if _, ok := trusted[staticValidator]; !ok {
		t.Fatal("static validator was lost during concurrent publisher update")
	}
	if _, ok := trusted[newPublisher]; !ok {
		t.Fatal("new publisher validator was overwritten by stale reload state")
	}
	if _, ok := trusted[oldPublisher]; ok {
		t.Fatal("stale publisher validator remained trusted")
	}
}

func TestOwnKeyInValidatorsAddsNoValidator(t *testing.T) {
	token := newTokenFixture(t, 0x55, 3)
	encode := func(key [33]byte) string {
		t.Helper()
		encoded, err := addresscodec.EncodeNodePublicKey(key[:])
		require.NoError(t, err)
		return encoded
	}
	peers := make([]string, 4)
	for i := range peers {
		peers[i] = encode(makeRawMasterKey(byte(0x10 + i)))
	}
	for _, tt := range []struct {
		name string
		own  []string
	}{
		{name: "not listed"},
		{name: "master key", own: []string{encode(token.masterPub)}},
		{name: "signing key", own: []string{encode(token.signingPub)}},
		{name: "both keys", own: []string{encode(token.signingPub), encode(token.masterPub)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{DatabasePath: t.TempDir(), ValidatorToken: token.tokenBlock}
			cfg.Validators.Validators = slices.Concat(tt.own, peers)
			c, err := NewFromConfig(t.Context(), cfg, newTestService(t), nil, Resources{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Stop()) })

			check := func() {
				t.Helper()
				trusted, quorum := c.Adaptor.GetTrustedValidatorsAndQuorum()
				require.Len(t, trusted, 5)
				require.Contains(t, trusted, c.identity.NodeID)
				require.Equal(t, 4, quorum)
				require.Len(t, c.StaticTrustedMasterKeys(), 4)
			}
			check()

			nodes, masters, err := ParseValidatorKeysWithMaster(cfg)
			require.NoError(t, err)
			c.ReloadStaticValidators(nodes, masters)
			check()
		})
	}
}
