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
	require.NotNil(t, registry.Find(hash), "after one minute")
}
