package peermanagement

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newBootCacheTestDiscovery(t *testing.T, dir string, clock func() time.Time) *Discovery {
	t.Helper()
	return NewDiscovery(&Config{MaxOutbound: 25, DataDir: dir, Clock: clock}, make(chan Event, 1))
}

func bootCacheValences(d *Discovery) map[string]int {
	valences := make(map[string]int)
	for _, entry := range d.bootCache.Endpoints(0) {
		valences[entry.Address] = entry.Valence
	}
	return valences
}

func TestBootCacheRanksByConsecutiveDialResults(t *testing.T) {
	const address = "55.1.0.1:51235"
	endpoint := Endpoint{Host: "55.1.0.1", Port: 51235}
	mention := func(o *Overlay) { o.ingestRedirectEndpoints([]string{address}, 7) }
	mentionAlias := func(o *Overlay) { o.ingestRedirectEndpoints([]string{"[::ffff:55.1.0.1]:51235"}, 7) }
	connect := func(o *Overlay) { o.discovery.MarkConnected(address, 1) }
	fail := func(o *Overlay) { o.handleEvent(Event{Type: EventPeerFailed, Endpoint: endpoint}) }
	failInbound := func(o *Overlay) { o.handleEvent(Event{Type: EventPeerFailed, Endpoint: endpoint, Inbound: true}) }

	for _, tc := range []struct {
		name  string
		steps []func(*Overlay)
		want  map[string]int
	}{
		{"mention", []func(*Overlay){mention}, map[string]int{address: 0}},
		{"repeated mention", []func(*Overlay){mention, mention, mention}, map[string]int{address: 0}},
		{"mention after success", []func(*Overlay){connect, mention}, map[string]int{address: 1}},
		{"mention after failure", []func(*Overlay){fail, mention}, map[string]int{address: -1}},
		{"first connection", []func(*Overlay){connect}, map[string]int{address: 1}},
		{"consecutive connections", []func(*Overlay){connect, connect, connect}, map[string]int{address: 3}},
		{"first failure", []func(*Overlay){fail}, map[string]int{address: -1}},
		{"consecutive failures", []func(*Overlay){mention, fail, fail}, map[string]int{address: -2}},
		{"failure after successes", []func(*Overlay){connect, connect, connect, fail}, map[string]int{address: -1}},
		{"success after failures", []func(*Overlay){fail, fail, connect}, map[string]int{address: 1}},
		{"failure of a mapped address", []func(*Overlay){mentionAlias, fail}, map[string]int{address: -1}},
		{"failed inbound handshake", []func(*Overlay){failInbound}, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &Overlay{discovery: newBootCacheTestDiscovery(t, t.TempDir(), time.Now)}
			for _, step := range tc.steps {
				step(o)
			}
			assert.Equal(t, tc.want, bootCacheValences(o.discovery))
		})
	}
}

func TestBootCacheKeepsRanksAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	first := newBootCacheTestDiscovery(t, dir, time.Now)
	require.NoError(t, first.Start(t.Context()))
	first.AddRedirectCandidate("55.1.0.1:51235", 7)
	first.MarkConnected("55.1.0.2:51235", 1)
	first.bootCache.MarkFailed("55.1.0.3:51235")
	first.Stop()

	second := newBootCacheTestDiscovery(t, dir, time.Now)
	require.NoError(t, second.Start(t.Context()))
	t.Cleanup(second.Stop)
	assert.Equal(t, map[string]int{
		"55.1.0.1:51235": 0,
		"55.1.0.2:51235": 1,
		"55.1.0.3:51235": -1,
	}, bootCacheValences(second))
}
