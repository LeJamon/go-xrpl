package handlers

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// LedgerRequestMethod handles the ledger_request RPC method: it returns a
// locally-available ledger, or triggers acquisition of a missing one from
// peers and reports the in-progress acquisition.
//
// Mirrors rippled's getLedgerByContext (RPCHelpers.cpp:1027) / doLedgerRequest
// (LedgerRequest.cpp:36): exactly one of ledger_hash / ledger_index, the
// validated-ledger bounds on a sequence request, and a generic
// InboundLedgers::acquire when the ledger isn't local. While a fetch is in
// flight it returns the bare acquisition snapshot for the target ledger, or
// lgrNotFound + acquiring when a reference ledger is being fetched first to
// resolve a deep sequence's hash.
type LedgerRequestMethod struct{ adminHandler }

func (m *LedgerRequestMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	setLoadHeavy(ctx)
	probe := map[string]json.RawMessage{}
	if params != nil {
		if err := json.Unmarshal(params, &probe); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters")
		}
	}

	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}

	// rippled getOrAcquireLedger (RPCLedgerHelpers.cpp:396-440): presence is
	// isMember, so an empty or null selector still counts as given.
	rawHash, hasHash := probe["ledger_hash"]
	rawIndex, hasIndex := probe["ledger_index"]
	if hasHash == hasIndex {
		return nil, rpcerrors.RpcErrorInvalidParams("Exactly one of 'ledger_hash' or 'ledger_index' can be specified.")
	}
	var targetHash [32]byte
	var targetSeq uint32

	if hasHash {
		var ok bool
		targetHash, ok = tryParseHex256(rawHash)
		if !ok {
			return nil, rpcerrors.RpcErrorExpectedField("ledger_hash", "hex string")
		}

		l, err := getLedgerByHashContext(ctx.Context, ctx.Services.Ledger(), targetHash)
		if err == nil && l != nil {
			return ledgerRequestSuccess(l, ctx.ApiVersion), nil
		}
		if err != nil && !errors.Is(err, svcerr.ErrLedgerNotFound) {
			return nil, rpcInternalError("ledger_request: hash lookup failed", err)
		}
	} else {
		var idx int64
		if err := json.Unmarshal(rawIndex, &idx); err != nil || isJSONNull(rawIndex) {
			return nil, rpcerrors.RpcErrorExpectedField("ledger_index", "number")
		}

		// A sequence request needs a validated ledger to bound it and to
		// resolve the sequence to a hash (rippled's getValidatedLedger gate).
		ledger := ctx.Services.Ledger()
		if ledger.GetValidatedLedgerAge() > types.MaxValidatedLedgerAge {
			return nil, types.CurrentLedgerUnavailable(ctx.ApiVersion)
		}

		// rippled stores asInt() in a uint32 and checks "too large" first,
		// so a negative index wraps before the bounds checks. Values outside
		// JsonCpp's signed-int range throw and become internal errors.
		if idx < math.MinInt32 || idx > math.MaxInt32 {
			return nil, rpcerrors.RpcErrorHandlerException()
		}
		targetSeq = uint32(int32(idx))
		validatedSeq := ledger.GetValidatedLedgerIndex()
		if validatedSeq == 0 {
			return nil, types.CurrentLedgerUnavailable(ctx.ApiVersion)
		}
		if targetSeq >= validatedSeq {
			return nil, rpcerrors.RpcErrorInvalidParams("Ledger index too large")
		}
		if targetSeq == 0 {
			return nil, rpcerrors.RpcErrorInvalidParams("Ledger index too small")
		}

		l, err := ledger.GetLedgerBySequence(targetSeq)
		if err != nil && !errors.Is(err, svcerr.ErrLedgerNotFound) {
			return nil, rpcInternalError("ledger_request: sequence lookup failed", err)
		}
		if err == nil && l != nil {
			return ledgerRequestSuccess(l, ctx.ApiVersion), nil
		}
	}

	// Start or join acquisition when the ledger is missing locally.
	if ctx.Services.RequestLedger() != nil {
		if acquiring, started, reference := ctx.Services.RequestLedger()(targetHash, targetSeq); started {
			if reference {
				// Acquiring a reference ledger only to learn the target's hash:
				// rippled wraps the snapshot as lgrNotFound + acquiring
				// (RPCHelpers.cpp:1096-1110).
				result := rpcerrors.RpcErrorLgrNotFound("acquiring ledger containing requested index").ErrorObject()
				if acquiring != nil {
					result["acquiring"] = acquiring
				}
				return result, nil
			}
			// Acquiring the target itself: rippled returns the bare acquisition
			// snapshot as the result (RPCHelpers.cpp:1137-1138).
			return acquiring, nil
		}
	}

	return nil, rpcerrors.RpcErrorNotReady("findCreate failed to return an inbound ledger")
}

// ledgerRequestSuccess builds the success response for a locally-available
// ledger: {ledger_index, ledger} per rippled doLedgerRequest.
func ledgerRequestSuccess(l types.LedgerReader, apiVersion int) map[string]any {
	return map[string]any{
		"ledger_index": l.Sequence(),
		"ledger":       buildLedgerSummaryJSON(l, l.IsClosed(), apiVersion),
	}
}
