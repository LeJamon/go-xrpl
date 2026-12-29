package protocol

import (
	"runtime"
	"slices"
	"time"
)

const closeTimeISOLayout = "2006-01-02T15:04:05Z"
const closeTimeHumanLayout = "2006-Jan-02 15:04:05"

// CloseTimeResolutions returns the permitted ledger close intervals in ascending order.
func CloseTimeResolutions() [6]uint32 {
	return [6]uint32{10, 20, 30, 60, 90, 120}
}

// ValidCloseTimeResolution reports whether a header uses a protocol-defined interval.
func ValidCloseTimeResolution(seconds uint32) bool {
	resolutions := CloseTimeResolutions()
	return slices.Contains(resolutions[:], seconds)
}

// RippleSeconds converts a wall-clock time to seconds since the XRPL epoch.
// Go's zero time encodes as zero.
func RippleSeconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix() - RippleEpochUnix
}

// ToRippleTime converts a wall-clock time to the uint32 XRPL network-time
// representation. Values above its range retain uint32 truncation semantics.
func ToRippleTime(t time.Time) uint32 {
	return uint32(RippleSeconds(t))
}

// FromRippleTime converts XRPL network time to UTC. A value of zero is the
// XRPL epoch, 2000-01-01T00:00:00Z.
func FromRippleTime(seconds uint32) time.Time {
	return time.Unix(RippleEpochUnix+int64(seconds), 0).UTC()
}

// FormatCloseTimeISO formats a ledger close time as UTC with whole-second
// precision.
func FormatCloseTimeISO(t time.Time) string {
	if t.IsZero() {
		t = FromRippleTime(0)
	}
	return t.UTC().Format(closeTimeISOLayout)
}

// FormatCloseTimeHuman renders whole ledger seconds with the fractional width
// of the platform's C++ system clock.
func FormatCloseTimeHuman(t time.Time) string {
	if t.IsZero() {
		t = FromRippleTime(0)
	}
	suffix := ".000000000 UTC" // libstdc++
	switch runtime.GOOS {
	case "darwin", "ios":
		suffix = ".000000 UTC" // Apple libc++
	case "windows":
		suffix = ".0000000 UTC" // MSVC
	}
	return t.UTC().Format(closeTimeHumanLayout) + suffix
}
