package inbound

import (
	"context"
	"time"
)

// RunStandalone drives the acquisition timeouts normally owned by the peer router.
func (t *Tracker) RunStandalone(ctx context.Context) {
	ticker := time.NewTicker(acquireTimerInterval)
	defer ticker.Stop()
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.tickStandalone()
		}
	}
}

func (t *Tracker) tickStandalone() {
	now := t.clock.Now()
	for _, l := range t.Active() {
		if l.OnTimer(now) == TimerFailed {
			t.RemoveExpectedWithSnapshot(l, l.Snapshot(), false)
		}
	}
	t.Sweep()
}
