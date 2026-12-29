package handlers

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/xrpljson"
	"github.com/LeJamon/go-xrpl/protocol"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
)

// FeatureMethod handles the feature RPC method.
// Returns information about amendments including their status, support, and voting.
// Registered at USER role (rippled Handler.cpp: {"feature", ..., Role::USER}): any
// caller may read amendment status, but the admin-only fields (vetoed, count,
// validations, threshold) and the `vetoed` mutation require admin.
// Reference: rippled Feature1.cpp
type FeatureMethod struct{ baseHandler }

type amendmentVoteController interface {
	Table() *amendment.Table
	SetAmendmentVote(ctx context.Context, id [32]byte, vetoed bool) error
}

func (m *FeatureMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	doc, err := (xrpljson.Reader{StrictSurrogates: true}).Parse(params)
	fields, isObject := doc.Value.(map[string]any)
	if err != nil || (!isObject && doc.Value != nil) {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	rawFeature, hasFeature := fields["feature"]
	feature, isString := rawFeature.(string)
	if hasFeature && !isString {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}

	enabledSet, majorities, err := m.getAmendmentState(ctx)
	if err != nil {
		logRpcError("feature: reading validated amendments failed", err)
		return nil, rpcerrors.RpcErrorHandlerException()
	}
	var tbl *amendment.Table
	if source, ok := ctx.Services.Ledger().(interface{ Table() *amendment.Table }); ok {
		tbl = source.Table()
	}
	isAdmin := ctx.Role.IsAdmin()

	if !hasFeature {
		tbl, enabledSet, lastVote := featureSnapshot(tbl, enabledSet)
		features := make(map[string]any)
		for _, id := range listedFeatureIDs(enabledSet, majorities, tbl) {
			features[featureHex(id)] = buildFeatureInfo(id, enabledSet, tbl, lastVote, isAdmin)
		}
		// The validated ledger may be published before the table catches up.
		for id, ct := range majorities {
			key := featureHex(id)
			if _, ok := features[key]; !ok {
				features[key] = make(map[string]any)
			}
			features[key].(map[string]any)["majority"] = ct
		}
		return map[string]any{
			"features": features,
		}, nil
	}

	id, ok := resolveFeatureID(feature, tbl)
	if !ok {
		return nil, rpcerrors.RpcErrorBadFeature(badFeatureMessage)
	}

	// Admin vote mutation (rippled AmendmentTableImpl::veto / unVeto).
	if raw, present := fields["vetoed"]; present {
		if !isAdmin {
			return nil, rpcerrors.RpcErrorNoPermission("feature")
		}
		vetoed, isBool := raw.(bool)
		if !isBool {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		ctrl, ok := ctx.Services.Ledger().(amendmentVoteController)
		if !ok || tbl == nil {
			return nil, rpcerrors.RpcErrorNotSupported("amendment voting is not available on this server")
		}
		vote := featureVote(id, tbl)
		if vetoed {
			if knownFeature(id) == nil {
				tbl.AddEntry(id, "")
			}
			if vote == featureVoteUp {
				if err := ctrl.SetAmendmentVote(ctx.Context, id, true); err != nil {
					return nil, rpcInternalError("feature: recording amendment vote failed", err)
				}
			}
		} else if !featureListed(id, enabledSet, majorities, tbl) {
			return nil, rpcerrors.RpcErrorBadFeature(badFeatureMessage)
		} else if vote == featureVoteDown {
			if err := ctrl.SetAmendmentVote(ctx.Context, id, false); err != nil {
				return nil, rpcInternalError("feature: recording amendment vote failed", err)
			}
		}
	}

	tbl, enabledSet, lastVote := featureSnapshot(tbl, enabledSet)
	if !featureListed(id, enabledSet, majorities, tbl) {
		return nil, rpcerrors.RpcErrorBadFeature(badFeatureMessage)
	}
	response := map[string]any{
		featureHex(id): buildFeatureInfo(id, enabledSet, tbl, lastVote, isAdmin),
	}
	// rippled doFeature sets `majority` beside the entry, not inside it.
	if ct, ok := majorities[id]; ok {
		response["majority"] = ct
	}
	return response, nil
}

func featureSnapshot(tbl *amendment.Table, fallback map[[32]byte]bool) (*amendment.Table, map[[32]byte]bool, *amendment.LastVote) {
	if tbl == nil {
		return nil, fallback, nil
	}
	view := tbl.Clone()
	enabled := make(map[[32]byte]bool)
	for _, id := range view.EnabledIDs() {
		enabled[id] = true
	}
	return view, enabled, view.LastVote()
}

const badFeatureMessage = "Feature unknown or invalid."

func featureHex(id [32]byte) string {
	return protocol.UpperHex(id[:])
}

// knownFeature returns the registry feature rippled's amendment table seeds
// with a name: a supported amendment. Unsupported registry features are
// unknown to it until a ledger, a majority or a vote names them.
func knownFeature(id [32]byte) *amendment.Feature {
	f := amendment.FeatureByID(id)
	if f == nil || f.Supported != amendment.SupportedYes {
		return nil
	}
	return f
}

// When a live table is available, only its entries are eligible for votes.
func featureListed(id [32]byte, enabledSet map[[32]byte]bool, majorities map[[32]byte]uint32, tbl *amendment.Table) bool {
	if knownFeature(id) != nil {
		return true
	}
	if tbl == nil {
		_, majority := majorities[id]
		return enabledSet[id] || majority
	}
	if tbl.IsEnabled(id) {
		return true
	}
	_, named := tbl.EntryName(id)
	return named || tbl.IsUpVoted(id)
}

// listedFeatureIDs returns every amendment featureListed accepts.
func listedFeatureIDs(enabledSet map[[32]byte]bool, majorities map[[32]byte]uint32, tbl *amendment.Table) [][32]byte {
	seen := make(map[[32]byte]bool)
	var ids [][32]byte
	add := func(id [32]byte) {
		if !seen[id] && featureListed(id, enabledSet, majorities, tbl) {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, f := range amendment.AllFeatures() {
		add(f.ID)
	}
	for id := range enabledSet {
		add(id)
	}
	for id := range majorities {
		add(id)
	}
	if tbl != nil {
		for _, id := range tbl.EntryIDs() {
			add(id)
		}
	}
	return ids
}

func featureName(id [32]byte, tbl *amendment.Table) string {
	if tbl != nil {
		if name, ok := tbl.EntryName(id); ok && name != "" {
			return name
		}
	}
	if f := knownFeature(id); f != nil {
		return f.Name
	}
	return ""
}

func resolveFeatureID(feature string, tbl *amendment.Table) ([32]byte, bool) {
	if tbl != nil {
		if id := tbl.FindEntry(feature); id != ([32]byte{}) {
			return id, true
		}
	} else if f := amendment.FeatureByName(feature); f != nil && f.Supported == amendment.SupportedYes {
		return f.ID, true
	}
	return parseUint256Hex(feature)
}

func (m *FeatureMethod) getAmendmentState(ctx *types.RpcContext) (enabled map[[32]byte]bool, majorities map[[32]byte]uint32, err error) {
	source, ok := ctx.Services.Ledger().(types.LedgerShortcutSource)
	if !ok {
		return nil, nil, nil
	}
	view, _, err := source.GetLedgerViewByShortcut(ctx.Context, "validated")
	if errors.Is(err, svcerr.ErrNoOpenLedger) {
		return nil, nil, nil
	}
	if err != nil || view == nil {
		return nil, nil, err
	}
	data, err := view.Read(keylet.Amendments())
	if err != nil {
		return nil, nil, err
	}
	sle, err := pseudo.ParseAmendmentsSLE(data)
	if err != nil {
		return nil, nil, err
	}
	enabled = make(map[[32]byte]bool, len(sle.Amendments))
	for _, hash := range sle.Amendments {
		enabled[hash] = true
	}
	majorities = make(map[[32]byte]uint32, len(sle.Majorities))
	for _, mj := range sle.Majorities {
		majorities[mj.Amendment] = mj.CloseTime
	}
	return enabled, majorities, nil
}

type featureVoteState int

const (
	featureVoteDown featureVoteState = iota
	featureVoteUp
	featureVoteObsolete
)

// featureVote mirrors rippled's AmendmentState::vote: obsolete amendments keep
// their vote; otherwise an operator veto or upvote wins over the default, which
// is up only for a supported DefaultYes amendment.
func featureVote(id [32]byte, tbl *amendment.Table) featureVoteState {
	f := knownFeature(id)
	if f != nil && f.Vote == amendment.VoteObsolete {
		return featureVoteObsolete
	}
	if tbl != nil {
		if tbl.IsVetoed(id) {
			return featureVoteDown
		}
		if tbl.IsUpVoted(id) {
			return featureVoteUp
		}
	}
	if f != nil && f.Vote == amendment.VoteDefaultYes {
		return featureVoteUp
	}
	return featureVoteDown
}

// buildFeatureInfo constructs the response map for one amendment table entry.
// `enabledSet` gives the on-ledger enabled status; `tbl` (nil ⇒ registry defaults)
// provides operator veto/upvote overrides; when admin and the amendment is not yet
// enabled, `lastVote` supplies the vote tallies. Field emission mirrors rippled
// AmendmentTableImpl::injectJson + doFeature: `name` when the table holds one,
// `enabled`/`supported` always; `vetoed` and `count`/`validations`/`threshold`
// only for an admin viewing a not-yet-enabled amendment.
func buildFeatureInfo(id [32]byte, enabledSet map[[32]byte]bool, tbl *amendment.Table, lastVote *amendment.LastVote, isAdmin bool) map[string]any {
	supported := knownFeature(id) != nil
	enabled := enabledSet[id]

	info := map[string]any{
		"enabled":   enabled,
		"supported": supported,
	}
	if name := featureName(id, tbl); name != "" {
		info["name"] = name
	}

	// `vetoed` is admin-only and only for amendments not yet enabled.
	if !enabled && isAdmin {
		switch featureVote(id, tbl) {
		case featureVoteObsolete:
			info["vetoed"] = "Obsolete"
		case featureVoteDown:
			info["vetoed"] = true
		default:
			info["vetoed"] = false
		}
	}

	// Admin-only vote tallies for amendments not yet enabled.
	if isAdmin && !enabled && lastVote != nil {
		info["count"] = lastVote.Votes[id]
		info["validations"] = lastVote.TrustedValidations
		if lastVote.Threshold > 0 {
			info["threshold"] = lastVote.Threshold
		}
	}

	return info
}
