package peermanagement

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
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

func TestBootCacheRecordsDialRefusedAfterHandshake(t *testing.T) {
	requirePeerTLSSupported(t)
	remote := startBootstrapTestOverlay(t)
	o := newLifecycleTestOverlay(t)
	o.ctx = t.Context()
	o.peerKeys[string(remote.identity.PublicKey())] = 99
	require.ErrorIs(t, o.Connect(remote.ListenAddr()), ErrAlreadyConnected)
	assert.Equal(t, map[string]int{remote.ListenAddr(): -1}, bootCacheValences(o.discovery))
}

func TestBootCacheRecordsClosedListeningPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	o, peer := newEndpointsTestOverlay(t, 1)
	o.discovery = newBootCacheTestDiscovery(t, t.TempDir(), time.Now)
	o.ctx = t.Context()
	o.cfg.ConnectTimeout = progressTimeout
	peer.inbound = true
	peer.conn = fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345}}
	announceEndpoints(t, o, peer, message.Endpointv2{Endpoint: address, Hops: 0})
	o.peerStartWG.Wait()
	assert.Equal(t, map[string]int{address: -1}, bootCacheValences(o.discovery))
}

func TestAnnouncedEndpointsReachBootCache(t *testing.T) {
	const near, far, connected, private = "65.0.0.6:51235", "65.0.0.7:51235", "65.0.0.8:51235", "10.0.0.9:51235"
	now := time.Unix(10_000, 0)
	o := newHandoutOverlay(t, &now, WithDataDir(t.TempDir()), WithVerifyEndpoints(false))
	o.discovery.MarkConnected(connected, 2)
	from := addHandoutPeer(t, o, 1, "203.0.113.2")
	announceEndpoints(t, o, from,
		message.Endpointv2{Endpoint: near, Hops: 1},
		message.Endpointv2{Endpoint: far, Hops: maxGossipHops},
		message.Endpointv2{Endpoint: connected, Hops: 1},
		message.Endpointv2{Endpoint: private, Hops: 1},
	)
	assert.Equal(t, map[string]int{near: 0, far: 0, connected: 1}, bootCacheValences(o.discovery))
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

func bootCacheTestAddress(i int) string {
	return fmt.Sprintf("55.1.%d.%d:51235", i/250, i%250+1)
}

func TestBootCacheDropsWorstTenthAboveItsSize(t *testing.T) {
	d := newBootCacheTestDiscovery(t, t.TempDir(), time.Now)
	const proven, failed = "55.9.0.1:51235", "55.9.0.2:51235"
	d.MarkConnected(proven, 1)
	d.bootCache.MarkFailed(failed)
	for i := range MaxCachedEndpoints - 2 {
		d.AddRedirectCandidate(bootCacheTestAddress(i), 7)
	}
	require.Len(t, bootCacheValences(d), MaxCachedEndpoints)

	d.AddRedirectCandidate(bootCacheTestAddress(MaxCachedEndpoints), 7)
	valences := bootCacheValences(d)
	assert.Len(t, valences, MaxCachedEndpoints+1-(MaxCachedEndpoints+1)/10)
	assert.Contains(t, valences, proven)
	assert.NotContains(t, valences, failed)

	for i := range 5 * MaxCachedEndpoints {
		d.AddRedirectCandidate(bootCacheTestAddress(i), 7)
		d.bootCache.MarkFailed(bootCacheTestAddress(10_000 + i))
	}
	valences = bootCacheValences(d)
	assert.LessOrEqual(t, len(valences), MaxCachedEndpoints)
	assert.Contains(t, valences, proven)
}

func TestBootCacheLoadKeepsOldEntriesWithinItsSize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stored, want int
	}{
		{"within size", 10, 10},
		{"over size", MaxCachedEndpoints + 200, MaxCachedEndpoints + 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			entries := make([]CachedEndpoint, tc.stored)
			for i := range entries {
				entries[i] = CachedEndpoint{
					Address:  bootCacheTestAddress(i),
					Port:     51235,
					LastSeen: time.Now().Add(-30 * 24 * time.Hour),
					Valence:  -i,
				}
			}
			data, err := json.Marshal(entries)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, DefaultBootCacheFile), data, 0o600))

			d := newBootCacheTestDiscovery(t, dir, time.Now)
			require.NoError(t, d.Start(t.Context()))
			t.Cleanup(d.Stop)
			valences := bootCacheValences(d)
			assert.Len(t, valences, tc.want)
			assert.Contains(t, valences, bootCacheTestAddress(tc.want-1))
			assert.NotContains(t, valences, bootCacheTestAddress(tc.want))
		})
	}
}

func TestDiscoverySavesChangedBootCacheAtMostOnceAMinute(t *testing.T) {
	const first, second = "55.1.0.1:51235", "55.1.0.2:51235"
	for _, failures := range []int32{0, 1} {
		t.Run(fmt.Sprintf("failed writes=%d", failures), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				d := newBootCacheTestDiscovery(t, dir, time.Now)
				var writes atomic.Int32
				d.bootCache.writeFile = func(path string, data []byte, mode os.FileMode) (bool, error) {
					if writes.Add(1) <= failures {
						return false, errors.New("disk full")
					}
					return writeAtomicFile(path, data, mode)
				}
				stored := func() map[string]int {
					reloaded := newBootCacheTestDiscovery(t, dir, time.Now)
					require.NoError(t, reloaded.bootCache.Load())
					return bootCacheValences(reloaded)
				}
				advance := func(d time.Duration) {
					time.Sleep(d)
					synctest.Wait()
				}
				require.NoError(t, d.Start(t.Context()))
				defer d.Stop()

				advance(time.Minute)
				assert.Zero(t, writes.Load(), "saved without a change")

				d.MarkConnected(first, 1)
				for range failures {
					advance(time.Second)
					assert.Empty(t, stored())
					advance(time.Minute)
				}
				assert.Equal(t, failures, writes.Load())
				advance(time.Second)
				assert.Equal(t, map[string]int{first: 1}, stored())

				d.AddRedirectCandidate(second, 7)
				advance(time.Minute)
				assert.NotContains(t, stored(), second)
				advance(time.Second)
				assert.Contains(t, stored(), second)

				d.AddRedirectCandidate(second, 7)
				advance(2 * time.Minute)
				assert.Equal(t, failures+2, writes.Load())
			})
		})
	}
}

func TestBootCacheAcceptsChangesDuringSave(t *testing.T) {
	dir := t.TempDir()
	d := newBootCacheTestDiscovery(t, dir, time.Now)
	const first, second = "55.1.0.1:51235", "55.1.0.2:51235"
	d.MarkConnected(first, 1)

	writing, release := make(chan struct{}), make(chan struct{})
	d.bootCache.writeFile = func(path string, data []byte, mode os.FileMode) (bool, error) {
		close(writing)
		<-release
		return writeAtomicFile(path, data, mode)
	}
	saved := make(chan error, 1)
	go func() { saved <- d.bootCache.Save() }()
	<-writing

	changed := make(chan struct{})
	go func() {
		d.MarkConnected(second, 2)
		close(changed)
	}()
	select {
	case <-changed:
	case <-time.After(progressTimeout):
		t.Error("a change waited for the file write")
	}
	close(release)
	require.NoError(t, <-saved)
	<-changed

	d.bootCache.writeFile = nil
	d.Stop()
	reloaded := newBootCacheTestDiscovery(t, dir, time.Now)
	require.NoError(t, reloaded.bootCache.Load())
	assert.Equal(t, map[string]int{first: 1, second: 1}, bootCacheValences(reloaded))
}
