package types

import (
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
)

const MaxValidatedLedgerAge = 120 * time.Second

func CurrentLedgerUnavailable(apiVersion int) *RpcError {
	if apiVersion == ApiVersion1 {
		return rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent", "Current ledger is unavailable.")
	}
	return rpcerrors.RpcErrorNotSynced("")
}
