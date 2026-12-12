package mptutil

import (
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func RequireAuth(view state.ReadOnlyLedgerView, id [24]byte, account [20]byte, strong bool) ter.Result {
	return RequireAuthAt(view, id, account, strong, 0)
}

func validDomain(view state.ReadOnlyLedgerView, domainIDHex string, account [20]byte, parentCloseTime uint32) ter.Result {
	return ValidDomain(view, domainIDHex, account, parentCloseTime)
}

func canTransferAsset(view state.ReadOnlyLedgerView, asset tx.Asset, from, to [20]byte, depth uint8) ter.Result {
	return canTransferAssetWithWaive(view, asset, from, to, false, depth)
}

// DivideRate removes an MPT transfer rate, rounding to nearest, even on a tie.
// The boolean is false when the result cannot be represented as an int64.
func DivideRate(amount int64, rate uint32) (int64, bool) {
	if amount == 0 || rate == RateOne {
		return amount, true
	}
	return scaleRate(amount, uint64(RateOne), uint64(rate))
}
