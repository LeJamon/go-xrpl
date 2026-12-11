package adaptor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistoryWindowMinimum(t *testing.T) {
	for _, tc := range []struct{ tip, depth, want uint32 }{
		{1000, 256, 744}, {1001, 256, 745}, {255, 256, 1}, {256, 256, 1},
		{1, 256, 1}, {0, 256, 1}, {1000, 0, 1}, {1000, 1, 999},
		{1000, ^uint32(0), 1}, {^uint32(0), 256, ^uint32(0) - 256},
		{^uint32(0), ^uint32(0), 1},
	} {
		require.Equal(t, tc.want, historyWindowMinimum(tc.tip, tc.depth))
	}
}

func TestHistoryBackfillAllowed(t *testing.T) {
	window := historyPolicy{backfill: true, depth: 3}
	onlineDelete := historyPolicy{backfill: true, depth: 3, onlineDelete: true}
	deep := historyPolicy{backfill: true, depth: 256}
	completeAboveGenesis := func(seq uint32) bool { return seq > 1 }
	for _, tc := range []struct {
		policy                  historyPolicy
		tip, seq, minimumOnline uint32
		want                    bool
	}{
		{policy: window, tip: 6, seq: 2},
		{policy: window, tip: 6, seq: 3, want: true},
		{policy: window, tip: 6, seq: 5, want: true},
		{policy: window, tip: 6, seq: 6},
		{policy: window, tip: 6, seq: 3, minimumOnline: 5},
		{policy: window, tip: 6, seq: 5, minimumOnline: 5, want: true},
		{policy: historyPolicy{backfill: true}, tip: 6, seq: 5, minimumOnline: 5},
		{policy: historyPolicy{backfill: true, depth: 1}, tip: 6, seq: 5, minimumOnline: 5, want: true},
		{policy: deep, tip: 3, seq: 1, want: true},
		{policy: deep, tip: 3, seq: 2, want: true},
		{policy: deep, tip: 3, seq: 3},
		{policy: window, tip: 10, seq: 5, minimumOnline: 4},
		{policy: onlineDelete, tip: 10, seq: 5, minimumOnline: 4, want: true}, // above minimumOnline and a completed ledger
		{policy: onlineDelete, tip: 10, seq: 3, minimumOnline: 4},
		{policy: onlineDelete, tip: 10, seq: 3, minimumOnline: 1, want: true},
		{policy: onlineDelete, tip: 10, seq: 1, minimumOnline: 1}, // no completed ledger beneath
		{policy: onlineDelete, tip: 10, seq: 3},                   // unknown minimumOnline
	} {
		b := &historyBackfill{policy: tc.policy}
		require.Equal(t, tc.want, b.Allowed(tc.tip, tc.seq, tc.minimumOnline, completeAboveGenesis), "%+v", tc)
	}
}
