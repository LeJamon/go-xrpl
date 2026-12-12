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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.stopLoadManager = func() {
		cancel()
		<-done
		r.stopLoadManager = nil
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(loadManagerTickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.ledger.TickLoadFee()
			}
		}
	}()
}
