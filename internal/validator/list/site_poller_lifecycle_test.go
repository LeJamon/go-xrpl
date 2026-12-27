package list

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnvelopeValidateShapePreservesPresenceAndType(t *testing.T) {
	tests := []struct {
		name string
		body string
		ok   bool
	}{
		{"v1 present empty", `{"manifest":"","blob":"","signature":"","version":1}`, true},
		{"v1 missing blob", `{"manifest":"","signature":"","version":1}`, false},
		{"v2 present empty", `{"manifest":"","version":2,"blobs_v2":[{"blob":"","signature":""}]}`, true},
		{"v2 missing signature", `{"manifest":"","version":2,"blobs_v2":[{"blob":""}]}`, false},
		{"v2 null manifest override", `{"manifest":"","version":2,"blobs_v2":[{"manifest":null,"blob":"","signature":""}]}`, false},
		{"unknown version uses v2 shape", `{"manifest":"","version":0,"blobs_v2":[{"blob":"","signature":""}]}`, true},
		{"missing version", `{"manifest":"","blobs_v2":[{"blob":"","signature":""}]}`, false},
		{"non-object root", `[]`, false},
		{"negative version", `{"manifest":"","version":-1,"blobs_v2":[{"blob":"","signature":""}]}`, false},
		{"version outside signed range", `{"manifest":"","version":2147483648,"blobs_v2":[{"blob":"","signature":""}]}`, false},
		{"wrong manifest type", `{"manifest":7,"blob":"","signature":"","version":1}`, false},
		{"duplicate manifest ends invalid", `{"manifest":"","manifest":null,"blob":"","signature":"","version":1}`, false},
		{"irrelevant field types", `{"manifest":"","blob":"","signature":"","version":1,"public_key":7,"refresh_interval":"later"}`, true},
		{"more than five blobs", `{"manifest":"","version":2,"blobs_v2":[{"blob":"","signature":""},{"blob":"","signature":""},{"blob":"","signature":""},{"blob":"","signature":""},{"blob":"","signature":""},{"blob":"","signature":""}]}`, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var env envelope
			if err := json.Unmarshal([]byte(test.body), &env); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if got := env.validateShape() == nil; got != test.ok {
				t.Fatalf("validateShape success = %v, want %v", got, test.ok)
			}
		})
	}
}

func mustURLForTest(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	return u
}

func newPollerForLifecycleTest(t *testing.T, uri string) *SitePoller {
	t.Helper()
	agg, err := New(Config{PublisherKeys: []PublisherKey{{0xed, 1}}, SiteURIs: []string{uri}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	poller, err := NewSitePoller([]string{uri}, agg, nil)
	if err != nil {
		t.Fatalf("NewSitePoller: %v", err)
	}
	return poller
}

func TestSitePollerClonesHTTPClientAndClampsTimeout(t *testing.T) {
	poller := newPollerForLifecycleTest(t, "https://example.com/list")
	caller := &http.Client{Timeout: time.Hour}
	poller.SetHTTPClient(caller)
	if caller.Timeout != time.Hour {
		t.Fatal("SetHTTPClient mutated caller client")
	}
	if poller.client == caller || poller.client.Timeout != defaultRequestTimeout {
		t.Fatalf("client clone/timeout: same=%v timeout=%v", poller.client == caller, poller.client.Timeout)
	}
	if err := poller.client.CheckRedirect(&http.Request{URL: mustURLForTest(t, "file:///tmp/x")}, nil); err == nil {
		t.Fatal("redirect policy allowed non-http scheme")
	}
	short := &http.Client{Timeout: time.Second}
	poller = newPollerForLifecycleTest(t, "https://example.com/list")
	poller.SetHTTPClient(short)
	if poller.client.Timeout != time.Second || short.CheckRedirect != nil {
		t.Fatal("short timeout or caller redirect policy was not preserved/isolated")
	}
}

func TestSitePollerCanceledContextCanRestart(t *testing.T) {
	var served atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		_, _ = w.Write([]byte(`{"version":1,"manifest":"bad","blob":"bad","signature":"bad"}`))
	}))
	defer server.Close()
	poller := newPollerForLifecycleTest(t, server.URL)
	poller.SetInterval(time.Millisecond)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	poller.Start(canceled)
	poller.Stop()
	poller.Start(context.Background())
	defer poller.Stop()
	deadline := time.Now().Add(time.Second)
	for served.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if served.Load() == 0 {
		t.Fatal("poller did not restart after canceled generation")
	}
}

func TestSitePollerConcurrentStartStop(t *testing.T) {
	poller := newPollerForLifecycleTest(t, "file:///definitely/missing")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			poller.Start(ctx)
		}
		close(done)
	}()
	for i := 0; i < 50; i++ {
		poller.Stop()
		poller.Start(ctx)
	}
	<-done
	poller.Stop()
}

func TestSitePollerRefreshInterval(t *testing.T) {
	const envelope = `{"manifest":"","blob":"","signature":"","version":1%s}`
	for _, tc := range []struct {
		name            string
		fields          []string
		want            time.Duration
		fromLastFetched bool
	}{
		{"default when absent", []string{``}, 5 * time.Minute, false},
		{"in range", []string{`,"refresh_interval":120`}, 2 * time.Hour, true},
		{"kept when absent later", []string{`,"refresh_interval":60`, ``}, time.Hour, false},
		{"kept when null later", []string{`,"refresh_interval":60`, `,"refresh_interval":null`}, time.Hour, false},
		{"kept when not numeric later", []string{`,"refresh_interval":60`, `,"refresh_interval":"90"`}, time.Hour, false},
		{"kept on conversion error", []string{`,"refresh_interval":60`, `,"refresh_interval":-1`}, time.Hour, false},
		{"kept on parse error", []string{`,"refresh_interval":60`, `,"refresh_interval":4294967296`}, time.Hour, false},
		{"zero", []string{`,"refresh_interval":0`}, time.Minute, true},
		{"zero after an hour", []string{`,"refresh_interval":60`, `,"refresh_interval":0`}, time.Minute, true},
		{"below one", []string{`,"refresh_interval":0.5`}, time.Minute, true},
		{"boolean", []string{`,"refresh_interval":true`}, time.Minute, true},
		{"truncated", []string{`,"refresh_interval":2.9`}, 2 * time.Minute, true},
		{"above a day", []string{`,"refresh_interval":1441`}, 24 * time.Hour, true},
		{"largest uint32", []string{`,"refresh_interval":4294967295`}, 24 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fetched int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, envelope, tc.fields[fetched])
				fetched++
			}))
			defer server.Close()
			poller := newPollerForLifecycleTest(t, server.URL)
			started := time.Now().UTC()
			for range tc.fields {
				poller.fetchSite(t.Context(), poller.sites[0])
			}
			finished := time.Now().UTC()
			site := poller.aggregator.SiteSnapshot()[0]
			if tc.fromLastFetched {
				if got := site.NextRefresh.Sub(site.LastFetched); got != tc.want {
					t.Errorf("next refresh after %v, want %v", got, tc.want)
				}
			} else if site.NextRefresh.Before(started.Add(tc.want)) || site.NextRefresh.After(finished.Add(tc.want)) {
				t.Errorf("next refresh %v not anchored to request window [%v, %v]", site.NextRefresh, started.Add(tc.want), finished.Add(tc.want))
			}
			if got := time.Duration(site.RefreshSeconds) * time.Second; got != tc.want {
				t.Errorf("reported interval = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSitePollerRetryAfterFailedFetch(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	badJSONServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer badJSONServer.Close()
	for _, tc := range []struct {
		name  string
		uri   string
		want  time.Duration
		retry bool
	}{
		{"http error retries early", server.URL, 30 * time.Second, true},
		{"file error waits the interval", "file://" + t.TempDir() + "/missing.json", 5 * time.Minute, false},
		{"parse error waits the interval", badJSONServer.URL, 5 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poller := newPollerForLifecycleTest(t, tc.uri)
			started := time.Now().UTC()
			poller.fetchSite(t.Context(), poller.sites[0])
			finished := time.Now().UTC()
			site := poller.aggregator.SiteSnapshot()[0]
			got := site.NextRefresh.Sub(site.LastFetched)
			if tc.retry && got != tc.want {
				t.Errorf("next refresh after %v, want %v", got, tc.want)
			} else if !tc.retry && (site.NextRefresh.Before(started.Add(tc.want)) || site.NextRefresh.After(finished.Add(tc.want))) {
				t.Errorf("next refresh %v not anchored to request window [%v, %v]", site.NextRefresh, started.Add(tc.want), finished.Add(tc.want))
			}
		})
	}
}
