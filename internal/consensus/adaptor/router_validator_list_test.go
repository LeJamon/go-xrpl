package adaptor

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppendUint32BE(t *testing.T) {
	tests := []struct {
		v    uint32
		want []byte
	}{
		{0, []byte{0, 0, 0, 0}},
		{1, []byte{0, 0, 0, 1}},
		{0xDEADBEEF, []byte{0xDE, 0xAD, 0xBE, 0xEF}},
		{0xFFFFFFFF, []byte{0xFF, 0xFF, 0xFF, 0xFF}},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, appendUint32BE(nil, tc.v), "v=%x", tc.v)
	}
	assert.Equal(t, []byte{0, 0, 0, 1, 0, 0, 0, 2}, appendUint32BE(appendUint32BE(nil, 1), 2))
}

func TestAppendLengthPrefixed(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "nil", data: nil},
		{name: "three bytes", data: []byte{0xAA, 0xBB, 0xCC}},
		{name: "1 KiB", data: bytes.Repeat([]byte{0xAB}, 1024)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := append(binary.BigEndian.AppendUint32(nil, uint32(len(tc.data))), tc.data...)
			assert.Equal(t, want, appendLengthPrefixed(nil, tc.data))
		})
	}
}

func TestValidatorListCollectionSemanticHash(t *testing.T) {
	coll := &message.ValidatorListCollection{
		Version:  2,
		Manifest: []byte("manifest"),
		Blobs: []message.ValidatorBlobInfo{
			{Manifest: []byte("bm1"), Blob: []byte("b1"), Signature: []byte("s1")},
			{Manifest: []byte("bm2"), Blob: []byte("b2"), Signature: []byte("s2")},
		},
	}
	assert.Equal(t, validatorListCollectionSemanticHash(coll), validatorListCollectionSemanticHash(coll), "deterministic")

	// version(4) + len("m")(4) + "m"(1)
	h := validatorListCollectionSemanticHash(&message.ValidatorListCollection{Version: 2, Manifest: []byte("m")})
	assert.Equal(t, []byte{0, 0, 0, 2, 0, 0, 0, 1, 'm'}, h)

	newerVersion := *coll
	newerVersion.Version = 3
	fewerBlobs := *coll
	fewerBlobs.Blobs = coll.Blobs[:1]
	tests := []struct {
		name string
		a, b *message.ValidatorListCollection
	}{
		{name: "version", a: coll, b: &newerVersion},
		{name: "blob count", a: coll, b: &fewerBlobs},
		{
			name: "omitted versus empty blob manifest",
			a: &message.ValidatorListCollection{
				Version:  2,
				Manifest: []byte("m"),
				Blobs:    []message.ValidatorBlobInfo{{Blob: []byte("b"), Signature: []byte("s")}},
			},
			b: &message.ValidatorListCollection{
				Version:  2,
				Manifest: []byte("m"),
				Blobs:    []message.ValidatorBlobInfo{{Manifest: []byte{}, Blob: []byte("b"), Signature: []byte("s")}},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.NotEqual(t, validatorListCollectionSemanticHash(tc.a), validatorListCollectionSemanticHash(tc.b))
		})
	}
}

func TestChargePeerForDisposition(t *testing.T) {
	tests := []struct {
		disposition validatorlist.Disposition
		prefix      string
		wantReason  string
	}{
		{disposition: validatorlist.Accepted, prefix: "vl"},
		{disposition: validatorlist.Expired, prefix: "vl"},
		{disposition: validatorlist.Pending, prefix: "vl"},
		{disposition: validatorlist.Malformed, prefix: "vl"},
		{disposition: validatorlist.SameSequence, prefix: "vl", wantReason: "vl-useless-same_sequence"},
		{disposition: validatorlist.KnownSequence, prefix: "vl", wantReason: "vl-useless-known_sequence"},
		{disposition: validatorlist.Untrusted, prefix: "pfx", wantReason: "pfx-useless-untrusted"},
		{disposition: validatorlist.Stale, prefix: "vl-coll", wantReason: "vl-coll-baddata-stale"},
		{disposition: validatorlist.UnsupportedVersion, prefix: "vl", wantReason: "vl-baddata-unsupported_version"},
		{disposition: validatorlist.Invalid, prefix: "vl", wantReason: "vl-badsig-invalid"},
	}
	for _, tc := range tests {
		t.Run(tc.disposition.String(), func(t *testing.T) {
			r, rs := makeRouterWithBadDataRecorder(t)
			chargePeerForDisposition(r, nil, 42, tc.prefix, tc.disposition)
			if tc.wantReason == "" {
				assert.Empty(t, rs.getBadDataCalls())
				return
			}
			assert.Equal(t, []badDataCall{{peerID: 42, reason: tc.wantReason}}, rs.getBadDataCalls())
		})
	}
}

func TestRouterPeerSiteWithoutOverlay(t *testing.T) {
	r, _ := makeRouterWithBadDataRecorder(t)
	for peer, want := range map[peermanagement.PeerID]string{
		0:          "peer:0",
		99:         "peer:99",
		0xFFFFFFFF: "peer:4294967295",
	} {
		assert.Equal(t, want, r.peerSite(peer))
	}
}

func TestHandleValidatorListCollectionCharges(t *testing.T) {
	signedLooking := func(tag string) []byte {
		return encodePayload(t, &message.ValidatorListCollection{
			Version:  2,
			Manifest: []byte(tag + "-m"),
			Blobs:    []message.ValidatorBlobInfo{{Blob: []byte(tag + "-b"), Signature: []byte(tag + "-s")}},
		})
	}
	oversized := bytes.Repeat([]byte{'A'}, manifest.MaxManifestBase64+1)
	oversizedManifest := encodePayload(t, &message.ValidatorListCollection{
		Version:  2,
		Manifest: oversized,
		Blobs:    []message.ValidatorBlobInfo{{Blob: []byte("b"), Signature: []byte("s")}},
	})
	oversizedBlobManifest := encodePayload(t, &message.ValidatorListCollection{
		Version:  2,
		Manifest: []byte(base64.StdEncoding.EncodeToString(buildWireManifest(t, 1, 0x11, 0x12))),
		Blobs:    []message.ValidatorBlobInfo{{Manifest: oversized, Blob: []byte("b"), Signature: []byte("s")}},
	})
	type delivery struct {
		peer    uint64
		payload []byte
	}
	tests := []struct {
		name           string
		withoutList    bool
		withoutSeenSet bool
		deliveries     []delivery
		wantCharges    []badDataCall
	}{
		{
			name:        "no aggregator ignores collection",
			withoutList: true,
			deliveries: []delivery{{1, encodePayload(t, &message.ValidatorListCollection{
				Version: 2, Blobs: []message.ValidatorBlobInfo{{Blob: []byte("b")}},
			})}},
		},
		{
			name:        "undecodable payload",
			deliveries:  []delivery{{6, []byte{0xFF, 0xFE, 0xFD}}},
			wantCharges: []badDataCall{{6, "vl-coll-decode"}},
		},
		{
			name: "unsupported version",
			deliveries: []delivery{{8, encodePayload(t, &message.ValidatorListCollection{
				Version: 1, Blobs: []message.ValidatorBlobInfo{{Blob: []byte("b")}},
			})}},
			wantCharges: []badDataCall{{8, "vl-coll-wrong-version"}},
		},
		{
			name:        "no blobs",
			deliveries:  []delivery{{9, encodePayload(t, &message.ValidatorListCollection{Version: 2})}},
			wantCharges: []badDataCall{{9, "vl-coll-no-blobs"}},
		},
		{
			name:        "malformed publisher manifest",
			deliveries:  []delivery{{16, signedLooking("cut")}},
			wantCharges: []badDataCall{{16, "vl-coll-badsig-invalid"}},
		},
		{
			name:        "oversized publisher manifest",
			deliveries:  []delivery{{17, oversizedManifest}, {17, oversizedManifest}},
			wantCharges: []badDataCall{{17, "vl-coll-oversized-manifest"}, {17, "vl-coll-oversized-manifest"}},
		},
		{
			name:        "oversized blob manifest from an untrusted publisher",
			deliveries:  []delivery{{18, oversizedBlobManifest}, {18, oversizedBlobManifest}},
			wantCharges: []badDataCall{{18, "vl-coll-oversized-manifest"}, {18, "vl-coll-oversized-manifest"}},
		},
		{
			name:        "duplicate from another peer",
			deliveries:  []delivery{{20, signedLooking("dup")}, {21, signedLooking("dup")}},
			wantCharges: []badDataCall{{20, "vl-coll-badsig-invalid"}, {21, "vl-coll-duplicate"}},
		},
		{
			name:           "no suppression set re-evaluates each delivery",
			withoutSeenSet: true,
			deliveries:     []delivery{{60, signedLooking("nms")}, {61, signedLooking("nms")}},
			wantCharges:    []badDataCall{{60, "vl-coll-badsig-invalid"}, {61, "vl-coll-badsig-invalid"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var opts []fixtureOption
			if !tc.withoutList {
				agg, err := validatorlist.New(validatorlist.Config{})
				require.NoError(t, err)
				opts = append(opts, withDeps(func(d *routerDeps) { d.validatorList = agg }))
			}
			r, rs := makeRouterWithBadDataRecorder(t, opts...)
			if tc.withoutSeenSet {
				r.messageSeen = nil
			}
			for _, d := range tc.deliveries {
				r.handleValidatorListCollection(&peermanagement.InboundMessage{
					PeerID:  peermanagement.PeerID(d.peer),
					Type:    message.TypeValidatorListCollection,
					Payload: d.payload,
				})
			}
			if len(tc.wantCharges) == 0 {
				assert.Empty(t, rs.getBadDataCalls())
				return
			}
			assert.Equal(t, tc.wantCharges, rs.getBadDataCalls())
		})
	}
}

type peerFrame struct {
	peerID uint64
	frame  []byte
}

type peerFrameRecorder struct {
	mu     sync.Mutex
	frames []peerFrame
	failOn uint64
}

func (s *peerFrameRecorder) SendToPeer(peerID uint64, frame []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failOn != 0 && peerID == s.failOn {
		return errors.New("send error")
	}
	s.frames = append(s.frames, peerFrame{peerID: peerID, frame: bytes.Clone(frame)})
	return nil
}

func (s *peerFrameRecorder) sent() []peerFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]peerFrame(nil), s.frames...)
}

func TestRouterBroadcasterActivePeersWithoutOverlay(t *testing.T) {
	var nilBroadcaster *routerBroadcaster
	assert.Nil(t, nilBroadcaster.ActivePeers())
	assert.Nil(t, (&routerBroadcaster{}).ActivePeers())
}

func TestNewValidatorListBroadcasterSharesSuppression(t *testing.T) {
	r, _ := makeRouterWithBadDataRecorder(t)
	b := r.newValidatorListBroadcaster(nil)
	require.NotNil(t, b)
	assert.Equal(t, r.messageSeen, b.suppression)
}

func TestRouterBroadcasterSendCollection(t *testing.T) {
	oneBlob := []validatorlist.BroadcastBlob{{Blob: []byte("b"), Signature: []byte("s")}}
	tests := []struct {
		name          string
		withoutSender bool
		failOn        uint64
		maxFrameSize  int
		manifest      string
		blobs         []validatorlist.BroadcastBlob
		sends         int
		wantErrText   string
		wantFrames    int
	}{
		{name: "nil sender", withoutSender: true, manifest: "m", wantErrText: "nil sender"},
		{name: "no blobs", manifest: "m", wantErrText: "at least one blob"},
		{name: "no blobs with tiny frame limit", maxFrameSize: 1, manifest: "manifest", wantErrText: "at least one blob"},
		{name: "send error", failOn: 66, manifest: "m", blobs: oneBlob, wantErrText: "send error"},
		{
			name:       "single blob",
			manifest:   "manifest",
			blobs:      []validatorlist.BroadcastBlob{{Manifest: []byte("bm1"), Blob: []byte("b1"), Signature: []byte("s1")}},
			wantFrames: 1,
		},
		{
			name:     "several blobs fit one frame",
			manifest: "pub-manifest",
			blobs: []validatorlist.BroadcastBlob{
				{Manifest: []byte("bm1"), Blob: []byte("b1"), Signature: []byte("s1")},
				{Manifest: []byte("bm2"), Blob: []byte("b2"), Signature: []byte("s2")},
				{Blob: []byte("b3"), Signature: []byte("s3")},
			},
			wantFrames: 1,
		},
		{name: "repeat without suppression delivers again", manifest: "m", blobs: oneBlob, sends: 2, wantFrames: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &peerFrameRecorder{failOn: tc.failOn}
			b := &routerBroadcaster{sender: rec}
			if tc.withoutSender {
				b = &routerBroadcaster{}
			}
			b.maxCollectionFrameSize = tc.maxFrameSize
			const peer = 66
			for range max(tc.sends, 1) {
				err := b.SendCollection(peer, []byte(tc.manifest), tc.blobs, 2)
				if tc.wantErrText != "" {
					require.ErrorContains(t, err, tc.wantErrText)
					continue
				}
				require.NoError(t, err)
			}
			frames := rec.sent()
			require.Len(t, frames, tc.wantFrames)
			for _, f := range frames {
				assert.Equal(t, uint64(peer), f.peerID)
				assert.NotEmpty(t, f.frame)
			}
		})
	}
}

func TestRouterBroadcasterSplitsOversizeCollections(t *testing.T) {
	tests := []struct {
		name          string
		maxFrameSize  int
		blobs         []validatorlist.BroadcastBlob
		wantManifests [][]byte
	}{
		{
			name:         "one blob per frame",
			maxFrameSize: 40,
			blobs: []validatorlist.BroadcastBlob{
				{Manifest: []byte("local-1"), Blob: []byte("blob-1"), Signature: []byte("sig-1")},
				{Manifest: []byte("local-2"), Blob: []byte("blob-2"), Signature: []byte("sig-2")},
				{Blob: []byte("blob-3"), Signature: []byte("sig-3")},
			},
			wantManifests: [][]byte{[]byte("local-1"), []byte("local-2"), nil},
		},
		{
			name:          "oversize singleton is still sent",
			maxFrameSize:  1,
			blobs:         []validatorlist.BroadcastBlob{{Manifest: []byte("local"), Blob: []byte("blob"), Signature: []byte("sig")}},
			wantManifests: [][]byte{[]byte("local")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &peerFrameRecorder{}
			b := &routerBroadcaster{sender: rec}
			b.maxCollectionFrameSize = tc.maxFrameSize
			require.NoError(t, b.SendCollection(88, []byte("publisher"), tc.blobs, 2))

			frames := rec.sent()
			require.Len(t, frames, len(tc.wantManifests))
			for i, f := range frames {
				header, err := message.DecodeHeader(f.frame)
				require.NoError(t, err)
				require.Equal(t, message.TypeValidatorListCollection, header.MessageType)
				decoded, err := message.Decode(header.MessageType, f.frame[header.HeaderSize():])
				require.NoError(t, err)
				coll, ok := decoded.(*message.ValidatorListCollection)
				require.True(t, ok)
				require.Equal(t, uint32(2), coll.Version)
				require.Equal(t, []byte("publisher"), coll.Manifest)
				require.Len(t, coll.Blobs, 1)
				require.Equal(t, tc.wantManifests[i], coll.Blobs[0].Manifest)
				require.Equal(t, tc.blobs[i].Blob, coll.Blobs[0].Blob)
			}
		})
	}
}

func TestRouterBroadcasterSuppressesRepeatSendsUntilExpiry(t *testing.T) {
	rec := &peerFrameRecorder{}
	r, _ := makeRouterWithBadDataRecorder(t)
	b := r.newValidatorListBroadcaster(rec)
	now := time.Unix(1_700_000_000, 0)
	r.messageSeen.now = func() time.Time { return now }

	blobs := []validatorlist.BroadcastBlob{{Blob: []byte("b"), Signature: []byte("s")}}
	require.NoError(t, b.SendCollection(77, []byte("m"), blobs, 2))
	require.NoError(t, b.SendCollection(77, []byte("m"), blobs, 2))

	assert.Len(t, rec.sent(), 1, "second send to same peer must be suppressed")

	now = now.Add(messageDedupTTL)
	require.NoError(t, b.SendCollection(77, []byte("m"), blobs, 2))
	assert.Len(t, rec.sent(), 2, "expired peer association must not suppress a send")
}
