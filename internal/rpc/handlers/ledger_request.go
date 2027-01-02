package handlers

import (
	"context"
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
	var reference bool

	if hasHash {
		var ok bool
		targetHash, ok = tryParseHex256(rawHash)
		if !ok {
			return nil, rpcerrors.RpcErrorExpectedField("ledger_hash", "hex string")
		}
	} else {
		var idx int64
		if err := json.Unmarshal(rawIndex, &idx); err != nil || isJSONNull(rawIndex) {
			return nil, rpcerrors.RpcErrorExpectedField("ledger_index", "number")
		}

		ledger := ctx.Services.Ledger()
		if types.ValidatedLedgerStale(ledger, ledger.GetServerInfo()) {
			return nil, types.CurrentLedgerUnavailable(ctx.ApiVersion)
		}

		// rippled stores asInt() in a uint32 and checks "too large" first,
		// so a negative index wraps before the bounds checks. Values outside
		// JsonCpp's signed-int range throw and become internal errors.
		if idx < math.MinInt32 || idx > math.MaxInt32 {
			return nil, rpcerrors.RpcErrorHandlerException()
		}
		seq := uint32(int32(idx))
		var rpcErr *rpcerrors.RpcError
		targetHash, targetSeq, rpcErr = resolveLedgerRequestIndex(ctx, seq)
		if rpcErr != nil {
			return nil, rpcErr
		}
		reference = targetSeq != seq
	}

	var acquiring map[string]any
	request := ctx.Services.RequestLedger()
	if request != nil {
		l, progress, err := request(ctx.Context, targetHash, targetSeq)
		if err != nil {
			return nil, rpcInternalError("ledger_request: acquisition failed", err)
		}
		if l != nil {
			if !reference {
				return ledgerRequestSuccess(l, ctx.ApiVersion), nil
			}
			progress = buildLedgerSummaryJSON(l, l.IsClosed(), ctx.ApiVersion)
		}
		acquiring = progress
	}

	if !reference && (request == nil || ctx.Services.Ledger().IsStandalone()) {
		l, err := getLedgerByHashContext(ctx.Context, ctx.Services.Ledger(), targetHash)
		if err != nil && !errors.Is(err, svcerr.ErrLedgerNotFound) {
			return nil, rpcInternalError("ledger_request: hash lookup failed", err)
		}
		if err == nil && l != nil && l.Hash() == targetHash {
			return ledgerRequestSuccess(l, ctx.ApiVersion), nil
		}
	}

	if acquiring != nil {
		if reference {
			return nil, rpcerrors.RpcErrorLgrNotFound("acquiring ledger containing requested index").
				WithExtra(map[string]any{"acquiring": acquiring})
		}
		return acquiring, nil
	}

	return nil, rpcerrors.RpcErrorNotReady("findCreate failed to return an inbound ledger")
}

type ledgerAncestry interface {
	HashOfSeqContext(context.Context, uint32) ([32]byte, bool, error)
}

// Resolve the index on one validated chain. A cached ledger at the same
// sequence may belong to a different fork.
func resolveLedgerRequestIndex(ctx *types.RpcContext, seq uint32) ([32]byte, uint32, *rpcerrors.RpcError) {
	var zero [32]byte
	source, ok := ctx.Services.Ledger().(types.LedgerShortcutSource)
	if !ok {
		return zero, 0, types.CurrentLedgerUnavailable(ctx.ApiVersion)
	}
	tip, _, err := source.GetLedgerViewByShortcut(ctx.Context, "validated")
	if errors.Is(err, svcerr.ErrNoOpenLedger) || errors.Is(err, svcerr.ErrLedgerNotFound) {
		return zero, 0, types.CurrentLedgerUnavailable(ctx.ApiVersion)
	}
	if err != nil {
		return zero, 0, rpcInternalError("ledger_request: validated lookup failed", err)
	}
	if tip == nil || tip.LedgerSeq() == 0 {
		return zero, 0, types.CurrentLedgerUnavailable(ctx.ApiVersion)
	}
	if seq >= tip.LedgerSeq() {
		return zero, 0, rpcerrors.RpcErrorInvalidParams("Ledger index too large")
	}
	if seq == 0 {
		return zero, 0, rpcerrors.RpcErrorInvalidParams("Ledger index too small")
	}

	history, ok := tip.(ledgerAncestry)
	if !ok {
		return zero, 0, rpcerrors.RpcErrorHandlerException()
	}
	hash, found, err := history.HashOfSeqContext(ctx.Context, seq)
	if err != nil {
		return zero, 0, rpcInternalError("ledger_request: sequence lookup failed", err)
	}
	if found {
		return hash, seq, nil
	}

	// Older hashes are reached through the next 256-ledger boundary.
	refSeq := (seq + 255) &^ 255
	refHash, found, err := history.HashOfSeqContext(ctx.Context, refSeq)
	if err != nil {
		return zero, 0, rpcInternalError("ledger_request: reference hash lookup failed", err)
	}
	if !found {
		return zero, 0, rpcerrors.RpcErrorHandlerException()
	}
	ref, err := getLedgerByHashContext(ctx.Context, ctx.Services.Ledger(), refHash)
	if err != nil && !errors.Is(err, svcerr.ErrLedgerNotFound) {
		return zero, 0, rpcInternalError("ledger_request: reference lookup failed", err)
	}
	if ref == nil || err != nil || ref.Hash() != refHash {
		return refHash, refSeq, nil
	}
	history, ok = ref.(ledgerAncestry)
	if !ok {
		return zero, 0, rpcerrors.RpcErrorHandlerException()
	}
	hash, found, err = history.HashOfSeqContext(ctx.Context, seq)
	if err != nil {
		return zero, 0, rpcInternalError("ledger_request: ancestor lookup failed", err)
	}
	if !found {
		return zero, 0, rpcerrors.RpcErrorHandlerException()
	}
	return hash, seq, nil
}

func ledgerRequestSuccess(l types.LedgerReader, apiVersion int) map[string]any {
	return map[string]any{
		"ledger_index": l.Sequence(),
		"ledger":       buildLedgerSummaryJSON(l, l.IsClosed(), apiVersion),
	}
}
