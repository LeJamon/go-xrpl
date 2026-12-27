package list_test

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestAggregatorDuplicateValidatorEntriesCountAsSeparateVotes(t *testing.T) {
	pub := newPublisher(t, 0x91, 0x92)
	otherPub := newPublisher(t, 0x9e, 0x9f)
	var repeated [33]byte
	repeated[0] = 0x02
	for i := 1; i < len(repeated); i++ {
		repeated[i] = 0x11
	}
	single := derivedValidatorKey(0x93)

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub), list.PublisherKey(otherPub.masterPub)},
		Threshold:          2,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)

	now := fixedClock()()
	oddHex := "2" + strings.Repeat("11", 32)
	paddedHex := hex.EncodeToString(repeated[:])
	blob, signature := pub.signJSON(t, map[string]any{
		"sequence":   1,
		"expiration": now.Add(24*time.Hour).Unix() - protocol.RippleEpochUnix,
		"validators": []any{
			map[string]any{"validation_public_key": oddHex},
			map[string]any{"validation_public_key": paddedHex},
			map[string]any{"validation_public_key": hex.EncodeToString(single[:])},
		},
	})
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, blob, signature))

	_, masters := agg.TrustedValidators()
	require.Equal(t, [][33]byte{repeated}, masters)
	require.True(t, agg.IsMasterListed(repeated))
	require.True(t, agg.IsMasterListed(single))
	snapshot := agg.PublisherSnapshot()
	var published [][33]byte
	for _, publisher := range snapshot {
		if publisher.MasterKey == list.PublisherKey(pub.masterPub) {
			published = publisher.Validators
			break
		}
	}
	require.Equal(t, [][33]byte{repeated, repeated, single}, published)
}

func TestAggregatorDuplicateValidatorEntriesDropOnReplacement(t *testing.T) {
	pub := newPublisher(t, 0x94, 0x95)
	otherPub := newPublisher(t, 0xa0, 0xa1)
	validator := derivedValidatorKey(0x96)
	now := fixedClock()()

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub), list.PublisherKey(otherPub.masterPub)},
		Threshold:          2,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)

	duplicateBlob, duplicateSignature := pub.signList(
		t,
		1,
		0,
		now.Add(24*time.Hour).Unix(),
		[][33]byte{validator, validator},
	)
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, duplicateBlob, duplicateSignature))
	_, masters := agg.TrustedValidators()
	require.Equal(t, [][33]byte{validator}, masters)

	replacementBlob, replacementSignature := pub.signList(
		t,
		2,
		0,
		now.Add(24*time.Hour).Unix(),
		[][33]byte{validator},
	)
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, replacementBlob, replacementSignature))
	_, masters = agg.TrustedValidators()
	require.Empty(t, masters)
}

func TestAggregatorDuplicateValidatorEntriesAppearOnPendingPromotion(t *testing.T) {
	pub := newPublisher(t, 0x97, 0x98)
	otherPub := newPublisher(t, 0xa2, 0xa3)
	validator := derivedValidatorKey(0x99)
	now := fixedClock()()
	currentTime := now

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub), list.PublisherKey(otherPub.masterPub)},
		Threshold:          2,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              func() time.Time { return currentTime },
	})
	require.NoError(t, err)

	currentBlob, currentSignature := pub.signList(
		t,
		1,
		0,
		now.Add(24*time.Hour).Unix(),
		[][33]byte{validator},
	)
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, currentBlob, currentSignature))
	_, masters := agg.TrustedValidators()
	require.Empty(t, masters)

	pendingBlob, pendingSignature := pub.signList(
		t,
		2,
		now.Add(time.Hour).Unix(),
		now.Add(24*time.Hour).Unix(),
		[][33]byte{validator, validator},
	)
	require.Equal(t, list.Pending, mustApply(t, agg, pub.manifestB64, pendingBlob, pendingSignature))
	_, masters = agg.TrustedValidators()
	require.Empty(t, masters)

	currentTime = now.Add(time.Hour)
	agg.Tick()
	_, masters = agg.TrustedValidators()
	require.Equal(t, [][33]byte{validator}, masters)
}

func TestAggregatorDuplicateValidatorEntriesStillExcludeRevokedKeys(t *testing.T) {
	pub := newPublisher(t, 0x9a, 0x9b)
	otherPub := newPublisher(t, 0xa4, 0xa5)
	revoked := derivedValidatorKey(0x9c)
	kept := derivedValidatorKey(0x9d)
	_, revokedPrivate := deterministicKey(0x9c)
	validatorManifests := manifest.NewCache()

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub), list.PublisherKey(otherPub.masterPub)},
		Threshold:          2,
		ValidatorManifests: validatorManifests,
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)

	now := fixedClock()()
	blob, signature := pub.signList(
		t,
		1,
		0,
		now.Add(24*time.Hour).Unix(),
		[][33]byte{revoked, revoked, kept, kept},
	)
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, blob, signature))
	_, masters := agg.TrustedValidators()
	require.ElementsMatch(t, [][33]byte{revoked, kept}, masters)

	revocation, err := manifest.Deserialize(buildRevocation(t, revoked, revokedPrivate))
	require.NoError(t, err)
	require.Equal(t, manifest.Accepted, validatorManifests.ApplyManifest(revocation, manifest.Uncapped))
	agg.Tick()

	_, masters = agg.TrustedValidators()
	require.Equal(t, [][33]byte{kept}, masters)
	require.True(t, agg.IsMasterListed(revoked))
}
