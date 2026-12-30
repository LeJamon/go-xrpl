package types

import (
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/protocol"
)

// MaxValidatedLedgerAge is the maximum age of trusted validation accepted by
// RPC operations that require a current ledger.
const MaxValidatedLedgerAge = 120 * time.Second

// LedgerLagsValidated applies the ten-ledger allowance in uint32 arithmetic.
// The sum wraps at the last ten ledger indexes.
func LedgerLagsValidated(index, validated uint32) bool {
	return index+10 < validated
}

type ValidatedLedgerAgeSource interface {
	GetValidatedLedgerAge() time.Duration
}

func ValidatedLedgerStale(svc LedgerReadService, info LedgerServerInfo) bool {
	if source, ok := svc.(ValidatedLedgerAgeSource); ok {
		return source.GetValidatedLedgerAge() > MaxValidatedLedgerAge
	}
	if !info.HaveValidated || info.ValidatedLedgerCloseTime == 0 {
		return true
	}
	nowRipple := time.Now().Unix() - protocol.RippleEpochUnix
	age := nowRipple - info.ValidatedLedgerCloseTime
	return age > int64(MaxValidatedLedgerAge/time.Second)
}

func CurrentLedgerUnavailable(apiVersion int) *RpcError {
	if apiVersion == ApiVersion1 {
		return rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent", "Current ledger is unavailable.")
	}
	return rpcerrors.RpcErrorNotSynced("")
}
