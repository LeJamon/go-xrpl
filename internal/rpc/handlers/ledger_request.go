package handlers

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// LedgerRequestMethod returns a local ledger or starts acquisition by hash or sequence.
type LedgerRequestMethod struct{ adminHandler }

func (m *LedgerRequestMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	setLoadHeavy(ctx)
	var probe map[string]json.RawMessage
	if rpcErr := parseParams(params, &probe); rpcErr != nil {
		return nil, rpcErr
	}

	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}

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

	if request := ctx.Services.RequestLedger(); request != nil {
		if acquiring, started, reference := request(targetHash, targetSeq); started {
			// A reference ledger is needed to resolve the requested sequence to a hash.
			if reference {
				return nil, rpcerrors.RpcErrorLgrNotFound("acquiring ledger containing requested index").
					WithExtra(map[string]any{"acquiring": acquiring})
			}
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
