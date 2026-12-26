package list_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/validator/list"
)

// validV1Envelope builds the JSON envelope body a publisher site serves
// for a single accepted v1 list.
func validV1Envelope(t *testing.T, pub *publisherFixture, validators [][33]byte) []byte {
	t.Helper()
	exp := time.Now().Add(24 * time.Hour).Unix()
	blob, sig := pub.signList(t, 1, 0, exp, validators)
	env := map[string]any{
		"manifest":  string(pub.manifestB64),
		"blob":      string(blob),
		"signature": string(sig),
		"version":   1,
	}
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return body
}

func withRefreshInterval(t *testing.T, body []byte, value string) []byte {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	envelope["refresh_interval"] = json.RawMessage(value)
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope with refresh interval: %v", err)
	}
	return body
}

func waitForSiteRefresh(t *testing.T, agg *list.Aggregator) list.SiteInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snapshot := agg.SiteSnapshot()
		if len(snapshot) == 1 && !snapshot[0].LastFetched.IsZero() {
			return snapshot[0]
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("site did not finish a fetch")
	return list.SiteInfo{}
}

func TestSitePollerRefreshIntervalAsUIntSemantics(t *testing.T) {
	for i, tc := range []struct {
		name        string
		value       string
		wantError   string
		wantDisp    list.Disposition
		wantApplied bool
	}{
		{name: "integer above uint32 is bad json", value: "4294967296", wantError: "bad json", wantDisp: list.Malformed},
		{name: "integer below int32 is bad json", value: "-2147483649", wantError: "bad json", wantDisp: list.Malformed},
		{name: "invalid real is bad json", value: "1e400", wantError: "bad json", wantDisp: list.Malformed},
		{name: "real underflow is bad json", value: "1e-400", wantError: "bad json", wantDisp: list.Malformed},
		{name: "negative integer applies then fails", value: "-1", wantError: "Negative integer can not be converted to unsigned integer", wantDisp: list.Invalid, wantApplied: true},
		{name: "negative real applies then fails", value: "-1.5", wantError: "Real out of unsigned integer range", wantDisp: list.Invalid, wantApplied: true},
		{name: "real above uint32 applies then fails", value: "4294967296.5", wantError: "Real out of unsigned integer range", wantDisp: list.Invalid, wantApplied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub := newPublisher(t, byte(0x80+i), byte(0x90+i))
			body := withRefreshInterval(t, validV1Envelope(t, pub, [][33]byte{derivedValidatorKey(byte(0xa0 + i))}), tc.value)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
			}))
			defer server.Close()

			agg, err := list.New(list.Config{
				PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
				SiteURIs:           []string{server.URL},
				Threshold:          1,
				ValidatorManifests: manifest.NewCache(),
				PublisherManifests: manifest.NewCache(),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			poller, err := list.NewSitePoller([]string{server.URL}, agg, nil)
			if err != nil {
				t.Fatalf("NewSitePoller: %v", err)
			}
			poller.Start(t.Context())
			defer poller.Stop()
			site := waitForSiteRefresh(t, agg)
			if site.LastError != tc.wantError {
				t.Fatalf("last_refresh_message = %q, want %q", site.LastError, tc.wantError)
			}
			if site.LastDisposition != tc.wantDisp {
				t.Fatalf("last disposition = %s, want %s", site.LastDisposition, tc.wantDisp)
			}
			publishers := agg.PublisherSnapshot()
			applied := len(publishers) == 1 && publishers[0].Sequence == 1
			if applied != tc.wantApplied {
				t.Fatalf("list applied = %v, want %v; publishers = %+v", applied, tc.wantApplied, publishers)
			}
		})
	}
}

// TestSitePoller_DoubleStartSingleLoop verifies that a second Start is a
// no-op: a rogue second runLoop would fetch concurrently with the first,
// pushing the observed peak in-flight count above one. The single-goroutine
// design (and the new started guard) keeps it at exactly one.
func TestSitePoller_DoubleStartSingleLoop(t *testing.T) {
	pub := newPublisher(t, 0x63, 0x64)
	v1 := derivedValidatorKey(0x71)
	body := validV1Envelope(t, pub, [][33]byte{v1})

	var inflight, peak int32
	served := make(chan struct{}, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := atomic.AddInt32(&inflight, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if cur <= p || atomic.CompareAndSwapInt32(&peak, p, cur) {
				break
			}
		}
		// Hold long relative to the poll interval so a second runLoop would
		// overlap this fetch and drive peak to 2.
		time.Sleep(25 * time.Millisecond)
		atomic.AddInt32(&inflight, -1)
		select {
		case served <- struct{}{}:
		default:
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		SiteURIs:           []string{srv.URL},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	poller, err := list.NewSitePoller([]string{srv.URL}, agg, nil)
	if err != nil {
		t.Fatalf("NewSitePoller: %v", err)
	}
	poller.SetInterval(5 * time.Millisecond)

	poller.Start(t.Context())
	poller.Start(t.Context()) // must be a no-op
	defer poller.Stop()

	for range 6 {
		select {
		case <-served:
		case <-time.After(3 * time.Second):
			t.Fatal("poller did not fetch the site")
		}
	}
	if p := atomic.LoadInt32(&peak); p != 1 {
		t.Fatalf("peak concurrent in-flight fetches = %d, want 1 (double Start spawned a second poll loop)", p)
	}
}

// TestSitePoller_RefreshesNextRefreshBeforeFetch verifies that fetchSite
// advances the RPC-visible next_refresh_time before the (possibly slow)
// fetch runs, so the validator_list_sites RPC never reports a stale,
// already-past value while a fetch is in flight.
func TestSitePoller_RefreshesNextRefreshBeforeFetch(t *testing.T) {
	pub := newPublisher(t, 0x61, 0x62)
	v1 := derivedValidatorKey(0x70)
	body := validV1Envelope(t, pub, [][33]byte{v1})

	var agg *list.Aggregator
	observed := make(chan time.Time, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Runs while the fetch is in flight. SetNextRefresh has already
		// run at the top of fetchSite, so the snapshot must show a fresh
		// future time, not the stale past value seeded below.
		if snap := agg.SiteSnapshot(); len(snap) == 1 {
			select {
			case observed <- snap[0].NextRefresh:
			default:
			}
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	a, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		SiteURIs:           []string{srv.URL},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	agg = a

	// Seed a stale, already-past next_refresh_time — the state the bug
	// leaves untouched for the duration of an in-flight fetch.
	agg.SetNextRefresh(srv.URL, time.Now().Add(-time.Hour))

	poller, err := list.NewSitePoller([]string{srv.URL}, agg, nil)
	if err != nil {
		t.Fatalf("NewSitePoller: %v", err)
	}
	poller.SetInterval(5 * time.Second) // future bump, comfortably ahead of now

	poller.Start(t.Context())
	defer poller.Stop()

	select {
	case got := <-observed:
		if !got.After(time.Now()) {
			t.Fatalf("next_refresh_time not refreshed before fetch: got %v, want a future time", got)
		}
		if after := waitForSiteRefresh(t, agg).NextRefresh; !after.Equal(got) {
			t.Fatalf("response without refresh_interval moved deadline from %v to %v", got, after)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poller never fetched the site")
	}
}

// TestAggregator_CacheWriteFailureDoesNotBlockIngest verifies that a failing
// cache write (read-only directory) does not change the apply disposition or
// drop the ingested state — the cache write is off the critical path and its
// failure is tolerated, matching rippled.
func TestAggregator_CacheWriteFailureDoesNotBlockIngest(t *testing.T) {
	pub := newPublisher(t, 0x65, 0x66)
	v1 := derivedValidatorKey(0x72)

	parent := t.TempDir()
	dir := filepath.Join(parent, "cache")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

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
	if err := agg.SetCacheDir(dir); err != nil {
		t.Fatalf("SetCacheDir: %v", err)
	}
	// Drop write permission so the deferred flush's WriteFile fails.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	now := fixedClock()()
	exp := now.Add(24 * time.Hour).Unix()
	blob, sig := pub.signList(t, 1, 0, exp, [][33]byte{v1})
	disp, _, _ := agg.ApplyList(pub.manifestB64, blob, sig, 1, "site://")
	if disp != list.Accepted {
		t.Fatalf("disposition with failing cache dir: got %s want Accepted", disp)
	}
	snap := agg.PublisherSnapshot()
	if len(snap) != 1 || snap[0].Status != list.StatusAvailable || snap[0].Sequence != 1 {
		t.Fatalf("ingest state not advanced despite tolerated cache failure: %+v", snap)
	}
}

// TestSitePoller_RestartAfterStop verifies that a Start after a Stop resumes
// polling, mirroring rippled's ValidatorSite::start which rearms after stop
// (ValidatorSite.cpp:171-172, :198). The started flag is cleared on Stop and
// each run owns a fresh stop channel, so the restart is not a silent no-op.
func TestSitePoller_RestartAfterStop(t *testing.T) {
	pub := newPublisher(t, 0x67, 0x68)
	v1 := derivedValidatorKey(0x73)
	body := validV1Envelope(t, pub, [][33]byte{v1})

	served := make(chan struct{}, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case served <- struct{}{}:
		default:
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		SiteURIs:           []string{srv.URL},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	poller, err := list.NewSitePoller([]string{srv.URL}, agg, nil)
	if err != nil {
		t.Fatalf("NewSitePoller: %v", err)
	}
	poller.SetInterval(5 * time.Millisecond)

	poller.Start(t.Context())
	select {
	case <-served:
	case <-time.After(3 * time.Second):
		t.Fatal("first Start did not fetch")
	}
	poller.Stop() // joins the loop goroutine; no fetch can be added after this

	// Drain any already-buffered fetch signals so the post-restart wait
	// observes a genuinely new fetch, not a leftover from the first run.
	for drained := false; !drained; {
		select {
		case <-served:
		default:
			drained = true
		}
	}

	poller.Start(t.Context()) // restart: must resume polling
	defer poller.Stop()
	select {
	case <-served:
	case <-time.After(3 * time.Second):
		t.Fatal("Start after Stop did not resume polling")
	}
}

func TestSitePoller_OnChangeMayStopPoller(t *testing.T) {
	pub := newPublisher(t, 0x69, 0x6a)
	body := validV1Envelope(t, pub, [][33]byte{derivedValidatorKey(0x74)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		SiteURIs:           []string{srv.URL},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	poller, err := list.NewSitePoller([]string{srv.URL}, agg, nil)
	if err != nil {
		t.Fatalf("NewSitePoller: %v", err)
	}
	poller.SetInterval(time.Hour)
	stopped := make(chan struct{})
	agg.OnChange(func(_ []consensus.NodeID, _ [][33]byte) {
		poller.Stop()
		close(stopped)
	})
	poller.Start(t.Context())
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("OnChange -> Stop deadlocked")
	}
}

func TestSitePoller_RevocationOnChangeMayStopPoller(t *testing.T) {
	pub := newPublisher(t, 0x75, 0x76)
	blob, signature := pub.signList(t, 1, 0, time.Now().Add(24*time.Hour).Unix(), [][33]byte{derivedValidatorKey(0x77)})
	revocation := buildRevocation(t, pub.masterPub, pub.masterPriv)
	body, err := json.Marshal(map[string]any{
		"manifest":  base64.StdEncoding.EncodeToString(revocation),
		"blob":      "",
		"signature": "",
		"version":   1,
	})
	if err != nil {
		t.Fatalf("marshal revocation envelope: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	agg, err := list.New(list.Config{
		PublisherKeys:      []list.PublisherKey{list.PublisherKey(pub.masterPub)},
		SiteURIs:           []string{srv.URL},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if disposition, _, _ := agg.ApplyList(pub.manifestB64, blob, signature, 1, "test://initial"); disposition != list.Accepted {
		t.Fatalf("initial disposition: got %s want accepted", disposition)
	}
	poller, err := list.NewSitePoller([]string{srv.URL}, agg, nil)
	if err != nil {
		t.Fatalf("NewSitePoller: %v", err)
	}
	poller.SetInterval(time.Hour)
	stopped := make(chan struct{})
	agg.OnChange(func(_ []consensus.NodeID, _ [][33]byte) {
		poller.Stop()
		close(stopped)
	})
	poller.Start(t.Context())
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("revocation OnChange -> Stop deadlocked")
	}
}
