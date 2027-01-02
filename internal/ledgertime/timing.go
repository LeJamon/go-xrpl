// Package ledgertime implements the ledger close-time rules shared by
// consensus, ledger construction and replay.
package ledgertime

import (
	"slices"
	"time"

	"github.com/LeJamon/go-xrpl/protocol"
)

// DefaultResolution is the initial close-time resolution in seconds.
const DefaultResolution uint32 = 30

const (
	increaseLedgerTimeResolutionEvery uint32 = 8
	decreaseLedgerTimeResolutionEvery uint32 = 1
)

// NextResolution returns the next ledger's close-time resolution in seconds.
// Disagreement widens the interval. Agreement narrows it every eighth ledger.
func NextResolution(parentResolution uint32, previousAgree bool, newLedgerSeq uint32) uint32 {
	resolutions := protocol.CloseTimeResolutions()
	idx := slices.Index(resolutions[:], parentResolution)
	if newLedgerSeq == 0 || idx < 0 {
		return parentResolution
	}
	if !previousAgree && newLedgerSeq%decreaseLedgerTimeResolutionEvery == 0 {
		idx++
	} else if previousAgree && newLedgerSeq%increaseLedgerTimeResolutionEvery == 0 {
		idx--
	}
	if idx < 0 || idx >= len(resolutions) {
		return parentResolution
	}
	return resolutions[idx]
}

// RoundCloseTime rounds whole seconds since the XRPL epoch to the nearest
// interval, rounding up at the midpoint.
func RoundCloseTime(closeTime time.Time, resolution time.Duration) time.Time {
	if closeTime.IsZero() {
		return closeTime
	}
	resSec := uint32(resolution / time.Second)
	if resolution <= 0 || resSec == 0 {
		return closeTime
	}
	xrplSec := protocol.ToRippleTime(closeTime) + resSec/2
	return protocol.FromRippleTime(xrplSec - xrplSec%resSec)
}

// EffectiveCloseTime rounds to resolution, then floors at priorCloseTime + 1s.
func EffectiveCloseTime(closeTime time.Time, resolution time.Duration, priorCloseTime time.Time) time.Time {
	if protocol.ToRippleTime(closeTime) == 0 {
		return closeTime
	}
	rounded := RoundCloseTime(closeTime, resolution)
	minTime := protocol.FromRippleTime(protocol.ToRippleTime(priorCloseTime) + 1)
	if rounded.Before(minTime) {
		return minTime
	}
	return rounded
}
