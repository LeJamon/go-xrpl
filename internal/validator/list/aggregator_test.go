package list_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

// fixedClock yields a deterministic "now" so test expectations don't
// drift across CI runs.
func fixedClock() func() time.Time {
	t := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	return func() time.Time { return t }
}

// publisherFixture is a synthetic publisher used in test scenarios.
type publisherFixture struct {
	masterPub  [33]byte
	masterPriv ed25519.PrivateKey
	ephPub     [33]byte
	ephPriv    ed25519.PrivateKey
	// manifestB64 is the base64-encoded manifest STObject bytes (the
	// wire collection envelope carries as `manifest`).
	manifestB64 []byte
}

func newPublisher(t *testing.T, masterSeed, ephSeed byte) *publisherFixture {
	t.Helper()
	masterPub32, masterPriv := deterministicKey(masterSeed)
	ephPub32, ephPriv := deterministicKey(ephSeed)

	var mp, ep [33]byte
	copy(mp[:], append([]byte{0xED}, masterPub32...))
	copy(ep[:], append([]byte{0xED}, ephPub32...))

	manifestRaw := buildManifest(t, mp, masterPriv, ep, ephPriv, 1)
	b64 := []byte(base64.StdEncoding.EncodeToString(manifestRaw))

	return &publisherFixture{
		masterPub:   mp,
		masterPriv:  masterPriv,
		ephPub:      ep,
		ephPriv:     ephPriv,
		manifestB64: b64,
	}
}

func TestAggregator_NewRestoresPublisherRevocationStatus(t *testing.T) {
	pub := newPublisher(t, 0x03, 0x04)
	publisherManifests := manifest.NewCache()
	revocationRaw := buildRevocation(t, pub.masterPub, pub.masterPriv)
	revocation, err := manifest.Deserialize(revocationRaw)
	require.NoError(t, err)
	require.Equal(t, manifest.Accepted, publisherManifests.ApplyManifest(revocation, manifest.Uncapped))

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: publisherManifests,
		Clock:              fixedClock(),
	})
	require.NoError(t, err)
	snapshot := agg.PublisherSnapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, list.StatusRevoked, snapshot[0].Status)
}

// signList produces the (blob, signature) pair the aggregator expects:
// a base64-encoded JSON envelope and a hex-encoded ed25519 signature
// over the base64-decoded JSON bytes (matching rippled's verify which
// signs the decoded form).
func (p *publisherFixture) signList(t *testing.T, sequence uint32, validFromUnix, validUntilUnix int64, validatorMasters [][33]byte) (blobB64, signatureHex []byte) {
	t.Helper()
	type entry struct {
		ValidationPublicKey string `json:"validation_public_key"`
		Manifest            string `json:"manifest,omitempty"`
	}
	type body struct {
		Sequence   uint32  `json:"sequence"`
		Expiration uint32  `json:"expiration"`
		Effective  uint32  `json:"effective,omitempty"`
		Validators []entry `json:"validators"`
	}
	b := body{
		Sequence:   sequence,
		Expiration: uint32(validUntilUnix - protocol.RippleEpochUnix),
	}
	if validFromUnix > 0 {
		b.Effective = uint32(validFromUnix - protocol.RippleEpochUnix)
	}
	for _, mk := range validatorMasters {
		b.Validators = append(b.Validators, entry{
			ValidationPublicKey: hex.EncodeToString(mk[:]),
		})
	}
	jsonBytes, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("blob JSON marshal: %v", err)
	}
	blobB64 = []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	sig := ed25519.Sign(p.ephPriv, jsonBytes)
	signatureHex = []byte(hex.EncodeToString(sig))
	return blobB64, signatureHex
}

func TestAggregator_ApplyList_Accepted_SinglePublisher_SingleValidator(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	val1 := derivedValidatorKey(0x10)

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var changeMu sync.Mutex
	var lastMasters [][33]byte
	var changes int
	agg.OnChange(func(_ []consensus.NodeID, m [][33]byte) {
		changeMu.Lock()
		defer changeMu.Unlock()
		lastMasters = append([][33]byte(nil), m...)
		changes++
	})

	now := fixedClock()()
	blob, sig := pub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{val1})
	disp, key, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	if disp != list.Accepted {
		t.Fatalf("disposition: got %s want Accepted", disp)
	}
	if key != list.PublisherKey(pub.masterPub) {
		t.Fatalf("publisher key mismatch")
	}

	changeMu.Lock()
	if changes != 1 {
		t.Fatalf("OnChange invocations: got %d want 1", changes)
	}
	if len(lastMasters) != 1 || lastMasters[0] != val1 {
		t.Fatalf("trusted set: got %x want [%x]", lastMasters, val1)
	}
	changeMu.Unlock()

	// Reapplying the same list is SameSequence and triggers no OnChange.
	disp, _, _ = agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	if disp != list.SameSequence {
		t.Fatalf("re-apply disposition: got %s want SameSequence", disp)
	}
	changeMu.Lock()
	if changes != 1 {
		t.Fatalf("OnChange invoked on resend; got %d want 1", changes)
	}
	changeMu.Unlock()
}

func TestAggregator_PromotesListedValidatorManifest(t *testing.T) {
	pub := newPublisher(t, 0x06, 0x07)
	otherPublisher := newPublisher(t, 0x08, 0x09)
	validatorMaster := derivedValidatorKey(0x18)
	_, validatorMasterPriv := deterministicKey(0x18)
	validatorEphemeral32, validatorEphemeralPriv := deterministicKey(0x19)
	var validatorEphemeral [33]byte
	copy(validatorEphemeral[:], append([]byte{0xed}, validatorEphemeral32...))

	validatorManifests := manifest.NewCache(1)
	validatorRaw := buildManifest(t, validatorMaster, validatorMasterPriv, validatorEphemeral, validatorEphemeralPriv, 1)
	validator, err := manifest.Deserialize(validatorRaw)
	require.NoError(t, err)
	require.Equal(t, manifest.AcceptedProbation, validatorManifests.ApplyManifest(validator, manifest.Capped))
	require.Equal(t, 1, validatorManifests.UntrustedCount())

	agg, err := list.New(list.Config{
		PublisherKeys: []list.PublisherKey{
			list.PublisherKey(pub.masterPub),
			list.PublisherKey(otherPublisher.masterPub),
		},
		Threshold:          2,
		ValidatorManifests: validatorManifests,
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)

	now := fixedClock()()
	blob, sig := pub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{validatorMaster})
	disposition, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	require.Equal(t, list.Accepted, disposition)
	require.True(t, agg.IsMasterListed(validatorMaster))
	require.False(t, validatorManifests.IsUntrusted(validatorMaster))
	require.Equal(t, 0, validatorManifests.UntrustedCount())
}

func TestAggregator_ExpiredListPromotesValidatorManifest(t *testing.T) {
	pub := newPublisher(t, 0x06, 0x07)
	validatorMaster := derivedValidatorKey(0x18)
	_, validatorMasterPriv := deterministicKey(0x18)
	validatorEphemeral32, validatorEphemeralPriv := deterministicKey(0x19)
	var validatorEphemeral [33]byte
	copy(validatorEphemeral[:], append([]byte{0xed}, validatorEphemeral32...))

	validatorManifests := manifest.NewCache(1)
	validatorRaw := buildManifest(t, validatorMaster, validatorMasterPriv, validatorEphemeral, validatorEphemeralPriv, 1)
	validator, err := manifest.Deserialize(validatorRaw)
	require.NoError(t, err)
	require.Equal(t, manifest.AcceptedProbation, validatorManifests.ApplyManifest(validator, manifest.Capped))
	require.Equal(t, 1, validatorManifests.UntrustedCount())

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: validatorManifests,
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)

	now := fixedClock()()
	blob, sig := pub.signList(t, 1, 0, now.Add(-time.Hour).Unix(), [][33]byte{validatorMaster})
	disposition, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	require.Equal(t, list.Expired, disposition)
	require.False(t, validatorManifests.IsUntrusted(validatorMaster))
	require.Equal(t, 0, validatorManifests.UntrustedCount())
}

func TestAggregator_ApplyList_Threshold_TwoOfThree(t *testing.T) {
	pub1 := newPublisher(t, 0x01, 0x02)
	pub2 := newPublisher(t, 0x03, 0x04)
	pub3 := newPublisher(t, 0x05, 0x06)
	v1 := derivedValidatorKey(0x11)
	v2 := derivedValidatorKey(0x12)
	v3 := derivedValidatorKey(0x13)

	agg, err := list.New(list.Config{
		PublisherKeys: []list.PublisherKey{
			list.PublisherKey(pub1.masterPub),
			list.PublisherKey(pub2.masterPub),
			list.PublisherKey(pub3.masterPub),
		},
		Threshold:          2,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := fixedClock()()
	exp := now.Add(24 * time.Hour).Unix()

	// Publisher 1 lists {v1, v2}. Threshold not yet met.
	blob, sig := pub1.signList(t, 1, 0, exp, [][33]byte{v1, v2})
	if d, _, _ := agg.ApplyList(pub1.manifestB64, blob, sig, 1, "p1://"); d != list.Accepted {
		t.Fatalf("pub1 disposition: %s", d)
	}
	if _, m := agg.TrustedValidators(); len(m) != 0 {
		t.Fatalf("trusted after one publisher: want 0, got %d", len(m))
	}

	// Publisher 2 lists {v2, v3}. v2 now has 2 publisher votes ≥ threshold.
	blob, sig = pub2.signList(t, 1, 0, exp, [][33]byte{v2, v3})
	if d, _, _ := agg.ApplyList(pub2.manifestB64, blob, sig, 1, "p2://"); d != list.Accepted {
		t.Fatalf("pub2 disposition: %s", d)
	}
	_, masters := agg.TrustedValidators()
	if len(masters) != 1 || masters[0] != v2 {
		t.Fatalf("expected single trusted validator v2, got %d entries", len(masters))
	}

	// Publisher 3 lists {v1, v3}. Now v1, v2, v3 all have 2+ votes.
	blob, sig = pub3.signList(t, 1, 0, exp, [][33]byte{v1, v3})
	if d, _, _ := agg.ApplyList(pub3.manifestB64, blob, sig, 1, "p3://"); d != list.Accepted {
		t.Fatalf("pub3 disposition: %s", d)
	}
	_, masters = agg.TrustedValidators()
	if len(masters) != 3 {
		t.Fatalf("expected 3 trusted validators, got %d", len(masters))
	}
	sortMasters(masters)
	expected := [][33]byte{v1, v2, v3}
	sortMasters(expected)
	for i := range expected {
		if masters[i] != expected[i] {
			t.Fatalf("trusted[%d] mismatch", i)
		}
	}
}

func TestAggregatorUNLExpiry(t *testing.T) {
	start := fixedClock()()
	hour := func(n int) time.Time { return start.Add(time.Duration(n) * time.Hour) }
	type step = func(*testing.T, *list.Aggregator, *publisherFixture)
	apply := func(sequence uint32, effective, expiration time.Time, want list.Disposition) step {
		return func(t *testing.T, agg *list.Aggregator, pub *publisherFixture) {
			t.Helper()
			blob, sig := pub.signList(t, sequence, effective.Unix(), expiration.Unix(), [][33]byte{derivedValidatorKey(0x10)})
			require.Equal(t, want, mustApply(t, agg, pub.manifestB64, blob, sig))
		}
	}
	live := apply(1, hour(-1), hour(2), list.Accepted)
	revoke := func(t *testing.T, agg *list.Aggregator, pub *publisherFixture) {
		t.Helper()
		raw := base64.StdEncoding.EncodeToString(buildRevocation(t, pub.masterPub, pub.masterPriv))
		require.Equal(t, list.Untrusted, mustApply(t, agg, []byte(raw), nil, nil))
		require.True(t, slices.ContainsFunc(agg.PublisherSnapshot(), func(p list.PublisherInfo) bool {
			return p.MasterKey == list.PublisherKey(pub.masterPub) && p.Status == list.StatusRevoked
		}))
	}

	for _, tc := range []struct {
		name       string
		publishers [][]step
		expired    []bool
	}{
		{"no publisher", nil, []bool{false, false, false}},
		{"never fetched", [][]step{{}}, []bool{true, true, true}},
		{"live until its expiration", [][]step{{live}}, []bool{false, false, true}},
		{"expired on arrival", [][]step{{apply(1, hour(-2), hour(-1), list.Expired)}}, []bool{true, true, true}},
		{"expiring this second", [][]step{{apply(1, hour(-2), hour(0), list.Expired)}}, []bool{false, true, true}},
		{"future list only", [][]step{{apply(1, hour(1), hour(3), list.Pending)}}, []bool{true, false, false}},
		{"followed by a future list", [][]step{{apply(1, hour(-1), hour(1), list.Accepted), apply(2, hour(1), hour(9), list.Pending)}}, []bool{false, false, false}},
		{"gap before a future list", [][]step{{apply(1, hour(-1), hour(1), list.Accepted), apply(2, hour(2), hour(9), list.Pending)}}, []bool{false, true, false}},
		{"one of three missing", [][]step{{live}, {live}, {}}, []bool{true, true, true}},
		{"first expiration", [][]step{{live}, {apply(1, hour(-1), hour(1), list.Accepted)}}, []bool{false, true, true}},
		{"revoked with a list", [][]step{{live, revoke}, {apply(1, hour(-1), hour(9), list.Accepted)}}, []bool{false, false, true}},
		{"revoked without a list", [][]step{{live}, {revoke}}, []bool{true, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			keys := make([]list.PublisherKey, len(tc.publishers))
			pubs := make([]*publisherFixture, len(tc.publishers))
			for i := range tc.publishers {
				pubs[i] = newPublisher(t, byte(0x20+2*i), byte(0x21+2*i))
				keys[i] = list.PublisherKey(pubs[i].masterPub)
			}
			agg, err := list.New(list.Config{
				PublisherKeys:        keys,
				StaticValidatorCount: 1,
				ValidatorManifests:   manifest.NewCache(),
				PublisherManifests:   manifest.NewCache(),
				Clock:                func() time.Time { return now },
			})
			require.NoError(t, err)
			for i, steps := range tc.publishers {
				for _, run := range steps {
					run(t, agg, pubs[i])
				}
			}
			for i, want := range tc.expired {
				now = hour(i).Add(time.Duration(i) * time.Second)
				agg.Tick()
				require.Equal(t, want, agg.IsUNLExpired(), "after %s", now.Sub(start))
			}
		})
	}
}

func TestAggregator_RevokedValidatorIsListedButNotTrusted(t *testing.T) {
	now := fixedClock()()
	revoked, kept := derivedValidatorKey(0x10), derivedValidatorKey(0x11)
	_, revokedPriv := deterministicKey(0x10)
	revocation, err := manifest.Deserialize(buildRevocation(t, revoked, revokedPriv))
	require.NoError(t, err)

	for _, tc := range []struct {
		name        string
		revokeFirst bool
		listed      [][33]byte
		trusted     [][33]byte
		blocked     bool
	}{
		{name: "revoked after the list", listed: [][33]byte{revoked, kept}, trusted: [][33]byte{kept}},
		{name: "revoked before the list", revokeFirst: true, listed: [][33]byte{revoked, kept}, trusted: [][33]byte{kept}},
		{name: "no validator left", listed: [][33]byte{revoked}, trusted: [][33]byte{}, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub := newPublisher(t, 0x01, 0x02)
			validators := manifest.NewCache()
			agg, err := list.New(list.Config{
				PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
				Threshold:          1,
				ValidatorManifests: validators,
				Clock:              fixedClock(),
			})
			require.NoError(t, err)
			var emitted [][33]byte
			agg.OnChange(func(_ []consensus.NodeID, masters [][33]byte) { emitted = masters })

			if tc.revokeFirst {
				require.Equal(t, manifest.Accepted, validators.ApplyManifest(revocation, manifest.Uncapped))
			}
			blob, sig := pub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), tc.listed)
			disposition, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
			require.Equal(t, list.Accepted, disposition)
			if !tc.revokeFirst {
				require.ElementsMatch(t, tc.listed, emitted)
				require.Equal(t, manifest.Accepted, validators.ApplyManifest(revocation, manifest.Uncapped))
			}
			agg.Tick()

			_, masters := agg.TrustedValidators()
			require.Equal(t, tc.trusted, masters)
			require.ElementsMatch(t, tc.trusted, emitted)
			require.True(t, agg.IsMasterListed(revoked))
			require.Equal(t, tc.blocked, agg.IsUNLBlocked())
		})
	}
}

func TestAggregator_ApplyList_Stale(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := fixedClock()()
	exp := now.Add(24 * time.Hour).Unix()

	// Apply sequence 5.
	blob, sig := pub.signList(t, 5, 0, exp, [][33]byte{v1})
	if d, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://"); d != list.Accepted {
		t.Fatalf("seq=5 disposition: %s", d)
	}
	// Then sequence 3 should be Stale.
	blob3, sig3 := pub.signList(t, 3, 0, exp, [][33]byte{v1})
	if d, _, _ := agg.ApplyList(pub.manifestB64, blob3, sig3, 1, "test://"); d != list.Stale {
		t.Fatalf("seq=3 disposition: got %s want Stale", d)
	}
}

func TestAggregator_ApplyList_UntrustedPublisher(t *testing.T) {
	pubInTrust := newPublisher(t, 0x01, 0x02)
	pubOther := newPublisher(t, 0x09, 0x0A)
	v1 := derivedValidatorKey(0x10)

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pubInTrust.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := fixedClock()()
	blob, sig := pubOther.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{v1})
	d, _, _ := agg.ApplyList(pubOther.manifestB64, blob, sig, 1, "test://")
	if d != list.Untrusted {
		t.Fatalf("disposition: got %s want Untrusted", d)
	}
	if _, m := agg.TrustedValidators(); len(m) != 0 {
		t.Fatalf("untrusted publisher should not contribute, got %d trusted", len(m))
	}
}

func TestAggregator_ApplyList_BadSignature(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := fixedClock()()
	blob, sig := pub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{v1})
	// Corrupt the signature.
	sig[5] ^= 0xff
	d, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	if d != list.Invalid {
		t.Fatalf("disposition: got %s want Invalid", d)
	}
}

func TestAggregator_ApplyList_Expired(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := fixedClock()()
	// Expiration in the past relative to fixedClock.
	exp := now.Add(-1 * time.Hour).Unix()
	blob, sig := pub.signList(t, 1, 0, exp, [][33]byte{v1})
	d, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	if d != list.Expired {
		t.Fatalf("disposition: got %s want Expired", d)
	}
	if _, m := agg.TrustedValidators(); len(m) != 0 {
		t.Fatalf("expired list should not contribute, got %d trusted", len(m))
	}
}

func TestAggregator_ApplyList_UnsupportedVersion(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	d, _, _ := agg.ApplyList(pub.manifestB64, []byte("garbage"), []byte("00"), 99, "test://")
	if d != list.UnsupportedVersion {
		t.Fatalf("disposition: got %s want UnsupportedVersion", d)
	}
}

// TestAggregator_ApplyList_BadManifest pins rippled's distinction between a
// malformed publisher manifest (Invalid) and a structurally valid manifest
// from an unknown publisher (Untrusted).
func TestAggregator_ApplyList_BadManifest(t *testing.T) {
	agg, _ := list.New(list.Config{
		PublisherKeys: []list.PublisherKey{{0xED, 1, 2, 3}},
		Threshold:     1,
		Clock:         fixedClock(),
	})
	d, _, _ := agg.ApplyList([]byte("!@not_base64"), []byte("blob"), []byte("00"), 1, "test://")
	if d != list.Invalid {
		t.Fatalf("disposition: got %s want Invalid", d)
	}
	pub := newPublisher(t, 0x17, 0x18)
	bad := buildManifest(t, pub.masterPub, pub.ephPriv, pub.ephPub, pub.ephPriv, 1)
	d, key, _ := agg.ApplyList([]byte(base64.StdEncoding.EncodeToString(bad)), nil, nil, 1, "test://")
	require.Equal(t, list.Invalid, d)
	require.Zero(t, key)
}

func TestAggregator_ApplyList_OversizedManifest(t *testing.T) {
	agg, _ := list.New(list.Config{
		PublisherKeys: []list.PublisherKey{{0xED, 1, 2, 3}},
		Threshold:     1,
		Clock:         fixedClock(),
	})
	d, _, _ := agg.ApplyList(bytes.Repeat([]byte{'A'}, manifest.MaxManifestBase64+1), []byte("blob"), []byte("00"), 1, "test://")
	if d != list.Invalid {
		t.Fatalf("disposition: got %s want Invalid", d)
	}
}

// TestAggregator_ApplyList_MissingRequiredField pins the rippled-faithful
// blob-validation requirement that `sequence`, `expiration`, and
// `validators` are JSON-present (rippled ValidatorList.cpp:1394-1397
// returns Invalid otherwise). Without this guard, a publisher feed
// omitting `validators` would be silently accepted with an empty
// validator set.
func TestAggregator_ApplyList_MissingRequiredField(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	// Blob with only `sequence` and `expiration`, no `validators` array.
	now := fixedClock()()
	body := map[string]any{
		"sequence":   uint32(1),
		"expiration": uint32(now.Add(24*time.Hour).Unix() - protocol.RippleEpochUnix),
	}
	jsonBytes, _ := json.Marshal(body)
	blob := []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	sig := ed25519.Sign(pub.ephPriv, jsonBytes)
	d, _, _ := agg.ApplyList(pub.manifestB64, blob, []byte(hex.EncodeToString(sig)), 1, "test://")
	if d != list.Invalid {
		t.Fatalf("disposition: got %s want Invalid (missing validators field)", d)
	}
}

func (p *publisherFixture) signJSON(t *testing.T, body map[string]any) (blobB64, signatureHex []byte) {
	t.Helper()
	jsonBytes, err := json.Marshal(body)
	require.NoError(t, err)
	return p.signBlob(jsonBytes)
}

func (p *publisherFixture) signBlob(jsonBytes []byte) (blobB64, signatureHex []byte) {
	blobB64 = []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	signatureHex = []byte(hex.EncodeToString(ed25519.Sign(p.ephPriv, jsonBytes)))
	return blobB64, signatureHex
}

func TestAggregator_ApplyList_MalformedValidatorEntries(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	listed := derivedValidatorKey(0x20)
	other := derivedValidatorKey(0x22)
	oddHex := "2" + strings.Repeat("11", 32)
	oddKey := [33]byte(append([]byte{0x02}, bytes.Repeat([]byte{0x11}, 32)...))

	_, listedPriv := deterministicKey(0x20)
	_, ephPriv := deterministicKey(0x21)
	listedManifest := base64.StdEncoding.EncodeToString(
		buildManifest(t, listed, listedPriv, derivedValidatorKey(0x21), ephPriv, 1))
	otherHex := hex.EncodeToString(other[:])

	for _, tc := range []struct {
		name         string
		entry        any
		wantExtra    [][33]byte
		wantManifest bool
	}{
		{name: "null", entry: nil},
		{name: "string", entry: otherHex},
		{name: "number", entry: 1},
		{name: "array", entry: []any{otherHex}},
		{name: "empty object", entry: map[string]any{}},
		{name: "missing key", entry: map[string]any{"manifest": listedManifest}},
		{name: "null key", entry: map[string]any{"validation_public_key": nil, "manifest": listedManifest}},
		{name: "number key", entry: map[string]any{"validation_public_key": 1, "manifest": listedManifest}},
		{name: "capitalized key", entry: map[string]any{"Validation_Public_Key": otherHex, "manifest": listedManifest}},
		{name: "key not hex", entry: map[string]any{"validation_public_key": "zz", "manifest": listedManifest}, wantManifest: true},
		{name: "unknown key type", entry: map[string]any{"validation_public_key": "05" + otherHex[2:], "manifest": listedManifest}, wantManifest: true},
		{name: "number manifest", entry: map[string]any{"validation_public_key": otherHex, "manifest": 1}, wantExtra: [][33]byte{other}},
		{name: "undecodable manifest", entry: map[string]any{"validation_public_key": otherHex, "manifest": "zz"}, wantExtra: [][33]byte{other}},
		{name: "odd length key", entry: map[string]any{"validation_public_key": oddHex}, wantExtra: [][33]byte{oddKey}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validatorManifests := manifest.NewCache()
			agg, err := list.New(list.Config{
				PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
				Threshold:          1,
				ValidatorManifests: validatorManifests,
				PublisherManifests: manifest.NewCache(),
				Clock:              fixedClock(),
			})
			require.NoError(t, err)

			blob, sig := pub.signJSON(t, map[string]any{
				"sequence":   1,
				"expiration": fixedClock()().Add(24*time.Hour).Unix() - protocol.RippleEpochUnix,
				"validators": []any{tc.entry, map[string]any{"validation_public_key": hex.EncodeToString(listed[:])}},
			})
			require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, blob, sig))

			_, masters := agg.TrustedValidators()
			require.ElementsMatch(t, append([][33]byte{listed}, tc.wantExtra...), masters)
			_, applied := validatorManifests.GetSigningKey(listed)
			require.Equal(t, tc.wantManifest, applied)
		})
	}
}

func TestAggregator_ApplyList_ValidatorsField(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	for _, tc := range []struct {
		name       string
		validators any
		want       list.Disposition
	}{
		{name: "empty array", validators: []any{}, want: list.Accepted},
		{name: "only malformed entries", validators: []any{1, "zz"}, want: list.Accepted},
		{name: "null", validators: nil, want: list.Invalid},
		{name: "object", validators: map[string]any{}, want: list.Invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agg, err := list.New(list.Config{
				PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
				Threshold:          1,
				ValidatorManifests: manifest.NewCache(),
				PublisherManifests: manifest.NewCache(),
				Clock:              fixedClock(),
			})
			require.NoError(t, err)

			blob, sig := pub.signJSON(t, map[string]any{
				"sequence":   1,
				"expiration": fixedClock()().Add(24*time.Hour).Unix() - protocol.RippleEpochUnix,
				"validators": tc.validators,
			})
			require.Equal(t, tc.want, mustApply(t, agg, pub.manifestB64, blob, sig))
			_, masters := agg.TrustedValidators()
			require.Empty(t, masters)
		})
	}
}

func TestAggregator_PendingListSkipsMalformedValidatorEntry(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	validator := derivedValidatorKey(0x20)
	now := fixedClock()()
	mutableNow := now
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return mutableNow },
	})
	require.NoError(t, err)

	blob, sig := pub.signJSON(t, map[string]any{
		"sequence":   1,
		"effective":  now.Add(time.Hour).Unix() - protocol.RippleEpochUnix,
		"expiration": now.Add(24*time.Hour).Unix() - protocol.RippleEpochUnix,
		"validators": []any{1, map[string]any{"validation_public_key": hex.EncodeToString(validator[:])}},
	})
	require.Equal(t, list.Pending, mustApply(t, agg, pub.manifestB64, blob, sig))

	mutableNow = now.Add(2 * time.Hour)
	agg.Tick()
	_, masters := agg.TrustedValidators()
	require.Equal(t, [][33]byte{validator}, masters)
}

func TestAggregator_ApplyCollection_MalformedEntriesAndPendingManifests(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	current := derivedValidatorKey(0x10)
	listed := newPublisher(t, 0x20, 0x21)
	ignored := newPublisher(t, 0x22, 0x23)
	now := fixedClock()()
	cache := manifest.NewCache()
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: cache,
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return now },
	})
	require.NoError(t, err)

	blob1, sig1 := pub.signJSON(t, map[string]any{
		"sequence":   1,
		"expiration": now.Add(24*time.Hour).Unix() - protocol.RippleEpochUnix,
		"validators": []any{nil, map[string]any{"validation_public_key": hex.EncodeToString(current[:])}},
	})
	blob2, sig2 := pub.signJSON(t, map[string]any{
		"sequence":   2,
		"effective":  now.Add(time.Hour).Unix() - protocol.RippleEpochUnix,
		"expiration": now.Add(48*time.Hour).Unix() - protocol.RippleEpochUnix,
		"validators": []any{
			map[string]any{"validation_public_key": "zz", "manifest": string(listed.manifestB64)},
			map[string]any{"validation_public_key": nil, "manifest": string(ignored.manifestB64)},
			map[string]any{"validation_public_key": hex.EncodeToString(listed.masterPub[:])},
			map[string]any{"validation_public_key": hex.EncodeToString(ignored.masterPub[:])},
		},
	})
	dispositions, key, seq := agg.ApplyCollection(&message.ValidatorListCollection{
		Version:  2,
		Manifest: pub.manifestB64,
		Blobs: []message.ValidatorBlobInfo{
			{Blob: blob1, Signature: sig1},
			{Blob: blob2, Signature: sig2},
		},
	}, "test://")
	require.Equal(t, []list.Disposition{list.Accepted, list.Pending}, dispositions)
	require.Equal(t, list.PublisherKey(pub.masterPub), key)
	require.Equal(t, uint32(2), seq)
	_, trusted := agg.TrustedValidators()
	require.Equal(t, [][33]byte{current}, trusted)
	_, ok := cache.GetSigningKey(listed.masterPub)
	require.False(t, ok)
	_, ok = cache.GetSigningKey(ignored.masterPub)
	require.False(t, ok)
	publisher := hex.EncodeToString(pub.masterPub[:])
	wire, ok := agg.AvailableList(publisher, 2)
	require.True(t, ok)
	want := []map[string]any{
		{"blob": string(blob1), "signature": string(sig1)},
		{"blob": string(blob2), "signature": string(sig2)},
	}
	require.Equal(t, want, wire["blobs_v2"])

	now = now.Add(time.Hour)
	agg.Tick()
	_, trusted = agg.TrustedValidators()
	require.ElementsMatch(t, [][33]byte{listed.masterPub, ignored.masterPub}, trusted)
	signingKey, ok := cache.GetSigningKey(listed.masterPub)
	require.True(t, ok)
	require.Equal(t, listed.ephPub, signingKey)
	_, ok = cache.GetSigningKey(ignored.masterPub)
	require.False(t, ok)
	wire, ok = agg.AvailableList(publisher, 2)
	require.True(t, ok)
	require.Equal(t, want[1:], wire["blobs_v2"])
}

func TestAggregator_ApplyCollection_AcceptedAndStale(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})

	now := fixedClock()()
	blob1, sig1 := pub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{v1})
	blob5, sig5 := pub.signList(t, 5, 0, now.Add(48*time.Hour).Unix(), [][33]byte{v1})
	coll := &message.ValidatorListCollection{
		Version:  2,
		Manifest: pub.manifestB64,
		Blobs: []message.ValidatorBlobInfo{
			{Blob: blob5, Signature: sig5},
			{Blob: blob1, Signature: sig1},
		},
	}
	dispList, key, _ := agg.ApplyCollection(coll, "test://")
	if key != list.PublisherKey(pub.masterPub) {
		t.Fatalf("publisher key mismatch")
	}
	if len(dispList) != 2 {
		t.Fatalf("disposition count: %d", len(dispList))
	}
	// Blob 5 applied first (Accepted), blob 1 then Stale.
	if dispList[0] != list.Accepted {
		t.Fatalf("dispList[0]: %s", dispList[0])
	}
	if dispList[1] != list.Stale {
		t.Fatalf("dispList[1]: %s", dispList[1])
	}
}

func TestAggregator_ApplyCollection_ExplicitEmptyLocalManifestDoesNotFallback(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	validator := derivedValidatorKey(0x10)
	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	blob, signature := pub.signList(t, 1, 0, fixedClock()().Add(24*time.Hour).Unix(), [][33]byte{validator})

	dispositions, _, _ := agg.ApplyCollection(&message.ValidatorListCollection{
		Version:  2,
		Manifest: pub.manifestB64,
		Blobs: []message.ValidatorBlobInfo{{
			Manifest:  []byte{},
			Blob:      blob,
			Signature: signature,
		}},
	}, "test://")

	require.Equal(t, []list.Disposition{list.Invalid}, dispositions)
}

func TestAggregator_ApplyCollection_RetainsLocalManifestPresence(t *testing.T) {
	pub := newPublisher(t, 0x0B, 0x0C)
	rotated := newPublisher(t, 0x0B, 0x0E)
	nextManifest := buildManifest(t, pub.masterPub, pub.masterPriv, rotated.ephPub, rotated.ephPriv, 2)
	validator := derivedValidatorKey(0x0D)
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)
	blob, signature := pub.signList(t, 1, 0, fixedClock()().Add(24*time.Hour).Unix(), [][33]byte{validator})
	dispositions, _, maxSequence := agg.ApplyCollection(&message.ValidatorListCollection{
		Version:  2,
		Manifest: []byte(base64.StdEncoding.EncodeToString(nextManifest)),
		Blobs: []message.ValidatorBlobInfo{{
			Manifest:  append([]byte(nil), pub.manifestB64...),
			Blob:      blob,
			Signature: signature,
		}},
	}, "test://")
	require.Equal(t, []list.Disposition{list.Accepted}, dispositions)
	require.Equal(t, uint32(1), maxSequence)
	snapshot := agg.PublisherSnapshot()
	require.Len(t, snapshot, 1)
	require.True(t, snapshot[0].RawLocalManifestSet)
}

func deterministicKey(seed byte) (pub32 []byte, priv ed25519.PrivateKey) {
	s := bytes.Repeat([]byte{seed}, ed25519.SeedSize)
	priv = ed25519.NewKeyFromSeed(s)
	pub32 = priv.Public().(ed25519.PublicKey)
	return
}

func derivedValidatorKey(seed byte) [33]byte {
	pub32, _ := deterministicKey(seed)
	var k [33]byte
	copy(k[:], append([]byte{0xED}, pub32...))
	return k
}

// buildManifest constructs a serialized manifest STObject (NOT base64-
// encoded — the caller is responsible for that wrapping when feeding
// it into a wire message). Both the master and ephemeral signatures
// are computed over the manifest's canonical signing preimage.
func buildManifest(t *testing.T, masterPub [33]byte, masterPriv ed25519.PrivateKey, ephPub [33]byte, ephPriv ed25519.PrivateKey, seq uint32) []byte {
	t.Helper()
	obj := map[string]any{
		"PublicKey":     hex.EncodeToString(masterPub[:]),
		"Sequence":      seq,
		"SigningPubKey": hex.EncodeToString(ephPub[:]),
	}
	preimage := manifestSigningPreimage(t, obj)
	ephSig := ed25519.Sign(ephPriv, preimage)
	obj["Signature"] = hex.EncodeToString(ephSig)
	masterSig := ed25519.Sign(masterPriv, preimage)
	obj["MasterSignature"] = hex.EncodeToString(masterSig)

	encoded, err := binarycodec.Encode(obj)
	if err != nil {
		t.Fatalf("binarycodec.Encode manifest: %v", err)
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode manifest hex: %v", err)
	}
	return raw
}

func buildRevocation(t *testing.T, masterPub [33]byte, masterPriv ed25519.PrivateKey) []byte {
	t.Helper()
	obj := map[string]any{
		"PublicKey": hex.EncodeToString(masterPub[:]),
		"Sequence":  manifest.RevokedSequence,
	}
	obj["MasterSignature"] = hex.EncodeToString(ed25519.Sign(masterPriv, manifestSigningPreimage(t, obj)))
	encoded, err := binarycodec.Encode(obj)
	require.NoError(t, err)
	wire, err := hex.DecodeString(encoded)
	require.NoError(t, err)
	return wire
}

func manifestSigningPreimage(t *testing.T, src map[string]any) []byte {
	t.Helper()
	filtered := make(map[string]any, len(src))
	for k, v := range src {
		if k == "Signature" || k == "MasterSignature" {
			continue
		}
		filtered[k] = v
	}
	encoded, err := binarycodec.Encode(filtered)
	if err != nil {
		t.Fatalf("encode signing body: %v", err)
	}
	body, err := hex.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode signing body hex: %v", err)
	}
	prefix := protocol.HashPrefixManifest()
	out := make([]byte, 0, len(prefix)+len(body))
	out = append(out, prefix[:]...)
	out = append(out, body...)
	return out
}

func sortMasters(m [][33]byte) {
	sort.Slice(m, func(i, j int) bool {
		return string(m[i][:]) < string(m[j][:])
	})
}

// TestAggregator_ApplyList_PendingThenKnownSequence pins the rippled
// state-machine at ValidatorList.cpp:1414-1432: a future-dated blob
// stores into Remaining and returns Pending; a repeat at the same
// sequence returns KnownSequence (no-op). Without the Remaining queue
// the second arrival would also return Pending and the publisher
// would never promote.
func TestAggregator_ApplyList_PendingThenKnownSequence(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	now := fixedClock()()
	mutableNow := now
	clk := func() time.Time { return mutableNow }

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	futureEff := mutableNow.Add(2 * time.Hour).Unix()
	exp := mutableNow.Add(48 * time.Hour).Unix()

	blob, sig := pub.signList(t, 7, futureEff, exp, [][33]byte{v1})
	d, _, maxSequence := agg.ApplyList(pub.manifestB64, blob, sig, 2, "test://")
	if d != list.Pending {
		t.Fatalf("first apply: got %s want Pending", d)
	}
	if maxSequence != 7 {
		t.Fatalf("pending max sequence: got %d want 7", maxSequence)
	}
	if got := agg.PublisherSnapshot()[0].Version; got != 2 {
		t.Fatalf("pending v2 did not advance raw version: got %d", got)
	}
	// No promotion yet → trusted set empty.
	if _, m := agg.TrustedValidators(); len(m) != 0 {
		t.Fatalf("trusted before promotion: want 0, got %d", len(m))
	}
	if agg.IsMasterListed(v1) {
		t.Fatal("validator reported listed before promotion")
	}

	// Same sequence again — KnownSequence (re-arrival at a queued seq).
	d, _, maxSequence = agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://")
	if d != list.KnownSequence {
		t.Fatalf("re-apply at queued sequence: got %s want KnownSequence", d)
	}
	if maxSequence != 7 || agg.PublisherSnapshot()[0].Version != 2 {
		t.Fatalf("known sequence lost retained max/version: max=%d snapshot=%+v", maxSequence, agg.PublisherSnapshot()[0])
	}

	// Advance the clock past validFrom and Tick — rotation promotes
	// and the validator enters the trusted set.
	mutableNow = now.Add(3 * time.Hour)
	agg.Tick()
	_, masters := agg.TrustedValidators()
	if len(masters) != 1 || masters[0] != v1 {
		t.Fatalf("post-Tick trusted: want [v1] got %d entries", len(masters))
	}
	if !agg.IsMasterListed(v1) {
		t.Fatal("validator not reported listed after promotion tick")
	}
}

func TestAggregatorApplyListReturnsRetainedMaxSequence(t *testing.T) {
	pub := newPublisher(t, 0x31, 0x32)
	validator := derivedValidatorKey(0x33)
	now := fixedClock()()
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	expiration := now.Add(48 * time.Hour).Unix()
	blob5, sig5 := pub.signList(t, 5, 0, expiration, [][33]byte{validator})
	if d, _, maxSequence := agg.ApplyList(pub.manifestB64, blob5, sig5, 1, "test://"); d != list.Accepted || maxSequence != 5 {
		t.Fatalf("seq=5: disposition=%s max=%d", d, maxSequence)
	}
	blob10, sig10 := pub.signList(t, 10, now.Add(time.Hour).Unix(), expiration, [][33]byte{validator})
	if d, _, maxSequence := agg.ApplyList(pub.manifestB64, blob10, sig10, 2, "test://"); d != list.Pending || maxSequence != 10 {
		t.Fatalf("seq=10: disposition=%s max=%d", d, maxSequence)
	}
	blob7, sig7 := pub.signList(t, 7, 0, expiration, [][33]byte{validator})
	if d, _, maxSequence := agg.ApplyList(pub.manifestB64, blob7, sig7, 1, "test://"); d != list.Accepted || maxSequence != 10 {
		t.Fatalf("seq=7: disposition=%s max=%d, want Accepted/10", d, maxSequence)
	}
	if d, _, maxSequence := agg.ApplyList(pub.manifestB64, blob7, sig7, 1, "test://"); d != list.SameSequence || maxSequence != 10 {
		t.Fatalf("seq=7 repeat: disposition=%s max=%d, want SameSequence/10", d, maxSequence)
	}
}

func TestAggregatorApplyCollectionSelectsBestPublisher(t *testing.T) {
	pubA := newPublisher(t, 0x41, 0x42)
	pubB := newPublisher(t, 0x43, 0x44)
	validator := derivedValidatorKey(0x45)
	now := fixedClock()()
	expiration := now.Add(24 * time.Hour).Unix()

	newAggregator := func(t *testing.T) *list.Aggregator {
		t.Helper()
		agg, err := list.New(list.Config{
			PublisherKeys: []list.PublisherKey{
				list.PublisherKey(pubA.masterPub),
				list.PublisherKey(pubB.masterPub),
			},
			Threshold:          1,
			ValidatorManifests: manifest.NewCache(),
			PublisherManifests: manifest.NewCache(),
			Clock:              fixedClock(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return agg
	}

	t.Run("best disposition", func(t *testing.T) {
		agg := newAggregator(t)
		blobA, sigA := pubA.signList(t, 5, 0, expiration, [][33]byte{validator})
		blobB, sigB := pubB.signList(t, 20, 0, expiration, [][33]byte{validator})
		sigB[0] ^= 0xff
		dispositions, pubKey, maxSequence := agg.ApplyCollection(&message.ValidatorListCollection{
			Version:  2,
			Manifest: pubA.manifestB64,
			Blobs: []message.ValidatorBlobInfo{
				{Manifest: pubA.manifestB64, Blob: blobA, Signature: sigA},
				{Manifest: pubB.manifestB64, Blob: blobB, Signature: sigB},
			},
		}, "peer://")
		if len(dispositions) != 2 || dispositions[0] != list.Accepted || dispositions[1] != list.Invalid {
			t.Fatalf("dispositions: %v", dispositions)
		}
		if pubKey != list.PublisherKey(pubA.masterPub) || maxSequence != 5 {
			t.Fatalf("result publisher/max: %x/%d", pubKey, maxSequence)
		}
	})

	t.Run("highest sequence tie", func(t *testing.T) {
		agg := newAggregator(t)
		blobA, sigA := pubA.signList(t, 10, 0, expiration, [][33]byte{validator})
		blobB, sigB := pubB.signList(t, 5, 0, expiration, [][33]byte{validator})
		dispositions, pubKey, maxSequence := agg.ApplyCollection(&message.ValidatorListCollection{
			Version:  2,
			Manifest: pubA.manifestB64,
			Blobs: []message.ValidatorBlobInfo{
				{Manifest: pubA.manifestB64, Blob: blobA, Signature: sigA},
				{Manifest: pubB.manifestB64, Blob: blobB, Signature: sigB},
			},
		}, "peer://")
		if len(dispositions) != 2 || dispositions[0] != list.Accepted || dispositions[1] != list.Invalid {
			t.Fatalf("dispositions: %v", dispositions)
		}
		if pubKey != list.PublisherKey(pubA.masterPub) || maxSequence != 10 {
			t.Fatalf("result publisher/max: %x/%d", pubKey, maxSequence)
		}
	})
}

// TestAggregator_ApplyList_EffectiveSet_Sentinel pins the rippled
// gating at ValidatorList.cpp:1682 — `effective` is only emitted in
// the RPC when the publisher blob actually carried the field. Without
// EffectiveSet, a missing `effective` flattens through the
// ripple-epoch offset into a synthetic 2000-Jan-01 timestamp.
func TestAggregator_ApplyList_EffectiveSet_Sentinel(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	now := fixedClock()()
	// signList passes validFromUnix=0 which means we OMIT `effective`.
	blob, sig := pub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{v1})
	if d, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://"); d != list.Accepted {
		t.Fatalf("disposition: %s", d)
	}
	snap := agg.PublisherSnapshot()
	if len(snap) != 1 {
		t.Fatalf("snapshot len: %d", len(snap))
	}
	if snap[0].EffectiveSet {
		t.Fatalf("EffectiveSet must be false when blob omits the field")
	}
}

// Direct expired-list ingest populates the publisher list and preserves it
// for the RPC projection even though it does not contribute to trust.
func TestAggregator_ApplyList_Expired_PreservesValidatorsAcrossTick(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)
	v1 := derivedValidatorKey(0x10)

	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	now := fixedClock()()
	exp := now.Add(-1 * time.Hour).Unix() // expired
	blob, sig := pub.signList(t, 1, 0, exp, [][33]byte{v1})
	if d, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://"); d != list.Expired {
		t.Fatalf("disposition: %s", d)
	}
	snap := agg.PublisherSnapshot()
	if len(snap) != 1 {
		t.Fatalf("snapshot len: %d", len(snap))
	}
	if len(snap[0].Validators) != 1 || snap[0].Validators[0] != v1 {
		t.Fatalf("expired publisher list was not retained: %+v", snap[0].Validators)
	}
	if !agg.IsMasterListed(v1) {
		t.Fatal("directly ingested expired validator must remain listed")
	}
	agg.Tick()
	if !agg.IsMasterListed(v1) {
		t.Fatal("directly ingested expired validator must remain listed after Tick")
	}
}

func TestAggregator_ApplyList_EmbeddedManifestUsesExpiredListingAfterTick(t *testing.T) {
	expiredPublisher := newPublisher(t, 0x01, 0x02)
	currentPublisher := newPublisher(t, 0x03, 0x04)
	valMaster32, valMasterPriv := deterministicKey(0x20)
	valEph32, valEphPriv := deterministicKey(0x21)
	var valMaster, valEph [33]byte
	copy(valMaster[:], append([]byte{0xED}, valMaster32...))
	copy(valEph[:], append([]byte{0xED}, valEph32...))
	valManifestRaw := buildManifest(t, valMaster, valMasterPriv, valEph, valEphPriv, 1)

	validatorCache := manifest.NewCache()
	agg, err := list.New(list.Config{
		PublisherKeys: []list.PublisherKey{
			list.PublisherKey(expiredPublisher.masterPub),
			list.PublisherKey(currentPublisher.masterPub),
		},
		Threshold:          2,
		ValidatorManifests: validatorCache,
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)

	now := fixedClock()()
	expiredBlob, expiredSig := expiredPublisher.signList(t, 1, 0, now.Add(-time.Hour).Unix(), [][33]byte{valMaster})
	disposition, _, _ := agg.ApplyList(expiredPublisher.manifestB64, expiredBlob, expiredSig, 1, "expired://")
	require.Equal(t, list.Expired, disposition)
	agg.Tick()
	require.True(t, agg.IsMasterListed(valMaster))

	type entry struct {
		ValidationPublicKey string `json:"validation_public_key"`
		Manifest            string `json:"manifest,omitempty"`
	}
	otherValidator := derivedValidatorKey(0x30)
	body := struct {
		Sequence   uint32  `json:"sequence"`
		Expiration uint32  `json:"expiration"`
		Validators []entry `json:"validators"`
	}{
		Sequence:   1,
		Expiration: uint32(now.Add(time.Hour).Unix() - protocol.RippleEpochUnix),
		Validators: []entry{{
			ValidationPublicKey: hex.EncodeToString(otherValidator[:]),
			Manifest:            base64.StdEncoding.EncodeToString(valManifestRaw),
		}},
	}
	jsonBytes, err := json.Marshal(body)
	require.NoError(t, err)
	blob := []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	sig := []byte(hex.EncodeToString(ed25519.Sign(currentPublisher.ephPriv, jsonBytes)))

	disposition, _, _ = agg.ApplyList(currentPublisher.manifestB64, blob, sig, 1, "current://")
	require.Equal(t, list.Accepted, disposition)
	_, ok := validatorCache.GetSigningKey(valMaster)
	require.True(t, ok)
}

// TestAggregator_ApplyList_Expired_SeedsEmbeddedManifests pins the
// rippled behaviour that embedded validator manifests carried by an
// expired blob ARE applied to validatorManifests_. In rippled the
// expired disposition runs the same populate path as accepted (see
// ValidatorList.cpp:1193-1295: the local `accepted` boolean is true
// for both accepted and expired) and updatePublisherList is called
// (line 1294), which seeds embedded manifests into validatorManifests_
// (line 1117-1133). removePublisherList(StatusExpired) is invoked from
// updateTrusted on ledger close, NOT from applyList.
func TestAggregator_ApplyList_Expired_SeedsEmbeddedManifests(t *testing.T) {
	pub := newPublisher(t, 0x01, 0x02)

	// Build a real validator master/ephemeral pair plus a signed
	// manifest so the manifest cache would accept it if asked.
	valMaster32, valMasterPriv := deterministicKey(0x20)
	valEph32, valEphPriv := deterministicKey(0x21)
	var valMaster, valEph [33]byte
	copy(valMaster[:], append([]byte{0xED}, valMaster32...))
	copy(valEph[:], append([]byte{0xED}, valEph32...))
	valManifestRaw := buildManifest(t, valMaster, valMasterPriv, valEph, valEphPriv, 1)
	valManifestB64 := base64.StdEncoding.EncodeToString(valManifestRaw)

	type entry struct {
		ValidationPublicKey string `json:"validation_public_key"`
		Manifest            string `json:"manifest,omitempty"`
	}
	type body struct {
		Sequence   uint32  `json:"sequence"`
		Expiration uint32  `json:"expiration"`
		Effective  uint32  `json:"effective,omitempty"`
		Validators []entry `json:"validators"`
	}
	now := fixedClock()()
	exp := now.Add(-1 * time.Hour).Unix() // expired
	b := body{
		Sequence:   1,
		Expiration: uint32(exp - protocol.RippleEpochUnix),
		Validators: []entry{{
			ValidationPublicKey: hex.EncodeToString(valMaster[:]),
			Manifest:            valManifestB64,
		}},
	}
	jsonBytes, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("blob marshal: %v", err)
	}
	blob := []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	sigBytes := ed25519.Sign(pub.ephPriv, jsonBytes)
	sig := []byte(hex.EncodeToString(sigBytes))

	validatorCache := manifest.NewCache()
	publisherCache := manifest.NewCache()
	agg, _ := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: validatorCache,
		PublisherManifests: publisherCache,
		Clock:              fixedClock(),
	})
	if d, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "test://"); d != list.Expired {
		t.Fatalf("disposition: %s", d)
	}
	if _, ok := validatorCache.GetSigningKey(valMaster); !ok {
		t.Fatalf("expired ingest must seed embedded validator manifests into the cache (rippled ValidatorList.cpp:1117-1133, reached via updatePublisherList at line 1294)")
	}
	if _, ok := publisherCache.GetSigningKey(valMaster); ok {
		t.Fatal("embedded validator manifest contaminated the publisher cache")
	}
	if _, ok := publisherCache.GetSigningKey(pub.masterPub); !ok {
		t.Fatal("publisher manifest was not applied to the publisher cache")
	}
	if _, ok := validatorCache.GetSigningKey(pub.masterPub); ok {
		t.Fatal("publisher manifest contaminated the validator cache")
	}
}

func TestAggregator_PendingThenNewCurrentDoesNotRollback(t *testing.T) {
	pub := newPublisher(t, 0x31, 0x32)
	v2 := derivedValidatorKey(0x41)
	v3 := derivedValidatorKey(0x42)
	now := fixedClock()()
	mutableNow := now
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return mutableNow },
	})
	require.NoError(t, err)

	pendingBlob, pendingSig := pub.signList(t, 2, now.Add(2*time.Hour).Unix(), now.Add(48*time.Hour).Unix(), [][33]byte{v2})
	require.Equal(t, list.Pending, mustApply(t, agg, pub.manifestB64, pendingBlob, pendingSig))

	currentBlob, currentSig := pub.signList(t, 3, 0, now.Add(48*time.Hour).Unix(), [][33]byte{v3})
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, currentBlob, currentSig))

	mutableNow = now.Add(3 * time.Hour)
	agg.Tick()
	snapshot := agg.PublisherSnapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, uint32(3), snapshot[0].Sequence)
	require.Empty(t, snapshot[0].Remaining)
	_, masters := agg.TrustedValidators()
	require.Equal(t, [][33]byte{v3}, masters)
}

func TestAggregator_PendingNonMonotonicEffectiveTimesArePruned(t *testing.T) {
	pub := newPublisher(t, 0x51, 0x52)
	v2 := derivedValidatorKey(0x61)
	v5 := derivedValidatorKey(0x65)
	v6 := derivedValidatorKey(0x66)
	v7 := derivedValidatorKey(0x67)
	v8 := derivedValidatorKey(0x68)
	now := fixedClock()()
	mutableNow := now
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return mutableNow },
	})
	require.NoError(t, err)

	baseBlob, baseSig := pub.signList(t, 2, 0, now.Add(48*time.Hour).Unix(), [][33]byte{v2})
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, baseBlob, baseSig))

	applyFuture := func(sequence uint32, effective time.Time, validator [][33]byte) list.Disposition {
		blob, signature := pub.signList(t, sequence, effective.Unix(), now.Add(72*time.Hour).Unix(), validator)
		return mustApply(t, agg, pub.manifestB64, blob, signature)
	}
	// The later sequence 8 establishes a maxSequence entry with a later
	// effective time, allowing sequence 5 to arrive out of order and then be
	// discarded when sequence 6 supersedes it.
	require.Equal(t, list.Pending, applyFuture(7, now.Add(3*time.Hour), [][33]byte{v7}))
	require.Equal(t, list.Pending, applyFuture(8, now.Add(5*time.Hour), [][33]byte{v8}))
	require.Equal(t, list.Pending, applyFuture(5, now.Add(3*time.Hour), [][33]byte{v5}))
	require.Equal(t, list.Pending, applyFuture(6, now.Add(2*time.Hour), [][33]byte{v6}))

	snapshot := agg.PublisherSnapshot()
	require.Len(t, snapshot, 1)
	_, hasFive := snapshot[0].Remaining[5]
	require.False(t, hasFive)

	mutableNow = now.Add(2*time.Hour + time.Minute)
	agg.Tick()
	snapshot = agg.PublisherSnapshot()
	require.Equal(t, uint32(6), snapshot[0].Sequence)
	_, hasSeven := snapshot[0].Remaining[7]
	_, hasEight := snapshot[0].Remaining[8]
	require.True(t, hasSeven)
	require.True(t, hasEight)
	_, masters := agg.TrustedValidators()
	require.Equal(t, [][33]byte{v6}, masters)
}

func TestAggregator_PendingPromotionAppliesEmbeddedManifest(t *testing.T) {
	pub := newPublisher(t, 0x71, 0x72)
	valMaster32, valMasterPriv := deterministicKey(0x73)
	valEph32, valEphPriv := deterministicKey(0x74)
	var valMaster, valEph [33]byte
	copy(valMaster[:], append([]byte{0xED}, valMaster32...))
	copy(valEph[:], append([]byte{0xED}, valEph32...))
	valManifestRaw := buildManifest(t, valMaster, valMasterPriv, valEph, valEphPriv, 1)
	valManifest := base64.StdEncoding.EncodeToString(valManifestRaw)

	now := fixedClock()()
	mutableNow := now
	validatorCache := manifest.NewCache(1)
	parsedManifest, err := manifest.Deserialize(valManifestRaw)
	require.NoError(t, err)
	require.Equal(t, manifest.AcceptedProbation, validatorCache.ApplyManifest(parsedManifest, manifest.Capped))
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: validatorCache,
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return mutableNow },
	})
	require.NoError(t, err)

	type entry struct {
		ValidationPublicKey string `json:"validation_public_key"`
		Manifest            string `json:"manifest,omitempty"`
	}
	body := struct {
		Sequence   uint32  `json:"sequence"`
		Expiration uint32  `json:"expiration"`
		Effective  uint32  `json:"effective"`
		Validators []entry `json:"validators"`
	}{
		Sequence:   4,
		Expiration: uint32(now.Add(48*time.Hour).Unix() - protocol.RippleEpochUnix),
		Effective:  uint32(now.Add(2*time.Hour).Unix() - protocol.RippleEpochUnix),
		Validators: []entry{{
			ValidationPublicKey: hex.EncodeToString(valMaster[:]),
			Manifest:            valManifest,
		}},
	}
	jsonBytes, err := json.Marshal(body)
	require.NoError(t, err)
	blob := []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	signature := []byte(hex.EncodeToString(ed25519.Sign(pub.ephPriv, jsonBytes)))
	require.Equal(t, list.Pending, mustApply(t, agg, pub.manifestB64, blob, signature))
	require.True(t, validatorCache.IsUntrusted(valMaster))

	mutableNow = now.Add(3 * time.Hour)
	agg.Tick()
	if _, ok := validatorCache.GetSigningKey(valMaster); !ok {
		t.Fatal("pending embedded manifest was not applied at promotion")
	}
	require.True(t, agg.IsMasterListed(valMaster))
	require.False(t, validatorCache.IsUntrusted(valMaster))
	require.Zero(t, validatorCache.UntrustedCount())
}

func TestAggregatorExpiredPendingPromotionDoesNotApplyEmbeddedManifest(t *testing.T) {
	pub := newPublisher(t, 0x78, 0x79)
	valMaster32, valMasterPriv := deterministicKey(0x7a)
	valEph32, valEphPriv := deterministicKey(0x7b)
	var valMaster, valEph [33]byte
	copy(valMaster[:], append([]byte{0xED}, valMaster32...))
	copy(valEph[:], append([]byte{0xED}, valEph32...))
	valManifestRaw := buildManifest(t, valMaster, valMasterPriv, valEph, valEphPriv, 1)
	valManifest := base64.StdEncoding.EncodeToString(valManifestRaw)

	now := fixedClock()()
	mutableNow := now
	validatorCache := manifest.NewCache(1)
	parsedManifest, err := manifest.Deserialize(valManifestRaw)
	require.NoError(t, err)
	require.Equal(t, manifest.AcceptedProbation, validatorCache.ApplyManifest(parsedManifest, manifest.Capped))
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: validatorCache,
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return mutableNow },
	})
	require.NoError(t, err)
	type entry struct {
		ValidationPublicKey string `json:"validation_public_key"`
		Manifest            string `json:"manifest,omitempty"`
	}
	body := struct {
		Sequence   uint32  `json:"sequence"`
		Expiration uint32  `json:"expiration"`
		Effective  uint32  `json:"effective"`
		Validators []entry `json:"validators"`
	}{
		Sequence:   4,
		Expiration: uint32(now.Add(90*time.Minute).Unix() - protocol.RippleEpochUnix),
		Effective:  uint32(now.Add(time.Hour).Unix() - protocol.RippleEpochUnix),
		Validators: []entry{{
			ValidationPublicKey: hex.EncodeToString(valMaster[:]),
			Manifest:            valManifest,
		}},
	}
	jsonBytes, err := json.Marshal(body)
	require.NoError(t, err)
	blob := []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	signature := []byte(hex.EncodeToString(ed25519.Sign(pub.ephPriv, jsonBytes)))
	require.Equal(t, list.Pending, mustApply(t, agg, pub.manifestB64, blob, signature))

	mutableNow = now.Add(2 * time.Hour)
	agg.Tick()
	require.False(t, agg.IsMasterListed(valMaster))
	require.True(t, validatorCache.IsUntrusted(valMaster))
	require.Equal(t, 1, validatorCache.UntrustedCount())
}

func TestAggregatorExpiredPendingPromotionAppliesManifestListedByAnotherPublisher(t *testing.T) {
	expiredPub := newPublisher(t, 0x80, 0x81)
	activePub := newPublisher(t, 0x82, 0x83)
	valMaster32, valMasterPriv := deterministicKey(0x84)
	valEph32, valEphPriv := deterministicKey(0x85)
	var valMaster, valEph [33]byte
	copy(valMaster[:], append([]byte{0xED}, valMaster32...))
	copy(valEph[:], append([]byte{0xED}, valEph32...))
	valManifestRaw := buildManifest(t, valMaster, valMasterPriv, valEph, valEphPriv, 1)
	valManifest := base64.StdEncoding.EncodeToString(valManifestRaw)

	now := fixedClock()()
	mutableNow := now
	validatorCache := manifest.NewCache(1)
	agg, err := list.New(list.Config{
		PublisherKeys: []list.PublisherKey{
			list.PublisherKey(expiredPub.masterPub),
			list.PublisherKey(activePub.masterPub),
		},
		Threshold:          1,
		ValidatorManifests: validatorCache,
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return mutableNow },
	})
	require.NoError(t, err)
	activeBlob, activeSignature := activePub.signList(t, 1, 0, now.Add(24*time.Hour).Unix(), [][33]byte{valMaster})
	require.Equal(t, list.Accepted, mustApply(t, agg, activePub.manifestB64, activeBlob, activeSignature))
	parsedManifest, err := manifest.Deserialize(valManifestRaw)
	require.NoError(t, err)
	require.Equal(t, manifest.AcceptedProbation, validatorCache.ApplyManifest(parsedManifest, manifest.Capped))

	type entry struct {
		ValidationPublicKey string `json:"validation_public_key"`
		Manifest            string `json:"manifest,omitempty"`
	}
	body := struct {
		Sequence   uint32  `json:"sequence"`
		Expiration uint32  `json:"expiration"`
		Effective  uint32  `json:"effective"`
		Validators []entry `json:"validators"`
	}{
		Sequence:   4,
		Expiration: uint32(now.Add(90*time.Minute).Unix() - protocol.RippleEpochUnix),
		Effective:  uint32(now.Add(time.Hour).Unix() - protocol.RippleEpochUnix),
		Validators: []entry{{
			ValidationPublicKey: hex.EncodeToString(valMaster[:]),
			Manifest:            valManifest,
		}},
	}
	jsonBytes, err := json.Marshal(body)
	require.NoError(t, err)
	blob := []byte(base64.StdEncoding.EncodeToString(jsonBytes))
	signature := []byte(hex.EncodeToString(ed25519.Sign(expiredPub.ephPriv, jsonBytes)))
	require.Equal(t, list.Pending, mustApply(t, agg, expiredPub.manifestB64, blob, signature))

	mutableNow = now.Add(2 * time.Hour)
	agg.Tick()
	require.True(t, agg.IsMasterListed(valMaster))
	require.False(t, validatorCache.IsUntrusted(valMaster))
	require.Zero(t, validatorCache.UntrustedCount())
}

func TestAggregatorOnChangeCallbackBoundaries(t *testing.T) {
	newCase := func(t *testing.T, seed byte) (*list.Aggregator, *publisherFixture, []byte, []byte, [33]byte) {
		t.Helper()
		pub := newPublisher(t, seed, seed+1)
		validator := derivedValidatorKey(seed + 2)
		agg, err := list.New(list.Config{
			PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
			Threshold:          1,
			ValidatorManifests: manifest.NewCache(),
			PublisherManifests: manifest.NewCache(),
			Clock:              fixedClock(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		blob, signature := pub.signList(t, 1, 0, fixedClock()().Add(24*time.Hour).Unix(), [][33]byte{validator})
		return agg, pub, blob, signature, validator
	}

	t.Run("reentry", func(t *testing.T) {
		agg, pub, blob, signature, _ := newCase(t, 0x71)
		called := false
		agg.OnChange(func(_ []consensus.NodeID, _ [][33]byte) {
			called = true
			if got := agg.PublisherCount(); got != 1 {
				t.Errorf("PublisherCount from callback: %d", got)
			}
		})
		if d, _, _ := agg.ApplyList(pub.manifestB64, blob, signature, 1, "test://"); d != list.Accepted {
			t.Fatalf("ApplyList: %s", d)
		}
		if !called {
			t.Fatal("callback was not invoked")
		}
	})

	t.Run("slow callback does not hold aggregator lock", func(t *testing.T) {
		agg, pub, blob, signature, _ := newCase(t, 0x74)
		entered := make(chan struct{})
		release := make(chan struct{})
		agg.OnChange(func(_ []consensus.NodeID, _ [][33]byte) {
			close(entered)
			<-release
		})
		applyDone := make(chan struct{})
		go func() {
			agg.ApplyList(pub.manifestB64, blob, signature, 1, "test://")
			close(applyDone)
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("callback did not start")
		}
		readDone := make(chan struct{})
		go func() {
			_ = agg.PublisherCount()
			close(readDone)
		}()
		select {
		case <-readDone:
		case <-time.After(time.Second):
			t.Fatal("callback held aggregator lock")
		}
		close(release)
		select {
		case <-applyDone:
		case <-time.After(time.Second):
			t.Fatal("ApplyList did not return after callback release")
		}
	})

	t.Run("panic is contained", func(t *testing.T) {
		agg, pub, blob, signature, _ := newCase(t, 0x77)
		agg.OnChange(func(_ []consensus.NodeID, _ [][33]byte) { panic("test panic") })
		if d, _, _ := agg.ApplyList(pub.manifestB64, blob, signature, 1, "test://"); d != list.Accepted {
			t.Fatalf("ApplyList: %s", d)
		}
		if got := agg.PublisherSnapshot()[0].Sequence; got != 1 {
			t.Fatalf("state not committed after callback panic: %d", got)
		}
	})

	t.Run("payload isolation", func(t *testing.T) {
		agg, pub, blob, signature, validator := newCase(t, 0x7a)
		agg.OnChange(func(validators []consensus.NodeID, masters [][33]byte) {
			validators[0][0] ^= 0xff
			masters[0][0] ^= 0xff
		})
		if d, _, _ := agg.ApplyList(pub.manifestB64, blob, signature, 1, "test://"); d != list.Accepted {
			t.Fatalf("ApplyList: %s", d)
		}
		_, masters := agg.TrustedValidators()
		if len(masters) != 1 || masters[0] != validator {
			t.Fatalf("callback mutated aggregator payload: %+v", masters)
		}
	})
}

func mustApply(t *testing.T, agg *list.Aggregator, publisherManifest, blob, signature []byte) list.Disposition {
	t.Helper()
	d, _, _ := agg.ApplyList(publisherManifest, blob, signature, 1, "test://")
	return d
}
