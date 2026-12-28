package node

import (
	"context"
	"time"
)

const loadManagerTickInterval = time.Second

// startLoadManager starts the one-second fee-update loop used by a running
// node. The service owns the load signal and fee tracker; this loop only keeps
// its cadence independent from ledger closes.
func (r *nodeRuntime) startLoadManager() {
	if r == nil || r.ledger == nil {
		return
	}
	r.stopLoadManager = startTicker(loadManagerTickInterval, r.ledger.TickLoadFee)
}

func startTicker(interval time.Duration, tick func()) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tick()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
