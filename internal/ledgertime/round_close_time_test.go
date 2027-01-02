package ledgertime

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/protocol"
)

func TestRoundCloseTime(t *testing.T) {
	if got := RoundCloseTime(time.Time{}, 10*time.Second); !got.IsZero() {
		t.Errorf("zero time rounded to %v", got)
	}
	for _, tc := range []struct{ seconds, resolution, want uint32 }{
		{30, 10, 30},
		{34, 10, 30},
		{35, 10, 40},
		{36, 10, 40},
		{15, 30, 30},
		{89, 60, 60},
		{780_000_000, 10, 780_000_000},
		{0, 30, 0},
		{^uint32(0), 10, 0},
		{29, 60, 0},
		{30, 1, 30},
		{31, 60, 60},
		{30, 60, 60},
		{59, 60, 60},
		{60, 60, 60},
		{61, 60, 60},
		{61, 0, 61},
	} {
		got := RoundCloseTime(protocol.FromRippleTime(tc.seconds), time.Duration(tc.resolution)*time.Second)
		if !got.Equal(protocol.FromRippleTime(tc.want)) {
			t.Errorf("close=%d resolution=%d: got %v, want %d", tc.seconds, tc.resolution, got, tc.want)
		}
	}
}

func TestRoundCloseTimeIgnoresSubseconds(t *testing.T) {
	for _, sec := range []uint32{34, 1_000_034} {
		for _, fraction := range []time.Duration{0, 500 * time.Millisecond, 999 * time.Millisecond, time.Second - time.Nanosecond} {
			input := protocol.FromRippleTime(sec).Add(fraction)
			want := protocol.FromRippleTime(sec - 4)
			if got := RoundCloseTime(input, 10*time.Second); !got.Equal(want) {
				t.Errorf("RoundCloseTime(%v, 10s) = %v, want %v", input, got, want)
			}
		}
	}
}

func TestEffectiveCloseTime(t *testing.T) {
	for _, tc := range []struct{ closeTime, prior, want uint32 }{
		{10, 0, 1},
		{16, 0, 30},
		{16, 30, 31},
		{16, 60, 61},
		{31, 0, 30},
		{0, 60, 0},
		{16, ^uint32(0), 30},
		{^uint32(0), 60, 61},
	} {
		got := EffectiveCloseTime(protocol.FromRippleTime(tc.closeTime), 30*time.Second, protocol.FromRippleTime(tc.prior))
		if !got.Equal(protocol.FromRippleTime(tc.want)) {
			t.Errorf("close=%d prior=%d: got %v, want %d", tc.closeTime, tc.prior, got, tc.want)
		}
	}
	if got := EffectiveCloseTime(time.Time{}, 30*time.Second, protocol.FromRippleTime(60)); !got.IsZero() {
		t.Errorf("zero close time advanced to %v", got)
	}
}
