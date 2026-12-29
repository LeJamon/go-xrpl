package handlers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestFeatureParameterCase(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		controller := &voteRecordingController{table: amendment.NewTable()}
		ctx := &types.RpcContext{
			Context: t.Context(), Role: types.RoleGuest, ApiVersion: version,
			Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: controller}),
		}
		method := &FeatureMethod{}
		query := func(params string) map[string]any {
			t.Helper()
			result, err := method.Handle(ctx, json.RawMessage(params))
			require.Nil(t, err, params)
			return result.(map[string]any)
		}
		all := query(`{}`)
		require.Equal(t, all, query(`null`))
		for _, raw := range []string{`1`, `1.1`, `true`, `null`, `{}`, `[]`} {
			_, err := method.Handle(ctx, json.RawMessage(`{"feature":`+raw+`,"Feature":"DID"}`))
			require.NotNil(t, err)
			require.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
		}
		did := featureHex(amendment.FeatureDID)
		entries := all["features"].(map[string]any)
		require.Contains(t, entries, did)
		require.Contains(t, entries, featureHex(amendment.FeatureAMM))
		for _, params := range []string{`{"Feature":"DID"}`, `{"FEATURE":"did"}`, `{"Feature":1}`} {
			require.Equal(t, all, query(params), params)
		}
		single := map[string]any{did: entries[did]}
		for _, params := range []string{
			`{"feature":"DID"}`,
			`{"f\u0065ature":"DID"}`,
			`{"feature\u0000suffix":"DID\u0000suffix"}`,
			`{"feature":"DID","Feature":"AMM"}`,
			`{"Feature":false,"feature":"DID"}`,
			`{"feature":"DID","Vetoed":true}`,
		} {
			require.Equal(t, single, query(params), params)
		}
		_, err := method.Handle(ctx, json.RawMessage(`{"feature":"did","FEATURE":"DID"}`))
		require.NotNil(t, err)
		require.Equal(t, rpcerrors.RpcBAD_FEATURE, err.Code)
		_, err = method.Handle(ctx, json.RawMessage(`{"feature":"0","Feature":"DID","vetoed":true}`))
		require.NotNil(t, err)
		require.Equal(t, rpcerrors.RpcNO_PERMISSION, err.Code)
		ctx.Role = types.RoleAdmin
		query(`{"Feature":"DID","vetoed":false}`)
		query(`{"feature":"DID","Vetoed":false}`)
		require.Zero(t, controller.persisted)
		for i, params := range []string{
			`{"feature":"DID","vetoed":false,"Vetoed":true}`,
			`{"feature":"DID","Vetoed":false,"vetoed":true}`,
			`{"feature":"DID","Feature":"AMM","v\u0065toed":false,"VETOED":true}`,
			`{"FEATURE":"AMM","feature":"DID","VETOED":false,"vetoed\u0000suffix":true}`,
		} {
			info := query(params)[did].(map[string]any)
			require.Equal(t, i%2 == 1, info["vetoed"])
			require.Equal(t, i+1, controller.persisted)
			require.False(t, controller.table.IsUpVoted(amendment.FeatureAMM))
			require.False(t, controller.table.IsVetoed(amendment.FeatureAMM))
		}
	}
}

func TestFeatureSelectorBeforeHex(t *testing.T) {
	ctrl := &voteRecordingController{table: amendment.NewTable()}
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ctrl}),
	}
	id := amendment.FeatureDID
	ctrl.table.AddEntry(id, "0")
	result, rpcErr := (&FeatureMethod{}).Handle(ctx, json.RawMessage(`{"feature":"0","Feature":"AMM","vetoed":false}`))
	require.Nil(t, rpcErr)
	info := result.(map[string]any)[featureHex(id)].(map[string]any)
	require.Equal(t, "0", info["name"])
	require.True(t, ctrl.table.IsUpVoted(id))
	require.Equal(t, 1, ctrl.persisted)
	_, ok := ctrl.table.EntryName([32]byte{})
	require.False(t, ok)

	_, rpcErr = (&FeatureMethod{}).Handle(ctx, json.RawMessage(`{"feature":"DID","Feature":"0","vetoed":true}`))
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
	require.Equal(t, 1, ctrl.persisted)
}

type featureLedgerView struct {
	types.LedgerStateView
	data []byte
}

func (v *featureLedgerView) Read(k keylet.Keylet) ([]byte, error) {
	if k == keylet.Amendments() {
		return v.data, nil
	}
	return nil, nil
}

func TestFeatureVoteRequiresLiveEntry(t *testing.T) {
	id := [32]byte{0xAB}
	enabled := [32]byte{0xAC}
	const since = uint32(700_000_000)
	data, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{
		Amendments: [][32]byte{enabled},
		Majorities: []pseudo.MajorityEntry{{Amendment: id, CloseTime: since}},
	})
	require.NoError(t, err)
	ctrl := &voteRecordingController{table: amendment.NewTable(), closed: &featureLedgerView{data: data}}
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ctrl}),
	}
	method := &FeatureMethod{}
	result, rpcErr := method.Handle(ctx, json.RawMessage(`{}`))
	require.Nil(t, rpcErr)
	entries := result.(map[string]any)["features"]
	require.NotContains(t, entries, featureHex(id))
	require.NotContains(t, entries, featureHex(enabled))
	_, rpcErr = method.Handle(ctx, json.RawMessage(`{"feature":"`+featureHex(id)+`","Feature":"did","vetoed":false}`))
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
	require.Zero(t, ctrl.persisted)
	require.False(t, ctrl.table.IsUpVoted(id))

	ctrl.validated = &featureLedgerView{data: []byte{0xff}}
	_, rpcErr = method.Handle(ctx, json.RawMessage(`{"feature":"DID","vetoed":false}`))
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	require.True(t, rpcErr.IsHandlerException())
	require.Zero(t, ctrl.persisted)
	ctrl.validated, ctrl.closed = ctrl.closed, &featureLedgerView{}
	result, rpcErr = method.Handle(ctx, json.RawMessage(`{}`))
	require.Nil(t, rpcErr)
	features := result.(map[string]any)["features"].(map[string]any)
	require.Equal(t, map[string]any{"majority": since}, features[featureHex(id)])
	require.NotContains(t, features, featureHex(enabled))

	const emptySelector = `{"feature":"","Feature":"DID","vetoed":false}`
	for _, params := range []string{
		emptySelector,
		`{"Feature":"DID","feature":"` + featureHex(id) + `","vetoed":false}`,
		`{"Feature":"DID","feature":"` + featureHex(enabled) + `","vetoed":false}`,
	} {
		result, rpcErr := method.Handle(ctx, json.RawMessage(params))
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
		require.Zero(t, ctrl.persisted)
		require.Empty(t, ctrl.table.EntryIDs())
	}

	ctrl.table.DoValidatedLedger(257, nil, map[[32]byte]uint32{id: since})
	result, rpcErr = method.Handle(ctx, json.RawMessage(emptySelector))
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{
		featureHex(id): map[string]any{"enabled": false, "supported": false, "vetoed": false},
		"majority":     since,
	}, result)
	require.True(t, ctrl.table.IsUpVoted(id))
	require.Equal(t, 1, ctrl.persisted)
	ctrl.table.Enable(enabled)
	result, rpcErr = method.Handle(ctx, json.RawMessage(`{"feature":"`+featureHex(enabled)+`"}`))
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{
		featureHex(enabled): map[string]any{"enabled": true, "supported": false},
	}, result)
	ctrl.validated = &featureLedgerView{}
	ctrl.table.DoValidatedLedger(513, nil, nil)
	result, rpcErr = method.Handle(ctx, json.RawMessage(`{}`))
	require.Nil(t, rpcErr)
	features = result.(map[string]any)["features"].(map[string]any)
	require.Equal(t, map[string]any{"enabled": true, "supported": false}, features[featureHex(enabled)])
	require.NotContains(t, features[featureHex(id)], "majority")
	_, retained := ctrl.table.EntryName(id)
	require.True(t, retained)
}

func TestBuildFeatureInfo_TableVetoOverride(t *testing.T) {
	f := amendment.FeatureByName("DID") // supported, DefaultNo
	if f == nil {
		t.Fatal("DID feature must exist")
	}
	tbl := amendment.NewTable()

	// vetoed is admin-only and only for not-yet-enabled amendments
	// (rippled injectJson: `if (!fs.enabled && isAdmin)`).
	// Admin, not enabled, no table override: DefaultNo + supported → vetoed true.
	info := buildFeatureInfo(f.ID, map[[32]byte]bool{}, nil, nil, true)
	if info["vetoed"] != true {
		t.Fatalf("default vetoed = %v, want true", info["vetoed"])
	}

	// Operator upvote → vetoed false.
	tbl.UpVote(f.ID)
	info = buildFeatureInfo(f.ID, map[[32]byte]bool{}, tbl, nil, true)
	if info["vetoed"] != false {
		t.Fatalf("upvoted vetoed = %v, want false", info["vetoed"])
	}

	// Operator veto → vetoed true.
	tbl.Veto(f.ID)
	info = buildFeatureInfo(f.ID, map[[32]byte]bool{}, tbl, nil, true)
	if info["vetoed"] != true {
		t.Fatalf("vetoed = %v, want true", info["vetoed"])
	}

	// Non-admin must never see vetoed.
	info = buildFeatureInfo(f.ID, map[[32]byte]bool{}, tbl, nil, false)
	if _, ok := info["vetoed"]; ok {
		t.Fatal("non-admin must not see vetoed")
	}

	// Admin but already enabled must not see vetoed.
	info = buildFeatureInfo(f.ID, map[[32]byte]bool{f.ID: true}, tbl, nil, true)
	if _, ok := info["vetoed"]; ok {
		t.Fatal("enabled amendment must not report vetoed")
	}
}

func TestBuildFeatureInfo_AdminCounts(t *testing.T) {
	f := amendment.FeatureByName("DID")
	tbl := amendment.NewTable()
	tbl.SetLastVote(&amendment.LastVote{
		TrustedValidations: 10,
		Threshold:          8,
		Votes:              map[[32]byte]int{f.ID: 5},
	})
	lastVote := tbl.LastVote()

	// Non-admin: no tallies.
	info := buildFeatureInfo(f.ID, map[[32]byte]bool{}, tbl, lastVote, false)
	if _, ok := info["count"]; ok {
		t.Fatal("non-admin must not see count")
	}

	// Admin, not enabled: tallies present.
	info = buildFeatureInfo(f.ID, map[[32]byte]bool{}, tbl, lastVote, true)
	if info["count"] != 5 || info["validations"] != 10 || info["threshold"] != 8 {
		t.Fatalf("admin tallies wrong: %+v", info)
	}

	// Admin but enabled: no tallies (rippled only reports for not-enabled).
	info = buildFeatureInfo(f.ID, map[[32]byte]bool{f.ID: true}, tbl, lastVote, true)
	if _, ok := info["count"]; ok {
		t.Fatal("enabled amendment must not report tallies")
	}
}

func TestFeatureVote_Obsolete(t *testing.T) {
	retired := amendment.FeatureByName("fixAMMOverflowOffer")
	if retired == nil || retired.Vote != amendment.VoteObsolete {
		t.Fatal("fixAMMOverflowOffer must be registered as obsolete")
	}
	tbl := amendment.NewTable()
	tbl.UpVote(retired.ID)
	if got := featureVote(retired.ID, tbl); got != featureVoteObsolete {
		t.Fatalf("obsolete vote = %v, want obsolete even when upvoted", got)
	}
	info := buildFeatureInfo(retired.ID, map[[32]byte]bool{}, tbl, nil, true)
	if info["vetoed"] != "Obsolete" {
		t.Fatalf("obsolete vetoed = %v, want \"Obsolete\"", info["vetoed"])
	}
}

// rippled's amendment table is seeded with the supported amendments only; an
// unsupported or subsumed one is listed once the ledger, a majority or an
// operator vote names it, without a name unless the operator upvoted it.
func TestFeatureListedMatchesRippledTable(t *testing.T) {
	unsupported := amendment.FeatureByName("MPTokensV2")
	subsumed := amendment.FeatureByName("fixNFTokenDirV1")
	supported := amendment.FeatureByName("DID")
	if unsupported == nil || unsupported.Supported != amendment.SupportedNo || subsumed == nil || subsumed.Supported != amendment.SupportedNo || supported == nil {
		t.Fatal("test amendments are not registered as expected")
	}
	unknown := [32]byte{0xAB}

	for _, id := range [][32]byte{unsupported.ID, subsumed.ID, unknown} {
		if featureListed(id, map[[32]byte]bool{}, nil, amendment.NewTable()) {
			t.Fatalf("%X listed without a ledger, majority or vote reference", id)
		}
	}
	if !featureListed(supported.ID, nil, nil, nil) {
		t.Fatal("supported amendment must always be listed")
	}

	for name, listed := range map[string]func(id [32]byte) bool{
		"enabled":  func(id [32]byte) bool { return featureListed(id, map[[32]byte]bool{id: true}, nil, nil) },
		"majority": func(id [32]byte) bool { return featureListed(id, nil, map[[32]byte]uint32{id: 1}, nil) },
		"entry": func(id [32]byte) bool {
			tbl := amendment.NewTable()
			tbl.AddEntry(id, "")
			return featureListed(id, nil, nil, tbl)
		},
	} {
		for _, id := range [][32]byte{unsupported.ID, subsumed.ID, unknown} {
			if !listed(id) {
				t.Errorf("%s: %X must be listed", name, id)
			}
		}
	}

	info := buildFeatureInfo(unsupported.ID, map[[32]byte]bool{unsupported.ID: true}, nil, nil, true)
	if _, ok := info["name"]; ok || info["supported"] != false || info["enabled"] != true {
		t.Fatalf("enabled unsupported entry = %v", info)
	}
	info = buildFeatureInfo(unknown, map[[32]byte]bool{}, nil, nil, true)
	if _, ok := info["name"]; ok || info["supported"] != false || info["vetoed"] != true {
		t.Fatalf("unknown entry = %v", info)
	}

	// A config upvote names the amendment; a vote that only names its ID does not.
	tbl := amendment.NewTable()
	tbl.UpVote(unsupported.ID)
	tbl.AddEntry(unsupported.ID, unsupported.Name)
	info = buildFeatureInfo(unsupported.ID, map[[32]byte]bool{}, tbl, nil, true)
	if info["name"] != "MPTokensV2" || info["supported"] != false || info["vetoed"] != false {
		t.Fatalf("config-upvoted unsupported entry = %v", info)
	}
	tbl = amendment.NewTable()
	tbl.AddEntry(unsupported.ID, "")
	tbl.UpVote(unsupported.ID)
	info = buildFeatureInfo(unsupported.ID, map[[32]byte]bool{}, tbl, nil, true)
	if _, ok := info["name"]; ok || info["vetoed"] != false {
		t.Fatalf("vetoed-then-unvetoed unsupported entry = %v", info)
	}
}

func TestFeatureStoredName(t *testing.T) {
	id := amendment.FeatureMPTokensV2
	key := featureHex(id)
	for _, version := range []int{1, 2, 3} {
		for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
			ctrl := &voteRecordingController{table: amendment.NewTable()}
			ctx := &types.RpcContext{
				Context: t.Context(), Role: role, ApiVersion: version,
				Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ctrl}),
			}
			call := func(params string, wantCode int) any {
				t.Helper()
				result, err := (&FeatureMethod{}).Handle(ctx, json.RawMessage(params))
				if wantCode == 0 {
					require.Nil(t, err, params)
				} else {
					require.NotNil(t, err, params)
					require.Equal(t, wantCode, err.Code, params)
					require.Nil(t, result)
				}
				return result
			}
			const empty = `{"feature":""}`
			call(empty, rpcerrors.RpcBAD_FEATURE)
			ctrl.table.AddEntry([32]byte{}, "")
			call(empty, rpcerrors.RpcBAD_FEATURE)
			ctrl.table = amendment.NewTable()
			ctrl.table.AddEntry(id, "")
			info := map[string]any{"enabled": false, "supported": false}
			code := rpcerrors.RpcNO_PERMISSION
			if role == types.RoleAdmin {
				info["vetoed"] = true
				code = rpcerrors.RpcINVALID_PARAMS
			}
			want := map[string]any{key: info}
			require.Equal(t, want, call(`{"feature":"`+key+`"}`, 0))
			require.Equal(t, want, call(empty, 0))
			call(`{"feature":"","vetoed":"bad"}`, code)
			ctrl.table.AddEntry(id, "Historical")
			info["name"] = "Historical"
			require.Equal(t, want, call(`{"feature":"Historical"}`, 0))
			call(empty, rpcerrors.RpcBAD_FEATURE)
			call(`{"feature":"historical"}`, rpcerrors.RpcBAD_FEATURE)

			ctrl.table = amendment.NewTable()
			ctrl.table.Enable(id)
			require.Equal(t, map[string]any{key: map[string]any{
				"enabled": true, "supported": false,
			}}, call(empty, 0))

			ctrl.table = amendment.NewTable()
			other := [32]byte{0xa1}
			ctrl.table.AddEntry(other, "")
			ctrl.table.AddEntry(id, "")
			selected := call(empty, 0).(map[string]any)
			require.Len(t, selected, 1)
			for hash := range selected {
				require.Contains(t, []string{key, featureHex(other)}, hash)
			}
			require.Equal(t, selected, call(empty, 0))

			ctrl.table = amendment.NewTable()
			did := amendment.FeatureDID
			ctrl.table.AddEntry(did, "")
			byName := call(`{"feature":"DID"}`, 0)
			require.Equal(t, byName, call(`{"feature":"`+featureHex(did)+`"}`, 0))
			ctrl.table.AddEntry(did, key)
			call(`{"feature":"DID"}`, rpcerrors.RpcBAD_FEATURE)
			alias := call(`{"feature":"`+key+`"}`, 0).(map[string]any)
			details := map[string]any{"enabled": false, "supported": true, "name": key}
			if role == types.RoleAdmin {
				details["vetoed"] = true
			}
			require.Equal(t, map[string]any{featureHex(did): details}, alias)
			require.Equal(t, alias, call(`{"feature":"`+featureHex(did)+`"}`, 0))
			require.Zero(t, ctrl.persisted)
		}
	}
}

// voteRecordingController applies votes to its table like the ledger service
// and counts the persisted ones.
type voteRecordingController struct {
	types.LedgerService
	table     *amendment.Table
	closed    types.LedgerStateView
	validated types.LedgerStateView
	persisted int
}

func (c *voteRecordingController) Table() *amendment.Table { return c.table }
func (c *voteRecordingController) SetAmendmentVoteIf(_ context.Context, id [32]byte, vetoed bool, eligible func() bool) error {
	if !eligible() {
		return nil
	}
	c.persisted++
	if vetoed {
		c.table.Veto(id)
	} else {
		c.table.UpVote(id)
	}
	return nil
}
func (c *voteRecordingController) GetClosedLedgerView() (types.LedgerStateView, error) {
	return c.closed, nil
}

func (c *voteRecordingController) GetLedgerViewByShortcut(_ context.Context, shortcut string) (types.LedgerStateView, types.LedgerReader, error) {
	if shortcut != "validated" {
		panic("feature queried " + shortcut)
	}
	return c.validated, nil, nil
}

// The vetoed parameter follows rippled AmendmentTableImpl::veto / unVeto: a
// veto only changes and persists an up vote, but adds the amendment to the
// table; an unveto only changes and persists a down vote of a listed one.
func TestFeatureVetoFollowsRippledTable(t *testing.T) {
	controller := &voteRecordingController{table: amendment.NewTable()}
	call := func(role types.Role, params string) (map[string]any, *rpcerrors.RpcError) {
		t.Helper()
		result, rpcErr := (&FeatureMethod{}).Handle(&types.RpcContext{
			Context:  context.Background(),
			Role:     role,
			Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: controller}),
		}, json.RawMessage(params))
		if rpcErr != nil {
			return nil, rpcErr
		}
		return result.(map[string]any), nil
	}
	unknown := strings.Repeat("CD", 32)

	_, rpcErr := call(types.RoleGuest, `{"feature":"DID","vetoed":false}`)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcNO_PERMISSION, rpcErr.Code)

	_, rpcErr = call(types.RoleAdmin, `{"feature":"`+unknown+`","vetoed":false}`)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
	require.Zero(t, controller.persisted)

	resp, rpcErr := call(types.RoleAdmin, `{"feature":"`+unknown+`","vetoed":true}`)
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{"enabled": false, "supported": false, "vetoed": true}, resp[unknown])
	require.Zero(t, controller.persisted, "a down vote is not changed or persisted")
	resp, rpcErr = call(types.RoleAdmin, `{}`)
	require.Nil(t, rpcErr)
	require.Contains(t, resp["features"], unknown, "the vetoed amendment stays listed")

	_, rpcErr = call(types.RoleAdmin, `{"feature":"DID","vetoed":true}`)
	require.Nil(t, rpcErr)
	require.Zero(t, controller.persisted, "DID already defaults to a down vote")

	did := featureHex(amendment.FeatureDID)
	resp, rpcErr = call(types.RoleAdmin, `{"feature":"DID","vetoed":false}`)
	require.Nil(t, rpcErr)
	require.Equal(t, false, resp[did].(map[string]any)["vetoed"])
	require.Equal(t, 1, controller.persisted)

	resp, rpcErr = call(types.RoleAdmin, `{"feature":"DID","vetoed":true}`)
	require.Nil(t, rpcErr)
	require.Equal(t, true, resp[did].(map[string]any)["vetoed"])
	require.Equal(t, 2, controller.persisted)

	resp, rpcErr = call(types.RoleAdmin, `{"feature":"fixAMMOverflowOffer","vetoed":true}`)
	require.Nil(t, rpcErr)
	require.Equal(t, "Obsolete", resp[featureHex(amendment.FeatureFixAMMOverflowOffer)].(map[string]any)["vetoed"])
	require.Equal(t, 2, controller.persisted, "an obsolete vote never changes")

	// Vetoing then unvetoing an unsupported amendment by ID gives it no name.
	mpt := featureHex(amendment.FeatureMPTokensV2)
	_, rpcErr = call(types.RoleAdmin, `{"feature":"`+mpt+`","vetoed":true}`)
	require.Nil(t, rpcErr)
	resp, rpcErr = call(types.RoleAdmin, `{"feature":"`+mpt+`","vetoed":false}`)
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{"enabled": false, "supported": false, "vetoed": false}, resp[mpt])
	require.Equal(t, 3, controller.persisted)
}

func TestFeatureZeroID(t *testing.T) {
	full := strings.Repeat("0", 64)
	for _, version := range []int{1, 2, 3} {
		ctrl := &voteRecordingController{table: amendment.NewTable()}
		services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ctrl})
		call := func(role types.Role, params string, wantCode int) any {
			t.Helper()
			ctx := &types.RpcContext{Context: t.Context(), Role: role, ApiVersion: version, Services: services}
			result, err := (&FeatureMethod{}).Handle(ctx, json.RawMessage(params))
			if wantCode != 0 {
				require.NotNil(t, err, params)
				require.Equal(t, wantCode, err.Code, params)
				require.Nil(t, result)
			} else {
				require.Nil(t, err, params)
			}
			return result
		}
		for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
			call(role, `{"feature":"0"}`, rpcerrors.RpcBAD_FEATURE)
			call(role, `{"feature":"`+full+`"}`, rpcerrors.RpcBAD_FEATURE)
			call(role, `{"feature":"1"}`, rpcerrors.RpcBAD_FEATURE)
			call(role, `{"feature":"00"}`, rpcerrors.RpcBAD_FEATURE)
			call(role, `{"feature":0}`, rpcerrors.RpcINVALID_PARAMS)
		}
		for _, id := range []string{"1", "00", "0x0", full[1:], full + "0"} {
			call(types.RoleGuest, `{"feature":"`+id+`","vetoed":true}`, rpcerrors.RpcBAD_FEATURE)
		}
		call(types.RoleAdmin, `{"feature":"0","vetoed":false}`, rpcerrors.RpcBAD_FEATURE)
		call(types.RoleGuest, `{"feature":"0","vetoed":"bad"}`, rpcerrors.RpcNO_PERMISSION)
		call(types.RoleGuest, `{"feature":"0","vetoed":true}`, rpcerrors.RpcNO_PERMISSION)
		call(types.RoleAdmin, `{"feature":"0","vetoed":"bad"}`, rpcerrors.RpcINVALID_PARAMS)
		_, found := ctrl.table.EntryName([32]byte{})
		require.False(t, found)
		admin := map[string]any{full: map[string]any{"enabled": false, "supported": false, "vetoed": true}}
		guest := map[string]any{full: map[string]any{"enabled": false, "supported": false}}
		require.Equal(t, admin, call(types.RoleAdmin, `{"feature":"0","vetoed":true}`, 0))
		_, found = ctrl.table.EntryName([32]byte{})
		require.True(t, found)
		for _, id := range []string{"0", full} {
			params := `{"feature":"` + id + `"}`
			require.Equal(t, admin, call(types.RoleAdmin, params, 0))
			require.Equal(t, guest, call(types.RoleGuest, params, 0))
		}
		require.Zero(t, ctrl.persisted)
		admin[full].(map[string]any)["vetoed"] = false
		require.Equal(t, admin, call(types.RoleAdmin, `{"feature":"0","vetoed":false}`, 0))
		require.Equal(t, admin, call(types.RoleAdmin, `{"feature":"`+full+`","vetoed":false}`, 0))
		require.True(t, ctrl.table.IsUpVoted([32]byte{}))
		require.Equal(t, 1, ctrl.persisted)
	}
}
