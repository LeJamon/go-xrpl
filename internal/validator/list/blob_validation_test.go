package list_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/stretchr/testify/require"
)

func newBlobTestAggregator(t *testing.T) (*publisherFixture, *list.Aggregator) {
	t.Helper()
	pub := newPublisher(t, 0x01, 0x02)
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Clock:              fixedClock(),
	})
	require.NoError(t, err)
	return pub, agg
}

func requireInvalidReplacement(t *testing.T, raw string) {
	t.Helper()
	pub, agg := newBlobTestAggregator(t)
	listed := [][33]byte{derivedValidatorKey(0x20)}
	blob, sig := pub.signList(t, 1, 0, fixedClock()().Add(time.Hour).Unix(), listed)
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, blob, sig))
	before := agg.PublisherSnapshot()

	blob, sig = pub.signBlob([]byte(raw))
	require.Equal(t, list.Invalid, mustApply(t, agg, pub.manifestB64, blob, sig))
	require.Equal(t, before, agg.PublisherSnapshot())
	_, trusted := agg.TrustedValidators()
	require.Equal(t, listed, trusted)
}

func TestAggregator_ApplyList_InvalidDocument(t *testing.T) {
	const prefix = `{"sequence":2,"expiration":2000000000,`
	for _, tc := range []struct {
		name string
		body string
	}{
		{"duplicate sequence", `"sequence":3,"validators":[]}`},
		{"duplicate key", `"validators":[{"validation_public_key":null,"validation_public_key":"zz"}]}`},
		{"escaped duplicate", `"validators":[{"manifest":"a","\u006danifest":"b"}]}`},
		{"nested duplicate", `"validators":[{"extra":{"x":1,"x":2}}]}`},
		{"equivalent surrogate pairs", `"validators":[{"\uD83D\u0041":1,"\uD83D\uDC41":2}]}`},
		{"oversized integer", `"validators":[4294967296]}`},
		{"undersized integer", `"validators":[{"validation_public_key":-2147483649}]}`},
		{"real overflow", `"validators":[{"manifest":1e400}]}`},
		{"real underflow", `"validators":[],"extra":1e-400}`},
		{"excess depth", `"validators":[],"extra":` + strings.Repeat("[", 25) + "0" + strings.Repeat("]", 25) + "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireInvalidReplacement(t, prefix+tc.body)
		})
	}
}

func TestAggregator_ApplyList_InvalidIntegerFields(t *testing.T) {
	for _, field := range []string{"sequence", "expiration", "effective"} {
		for _, raw := range []string{"null", "-1", "2147483648", "4294967295", "2.0", "2e0", "true", `"2"`} {
			t.Run(field+"/"+raw, func(t *testing.T) {
				values := map[string]string{"sequence": "2", "expiration": "2000000000", "effective": "0"}
				values[field] = raw
				requireInvalidReplacement(t, fmt.Sprintf(`{"sequence":%s,"expiration":%s,"effective":%s,"validators":[]}`,
					values["sequence"], values["expiration"], values["effective"]))
			})
		}
	}
}

func TestAggregator_ApplyList_ReaderBoundaries(t *testing.T) {
	pub, agg := newBlobTestAggregator(t)
	nested := strings.Repeat("[", 24) + "0" + strings.Repeat("]", 24)
	raw := `{/*list*/"sequence":2147483647,"expiration":2147483647,"effective":-0,` +
		`"validators":[4294967295,-2147483648],"extra":` + nested + `} trailing`
	blob, sig := pub.signBlob([]byte(raw))
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, blob, sig))
	snapshot := agg.PublisherSnapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, uint32(2147483647), snapshot[0].Sequence)
	require.True(t, snapshot[0].EffectiveSet)
}

func TestAggregator_ApplyList_SurrogateEscapesInIgnoredEntries(t *testing.T) {
	pub, agg := newBlobTestAggregator(t)
	key := derivedValidatorKey(0x20)
	raw := fmt.Sprintf(`{"sequence":1,"expiration":2000000000,"validators":[
		"\uD83D\u0041",{"\uDC01":1,"\uDC02":2},{"validation_public_key":"%x"}
	]}`, key)
	blob, sig := pub.signBlob([]byte(raw))
	require.Equal(t, list.Accepted, mustApply(t, agg, pub.manifestB64, blob, sig))
	_, trusted := agg.TrustedValidators()
	require.Equal(t, [][33]byte{key}, trusted)
}
