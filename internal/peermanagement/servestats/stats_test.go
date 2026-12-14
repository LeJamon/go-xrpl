package servestats

import (
	"testing"
	"time"
)

func TestDurationBoundaries(t *testing.T) {
	var d Duration
	for _, elapsed := range []time.Duration{-1, time.Microsecond, 10*time.Microsecond + 1, 11 * time.Second} {
		d.Observe(elapsed)
	}
	want := Duration{
		Count:   4,
		Sum:     11*time.Second + 11*time.Microsecond + 1,
		Buckets: [8]uint64{2, 2, 3, 3, 3, 3, 3, 3},
	}
	if d != want {
		t.Fatalf("got %+v, want %+v", d, want)
	}
}
