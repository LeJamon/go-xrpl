package adaptor

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFailedConsensusAcquisitionRetriesAfterOneMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRouterFixture(t, withReplaySupport())
		defer f.svc.Stop()
		c := f.router.catchupReplay
		seq, hash := f.svc.GetClosedLedgerIndex()+40, [32]byte{0xD3}
		trackCatchupPeer(f.router, 7, seq, hash)

		c.ensureCatchupAcquisition(seq, hash, 7)
		requireRetryAfterOneMinute(t, f.router, hash, func() {
			c.ensureCatchupAcquisition(seq, hash, 7)
		})
	})
}

func TestFailedHistoryAcquisitionRetriesAfterOneMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, svc, gap, hash := newRouterWithHistoryGap(t)
		defer svc.Stop()
		trackCatchupPeer(r, 7, gap, hash)

		r.catchupReplay.armHistoryBackfill()
		requireRetryAfterOneMinute(t, r, hash, r.catchupReplay.armHistoryBackfill)
	})
}

func TestLedgerRequestRetainsFailureUntilRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRouterFixture(t, withReplaySupport())
		defer f.svc.Stop()
		r, hash := f.router, [32]byte{0xd4}
		trackCatchupPeer(r, 7, 42, hash)
		initial, ok, _ := r.RequestLedger(hash, 0)
		require.True(t, ok)
		il := r.catchupReplay.registry.Find(hash)
		require.NotNil(t, il)
		r.catchupReplay.failInboundAcquisition(il)

		for _, delay := range []time.Duration{0, time.Minute - time.Nanosecond, time.Nanosecond} {
			time.Sleep(delay)
			r.catchupReplay.startLedgerAcquisitionLegacy(42, hash, 7)
			snap, ok, reference := r.RequestLedger(hash, 42)
			require.True(t, ok)
			require.False(t, reference)
			require.Equal(t, initial["hash"], snap["hash"])
			require.Equal(t, true, snap["failed"])
			require.NotContains(t, snap, "peers")
			require.Nil(t, r.catchupReplay.registry.Find(hash))
			require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 1)
		}
		time.Sleep(time.Nanosecond)
		r.catchupReplay.registry.Sweep()
		snap, ok, _ := r.RequestLedger(hash, 42)
		require.True(t, ok)
		require.NotContains(t, snap, "failed")
		require.NotNil(t, r.catchupReplay.registry.Find(hash))
		require.Len(t, f.net.calls("RequestLedgerBaseFromPeer"), 2)
	})
}

func TestLedgerRequestFailureDefersHistoryUntilSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, net, svc, gap, hash := newRouterWithHistoryGap(t)
		defer svc.Stop()
		trackCatchupPeer(r, 7, gap, hash)
		_, ok, _ := r.RequestLedger(hash, 0)
		require.True(t, ok)
		c := r.catchupReplay
		failed := c.registry.Find(hash)
		require.NotNil(t, failed)
		c.failInboundAcquisition(failed)

		time.Sleep(time.Minute + time.Nanosecond)
		c.armHistoryBackfill()
		progress, ok, _ := r.RequestLedger(hash, gap)
		require.True(t, ok)
		require.Equal(t, true, progress["failed"])
		require.Nil(t, c.registry.Find(hash))
		require.Len(t, net.calls("RequestLedgerBaseFromPeer"), 1)

		c.registry.Sweep()
		c.armHistoryBackfill()
		retry := c.registry.Find(hash)
		require.NotNil(t, retry)
		progress, ok, _ = r.RequestLedger(hash, gap)
		require.True(t, ok)
		require.NotContains(t, progress, "failed")
		require.Same(t, retry, c.registry.Find(hash))
		require.Len(t, net.calls("RequestLedgerBaseFromPeer"), 2)
	})
}

func requireRetryAfterOneMinute(t *testing.T, r *Router, hash [32]byte, ask func()) {
	t.Helper()
	registry := r.catchupReplay.registry
	failed := registry.Find(hash)
	require.NotNil(t, failed)
	r.catchupReplay.failInboundAcquisition(failed)

	ask()
	require.Nil(t, registry.Find(hash), "right after the failure")
	time.Sleep(time.Minute - time.Nanosecond)
	ask()
	require.Nil(t, registry.Find(hash), "just under one minute")
	time.Sleep(time.Nanosecond)
	ask()
	require.Nil(t, registry.Find(hash), "at exactly one minute")
	time.Sleep(time.Nanosecond)
	registry.Sweep()
	ask()
	require.NotNil(t, registry.Find(hash), "after the first eligible sweep")
}
