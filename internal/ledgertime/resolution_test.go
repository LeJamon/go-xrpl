package ledgertime

import (
	"testing"

	"github.com/LeJamon/go-xrpl/protocol"
)

func TestNextResolutionAcrossRounds(t *testing.T) {
	type counts struct{ finer, same, coarser int }
	for _, tc := range []struct {
		agree  bool
		rounds uint32
		want   counts
	}{
		{false, 10, counts{0, 7, 3}},
		{false, 100, counts{0, 97, 3}},
		{true, 100, counts{2, 98, 0}},
	} {
		var got counts
		current := DefaultResolution
		for seq := uint32(1); seq <= tc.rounds; seq++ {
			next := NextResolution(current, tc.agree, seq)
			switch {
			case next < current:
				got.finer++
			case next > current:
				got.coarser++
			default:
				got.same++
			}
			current = next
		}
		if got != tc.want {
			t.Errorf("agree=%t rounds=%d: got %+v, want %+v", tc.agree, tc.rounds, got, tc.want)
		}
	}
}

func TestNextResolution(t *testing.T) {
	for _, tc := range []struct {
		parent    uint32
		agree     bool
		seq, want uint32
	}{
		{30, true, 8, 20},
		{30, true, 16, 20},
		{30, true, 7, 30},
		{30, true, 1, 30},
		{20, true, 8, 10},
		{10, true, 8, 10},
		{10, true, 16, 10},
		{30, false, 1, 60},
		{60, false, 2, 90},
		{90, false, 3, 120},
		{120, false, 4, 120},
		{30, true, 0, 30},
		{45, true, 8, 45},
		{45, false, 1, 45},
	} {
		if got := NextResolution(tc.parent, tc.agree, tc.seq); got != tc.want {
			t.Errorf("NextResolution(%d, %t, %d) = %d, want %d", tc.parent, tc.agree, tc.seq, got, tc.want)
		}
	}
}

func TestResolutionBins(t *testing.T) {
	want := [...]uint32{10, 20, 30, 60, 90, 120}
	if got := protocol.CloseTimeResolutions(); got != want {
		t.Fatalf("resolution bins: got %v, want %v", got, want)
	}
	if DefaultResolution != 30 || increaseLedgerTimeResolutionEvery != 8 || decreaseLedgerTimeResolutionEvery != 1 {
		t.Errorf("unexpected resolution defaults: initial %d, increase every %d, decrease every %d", DefaultResolution, increaseLedgerTimeResolutionEvery, decreaseLedgerTimeResolutionEvery)
	}
}
