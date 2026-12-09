package sign

import (
	"math"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// MulFeeDrops and AddFeeDrops do base fee arithmetic on signed 64-bit drops.
// rippled's XRPAmount checked arithmetic throws on overflow under
// fixCleanup3_5_0 and invokeCalculateBaseFee catches that as tefEXCEPTION;
// otherwise it wraps.
// Go gates on the amendment (nil rules count as enabled), while rippled also
// throws when no transaction rules guard is installed.
func MulFeeDrops(a, b uint64, rules *amendment.Rules) (uint64, error) {
	x, y := int64(a), int64(b)
	product := x * y
	if x != 0 && (product/x != y || (x == -1 && y == math.MinInt64)) {
		return checkedFeeOverflow(uint64(product), rules)
	}
	return uint64(product), nil
}

func AddFeeDrops(a, b uint64, rules *amendment.Rules) (uint64, error) {
	x, y := int64(a), int64(b)
	sum := x + y
	if (y > 0 && sum < x) || (y < 0 && sum > x) {
		return checkedFeeOverflow(uint64(sum), rules)
	}
	return uint64(sum), nil
}

func checkedFeeOverflow(wrapped uint64, rules *amendment.Rules) (uint64, error) {
	if rules == nil || rules.Enabled(amendment.FeatureFixCleanup3_5_0) {
		return 0, ter.Errorf(ter.TefEXCEPTION, "base fee overflow")
	}
	return wrapped, nil
}
