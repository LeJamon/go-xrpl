// Package servestats shares peer serving measurements with metrics collectors.
package servestats

import "time"

var bucketBounds = [...]float64{1e-6, 1e-5, 1e-4, 1e-3, 1e-2, 1e-1, 1, 10}

// Duration is a bounded cumulative duration distribution. Buckets
// use seconds as their upper bounds. Observations above the final bound are
// represented by Count without an additional bucket.
type Duration struct {
	Count   uint64
	Sum     time.Duration
	Buckets [len(bucketBounds)]uint64
}

// BucketBounds returns the upper bounds, in seconds, for
// Duration.Buckets.
func BucketBounds() [len(bucketBounds)]float64 { return bucketBounds }

func (stats *Duration) Observe(elapsed time.Duration) {
	if elapsed < 0 {
		elapsed = 0
	}
	stats.Count++
	stats.Sum += elapsed
	seconds := elapsed.Seconds()
	for i, bound := range bucketBounds {
		if seconds <= bound {
			stats.Buckets[i]++
		}
	}
}

// Scheduler is a point-in-time view of scheduler occupancy and
// cumulative task outcomes.
type Scheduler struct {
	Queued        int
	Active        int
	RetainedBytes int64
	Dropped       uint64
	Completed     uint64
	Canceled      uint64
	QueueWait     Duration
	Service       Duration
}

type Snapshot struct {
	Ledger Scheduler
	TxSet  Scheduler
}
