package types

import (
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
)

// MaxValidatedLedgerAge is the maximum age of trusted validation accepted by
// RPC operations that require a current ledger.
const MaxValidatedLedgerAge = 120 * time.Second

func CurrentLedgerUnavailable(apiVersion int) *RpcError {
	if apiVersion == ApiVersion1 {
		return rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent", "Current ledger is unavailable.")
	}
	return rpcerrors.RpcErrorNotSynced("")
}
