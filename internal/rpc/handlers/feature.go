package handlers

import (
	"context"
	"encoding/json"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// FeatureMethod handles the feature RPC method.
// Returns information about amendments including their status, support, and voting.
// Registered at USER role (rippled Handler.cpp: {"feature", ..., Role::USER}): any
// caller may read amendment status, but the admin-only fields (vetoed, count,
// validations, threshold) and the `vetoed` mutation require admin.
// Reference: rippled Feature1.cpp
type FeatureMethod struct{ baseHandler }

// amendmentVoteController is the optional capability the live ledger-service
// adapter implements to expose the amendment table and accept vote mutations.
// Test mocks don't implement it, so handlers degrade gracefully.
type amendmentVoteController interface {
	Table() *amendment.Table
	SetAmendmentVote(ctx context.Context, id [32]byte, vetoed bool) error
}

func (m *FeatureMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	var fields map[string]json.RawMessage
	if rpcErr := decodeRequestObject(params, &fields); rpcErr != nil {
		return nil, rpcErr
	}
	rawFeature, hasFeature := fields["feature"]
	name, isString := strictJsonCppString(rawFeature)
	if hasFeature && !isString {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}

	enabledSet, majorities := m.getAmendmentState(ctx.Services)
	ctrl := amendmentController(ctx.Services)
	var tbl *amendment.Table
	if ctrl != nil {
		tbl = ctrl.Table()
	}
	var lastVote *amendment.LastVote
	if tbl != nil {
		lastVote = tbl.LastVote()
	}

	isAdmin := ctx.Role.IsAdmin()
	if !hasFeature {
		allFeatures := tbl.Features()
		features := make(map[string]any, len(allFeatures))
		for _, f := range allFeatures {
			features[protocol.Hash256Hex(f.ID)] = buildFeatureInfo(f, enabledSet, tbl, lastVote, isAdmin)
		}
		for id, closeTime := range majorities {
			hexID := protocol.Hash256Hex(id)
			entry, _ := features[hexID].(map[string]any)
			if entry == nil {
				entry = make(map[string]any)
				features[hexID] = entry
			}
			entry["majority"] = closeTime
		}
		return map[string]any{"features": features}, nil
	}

	var id [32]byte
	if f := tbl.FeatureByName(name); f != nil {
		id = f.ID
	}
	if id == ([32]byte{}) {
		var ok bool
		if id, ok = parseUint256Hex(name); !ok {
			return nil, rpcerrors.RpcErrorBadFeature("Feature unknown or invalid.")
		}
	}
	if veto, ok := fields["vetoed"]; ok {
		if !isAdmin {
			return nil, rpcerrors.RpcErrorNoPermission("feature")
		}
		if ctrl == nil || tbl == nil {
			return nil, rpcerrors.RpcErrorNotSupported("amendment voting is not available on this server")
		}
		if err := ctrl.SetAmendmentVote(ctx.Context, id, jsonCppBoolRaw(veto)); err != nil {
			return nil, rpcInternalError("feature: recording amendment vote failed", err)
		}
	}

	f := tbl.FeatureByID(id)
	if f == nil {
		return nil, rpcerrors.RpcErrorBadFeature("Feature unknown or invalid.")
	}
	reply := map[string]any{protocol.Hash256Hex(id): buildFeatureInfo(f, enabledSet, tbl, lastVote, isAdmin)}
	if closeTime, ok := majorities[id]; ok {
		reply["majority"] = closeTime
	}
	return reply, nil
}

// amendmentController returns the live amendment-vote controller if the wired
// ledger service exposes one, else nil (e.g. test mocks).
func amendmentController(services *types.ServiceGraph) amendmentVoteController {
	if services == nil || services.Ledger() == nil {
		return nil
	}
	if c, ok := services.Ledger().(amendmentVoteController); ok {
		return c
	}
	return nil
}

// getAmendmentState reads the Amendments entry from the validated ledger.
func (m *FeatureMethod) getAmendmentState(services *types.ServiceGraph) (enabled map[[32]byte]bool, majorities map[[32]byte]uint32) {
	if services == nil || services.Ledger() == nil {
		return nil, nil
	}
	ledger := services.Ledger()
	seq := ledger.GetValidatedLedgerIndex()
	if seq == 0 {
		return nil, nil
	}
	var view types.LedgerStateReader
	var err error
	if history, ok := ledger.(types.LedgerViewSource); ok {
		view, _, err = history.GetLedgerViewBySeq(seq)
	} else if seq == ledger.GetClosedLedgerIndex() {
		view, err = services.ClosedLedgerState()
	}
	if err != nil || view == nil {
		return nil, nil
	}

	data, err := view.Read(keylet.Amendments())
	if err != nil {
		return nil, nil
	}

	sle, err := pseudo.ParseAmendmentsSLE(data)
	if err != nil || sle == nil {
		return nil, nil
	}

	enabled = make(map[[32]byte]bool, len(sle.Amendments))
	for _, hash := range sle.Amendments {
		enabled[hash] = true
	}
	majorities = make(map[[32]byte]uint32, len(sle.Majorities))
	for _, mj := range sle.Majorities {
		majorities[mj.Amendment] = mj.CloseTime
	}
	return enabled, majorities
}

func buildFeatureInfo(f *amendment.Feature, enabledSet map[[32]byte]bool, tbl *amendment.Table, lastVote *amendment.LastVote, isAdmin bool) map[string]any {
	supported := f.Supported == amendment.SupportedYes
	enabled := enabledSet[f.ID]
	if tbl != nil {
		enabled = tbl.IsEnabled(f.ID)
	}

	info := map[string]any{
		"enabled":   enabled,
		"supported": supported,
	}
	if f.Name != "" {
		info["name"] = f.Name
	}

	// `vetoed` is admin-only and only for amendments not yet enabled.
	if !enabled && isAdmin {
		info["vetoed"] = featureVetoed(f, tbl)
	}

	// Admin-only vote tallies for amendments not yet enabled.
	if isAdmin && !enabled && lastVote != nil {
		info["count"] = lastVote.Votes[f.ID]
		info["validations"] = lastVote.TrustedValidations
		if lastVote.Threshold > 0 {
			info["threshold"] = lastVote.Threshold
		}
	}

	return info
}

// featureVetoed reports an amendment's veto status: "Obsolete", or a bool. The
// operator table (when present) takes precedence over the registry default.
func featureVetoed(f *amendment.Feature, tbl *amendment.Table) any {
	if f.Vote == amendment.VoteObsolete {
		return "Obsolete"
	}
	if tbl != nil {
		if tbl.IsVetoed(f.ID) {
			return true
		}
		if tbl.IsUpVoted(f.ID) {
			return false
		}
	}
	return f.Vote == amendment.VoteDefaultNo
}
