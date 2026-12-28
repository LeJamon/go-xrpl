package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unsupportedAmendmentID is a hash absent from the registry, so isSupported()
// reports false — used to drive firstUnsupportedExpected.
var unsupportedAmendmentID = [32]byte{0xAB, 0xCD, 0xEF, 0x01}

// stubAmendmentsView is a minimal LedgerStateView that serves one Amendments
// SLE for Read(keylet.Amendments()); every other operation is a no-op.
type stubAmendmentsView struct {
	amendmentsData []byte
	readErr        error
}

func (v *stubAmendmentsView) Read(k keylet.Keylet) ([]byte, error) {
	if k == keylet.Amendments() {
		return v.amendmentsData, v.readErr
	}
	return nil, nil
}
func (v *stubAmendmentsView) Exists(keylet.Keylet) (bool, error)                 { return false, nil }
func (v *stubAmendmentsView) Insert(keylet.Keylet, []byte) error                 { return nil }
func (v *stubAmendmentsView) Update(keylet.Keylet, []byte) error                 { return nil }
func (v *stubAmendmentsView) Erase(keylet.Keylet) error                          { return nil }
func (v *stubAmendmentsView) ForEach(func(key [32]byte, data []byte) bool) error { return nil }
func (v *stubAmendmentsView) Succ([32]byte) ([32]byte, []byte, bool, error) {
	return [32]byte{}, nil, false, nil
}
func (v *stubAmendmentsView) AdjustDropsDestroyed(drops.XRPAmount) error { return nil }
func (v *stubAmendmentsView) TxExists([32]byte) (bool, error)            { return false, nil }
func (v *stubAmendmentsView) Rules() *amendment.Rules                    { return nil }
func (v *stubAmendmentsView) LedgerSeq() uint32                          { return 0 }

// mockServerInfoWarnings adds a live amendment table to the server_info mock so
// buildAmendmentWarnings can read firstUnsupportedExpected.
type mockServerInfoWarnings struct {
	*mockLedgerServiceServerInfo
	table *amendment.Table
}

func (m *mockServerInfoWarnings) Table() *amendment.Table { return m.table }

// serverInfoWarnings runs server_info and returns the parsed warnings array.
func serverInfoWarnings(t *testing.T, mock *mockServerInfoWarnings, isAdmin bool) []map[string]any {
	t.Helper()
	services := &types.ServiceContainer{Ledger: mock, NodePublicKey: testNodePublicKey()}
	method := &handlers.ServerInfoMethod{}
	role := types.RoleGuest
	if isAdmin {
		role = types.RoleAdmin
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       role,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(services),
	}

	result, rpcErr := method.Handle(ctx, nil)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(resultJSON, &resp))

	info, ok := resp["info"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := info["warnings"].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, w := range raw {
		out = append(out, w.(map[string]any))
	}
	return out
}

func warningByID(warnings []map[string]any, id int) map[string]any {
	for _, w := range warnings {
		if int(w["id"].(float64)) == id {
			return w
		}
	}
	return nil
}

// TestServerInfoAmendmentWarnings exercises the server_info warning wire shape
// end-to-end through ServerInfoMethod.Handle. Mirrors rippled
// NetworkOPsImp::getServerInfo (NetworkOPs.cpp:2644-2676).
func TestServerInfoAmendmentWarnings(t *testing.T) {
	// Build a table holding an unsupported amendment in majority (not enabled),
	// so firstUnsupportedExpected is set but the node is not blocked.
	tbl := amendment.NewTable()
	const majorityClose uint32 = 800_000_000
	tbl.DoValidatedLedger(256, nil, map[[32]byte]uint32{unsupportedAmendmentID: majorityClose})
	expDate, ok := tbl.FirstUnsupportedExpected()
	require.True(t, ok, "test setup: firstUnsupportedExpected must be set")
	wantUTC := time.Unix(int64(expDate)+protocol.RippleEpochUnix, 0).UTC().Format("2006-Jan-02 15:04:05.000000000 UTC")

	t.Run("admin sees unsupported-majority (1001) with rippled date format", func(t *testing.T) {
		mock := &mockServerInfoWarnings{mockLedgerServiceServerInfo: newMockLedgerServiceServerInfo(), table: tbl}
		warnings := serverInfoWarnings(t, mock, true)

		w := warningByID(warnings, types.WarningUnsupportedAmendmentsMajority)
		require.NotNil(t, w, "admin must see the 1001 warning")
		assert.Equal(t,
			"One or more unsupported amendments have reached majority. Upgrade to the latest version before they are activated to avoid being amendment blocked.",
			w["message"])

		details := w["details"].(map[string]any)
		assert.Equal(t, float64(expDate), details["expected_date"],
			"expected_date is XRPL-epoch seconds (rippled time_since_epoch().count())")
		gotUTC, _ := details["expected_date_UTC"].(string)
		assert.Equal(t, wantUTC, gotUTC,
			"expected_date_UTC uses rippled's %%Y-%%b-%%d %%T %%Z form, not RFC3339")
		assert.Contains(t, gotUTC, "May",
			"rippled renders the abbreviated month name (%%b); RFC3339 would be numeric")

		assert.Nil(t, warningByID(warnings, types.WarningAmendmentBlocked),
			"node is not blocked, so no 1002")
	})

	t.Run("non-admin does not see 1001", func(t *testing.T) {
		mock := &mockServerInfoWarnings{mockLedgerServiceServerInfo: newMockLedgerServiceServerInfo(), table: tbl}
		warnings := serverInfoWarnings(t, mock, false)
		assert.Nil(t, warningByID(warnings, types.WarningUnsupportedAmendmentsMajority),
			"unsupported-majority warning is admin-only (rippled: admin && isAmendmentWarned)")
	})

	t.Run("blocked node emits 1002 and suppresses 1001", func(t *testing.T) {
		mock := &mockServerInfoWarnings{mockLedgerServiceServerInfo: newMockLedgerServiceServerInfo(), table: tbl}
		mock.amendmentBlocked = true
		warnings := serverInfoWarnings(t, mock, true) // admin, but blocked

		blocked := warningByID(warnings, types.WarningAmendmentBlocked)
		require.NotNil(t, blocked, "blocked node must emit 1002")
		assert.Equal(t,
			"This server is amendment blocked, and must be updated to be able to stay in sync with the network.",
			blocked["message"])

		assert.Nil(t, warningByID(warnings, types.WarningUnsupportedAmendmentsMajority),
			"1001 is suppressed while blocked (isAmendmentWarned == !blocked && warned)")
	})

	t.Run("healthy node emits no amendment warnings", func(t *testing.T) {
		mock := &mockServerInfoWarnings{mockLedgerServiceServerInfo: newMockLedgerServiceServerInfo(), table: amendment.NewTable()}
		warnings := serverInfoWarnings(t, mock, true)
		assert.Nil(t, warningByID(warnings, types.WarningUnsupportedAmendmentsMajority))
		assert.Nil(t, warningByID(warnings, types.WarningAmendmentBlocked))
	})
}

// mockFeatureLedger serves an Amendments SLE so the feature handler can surface
// the per-amendment `majority` field end-to-end.
type mockFeatureLedger struct {
	*mockLedgerService
	view   *stubAmendmentsView
	closed *stubAmendmentsView
}

func (m *mockFeatureLedger) GetClosedLedgerView() (types.LedgerStateView, error) {
	if m.closed == nil {
		return nil, nil
	}
	return m.closed, nil
}

func (m *mockFeatureLedger) GetValidatedLedgerView() types.LedgerStateReader {
	if m.view == nil {
		return nil
	}
	return m.view
}

// TestFeatureMajorityFieldEndToEnd drives FeatureMethod.Handle against a ledger
// whose Amendments SLE lists an amendment in majority, and asserts the `majority`
// close time is surfaced. Mirrors rippled doFeature (Feature1.cpp:52,62,95).
func TestFeatureMajorityFieldEndToEnd(t *testing.T) {
	did := amendment.FeatureByName("DID")
	require.NotNil(t, did)

	const majorityClose uint32 = 700_000_000
	sleData, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{
		// DID is in majority but NOT in the enabled set.
		Majorities: []pseudo.MajorityEntry{{Amendment: did.ID, CloseTime: majorityClose}},
	})
	require.NoError(t, err)

	mock := &mockFeatureLedger{
		mockLedgerService: newMockLedgerService(),
		view:              &stubAmendmentsView{amendmentsData: sleData},
	}
	services := &types.ServiceContainer{Ledger: mock}
	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest, // majority is emitted to all callers, not admin-gated
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(services),
	}

	didHex := strings.ToUpper(hex.EncodeToString(did.ID[:]))

	t.Run("validated ledger read and decode errors", func(t *testing.T) {
		for _, view := range []*stubAmendmentsView{
			{readErr: context.Canceled},
			{amendmentsData: []byte{0xff}},
		} {
			ledger := &mockFeatureLedger{mockLedgerService: newMockLedgerService(), view: view}
			c := *ctx
			c.Services = newTestServices(ledger)
			result, rpcErr := method.Handle(&c, json.RawMessage(`{"feature":"DID"}`))
			require.Nil(t, result)
			require.NotNil(t, rpcErr)
			require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
			require.True(t, rpcErr.IsHandlerException())
		}
	})

	t.Run("a closed ledger ahead of validation cannot supply majority", func(t *testing.T) {
		closed := *mock.mockLedgerService
		closed.closedLedgerIndex++
		c := *ctx
		c.Services = newTestServices(&mockFeatureLedger{mockLedgerService: &closed, closed: mock.view})
		result, rpcErr := method.Handle(&c, json.RawMessage(`{"feature":"DID"}`))
		require.Nil(t, rpcErr)
		require.NotContains(t, marshalToMap(t, result), "majority")
	})

	t.Run("single feature lookup surfaces majority close time", func(t *testing.T) {
		params, _ := json.Marshal(map[string]any{"feature": "DID"})
		result, rpcErr := method.Handle(ctx, params)
		require.Nil(t, rpcErr)

		resp := marshalToMap(t, result)
		// rippled doFeature reports a single amendment's majority beside the
		// entry, not inside it.
		assert.Equal(t, float64(majorityClose), resp["majority"])
		feature := resp[didHex].(map[string]any)
		assert.NotContains(t, feature, "majority")
		assert.Equal(t, false, feature["enabled"], "DID is not in the enabled set")
	})

	t.Run("all-features response surfaces majority only for the majority amendment", func(t *testing.T) {
		result, rpcErr := method.Handle(ctx, nil)
		require.Nil(t, rpcErr)

		resp := marshalToMap(t, result)
		features := resp["features"].(map[string]any)

		didEntry := features[didHex].(map[string]any)
		assert.Equal(t, float64(majorityClose), didEntry["majority"])

		// A different, not-in-majority amendment must omit the field entirely.
		other := amendment.FeatureByName("AMM")
		require.NotNil(t, other)
		otherHex := strings.ToUpper(hex.EncodeToString(other.ID[:]))
		assert.NotContains(t, features[otherHex].(map[string]any), "majority",
			"amendment not in majority must omit majority")
	})
}

// rippled lists an amendment it does not support only once the ledger enables
// it or records a majority for it, and holds no name for it.
func TestFeatureListsUnsupportedLedgerAmendments(t *testing.T) {
	unknown := [32]byte{0xAB, 0xCD}
	sleData, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{
		Amendments: [][32]byte{amendment.FeatureMPTokensV2},
		Majorities: []pseudo.MajorityEntry{{Amendment: unknown, CloseTime: 700_000_000}},
	})
	require.NoError(t, err)
	mock := &mockFeatureLedger{
		mockLedgerService: newMockLedgerService(),
		view:              &stubAmendmentsView{amendmentsData: sleData},
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}
	method := &handlers.FeatureMethod{}
	mptHex := strings.ToUpper(hex.EncodeToString(amendment.FeatureMPTokensV2[:]))
	unknownHex := strings.ToUpper(hex.EncodeToString(unknown[:]))

	result, rpcErr := method.Handle(ctx, nil)
	require.Nil(t, rpcErr)
	features := marshalToMap(t, result)["features"].(map[string]any)
	assert.Equal(t, map[string]any{"enabled": true, "supported": false}, features[mptHex])
	assert.Equal(t, map[string]any{"enabled": false, "supported": false, "vetoed": true, "majority": float64(700_000_000)}, features[unknownHex])
	assert.NotContains(t, features, strings.ToUpper(hex.EncodeToString(amendment.FeatureInvariantsV1_1[:])))
	assert.NotContains(t, features, strings.ToUpper(hex.EncodeToString(amendment.FeatureNonFungibleTokensV1[:])))

	params, _ := json.Marshal(map[string]any{"feature": "MPTokensV2"})
	_, rpcErr = method.Handle(ctx, params)
	require.NotNil(t, rpcErr, "rippled's table holds no name for an unsupported amendment")
	assert.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)

	params, _ = json.Marshal(map[string]any{"feature": strings.ToLower(unknownHex)})
	result, rpcErr = method.Handle(ctx, params)
	require.Nil(t, rpcErr)
	resp := marshalToMap(t, result)
	assert.Equal(t, float64(700_000_000), resp["majority"])
	assert.Equal(t, map[string]any{"enabled": false, "supported": false, "vetoed": true}, resp[unknownHex])
}

func TestFeatureRetiredEnabledFollowsLedger(t *testing.T) {
	for _, featureCase := range []struct {
		name    string
		retired bool
	}{
		{"fixAMMOverflowOffer", true},
		{"fixCleanup3_1_3", false},
	} {
		t.Run(featureCase.name, func(t *testing.T) {
			feature := amendment.FeatureByName(featureCase.name)
			require.NotNil(t, feature)
			require.Equal(t, amendment.SupportedYes, feature.Supported)
			require.Equal(t, featureCase.retired, feature.Retired)
			if featureCase.retired {
				require.Equal(t, amendment.VoteObsolete, feature.Vote)
			} else {
				require.Equal(t, amendment.VoteDefaultYes, feature.Vote)
			}
			featureHex := strings.ToUpper(hex.EncodeToString(feature.ID[:]))
			method := &handlers.FeatureMethod{}

			for _, tc := range []struct {
				name       string
				omitSLE    bool
				amendments [][32]byte
				enabled    bool
			}{
				{name: "no Amendments SLE", omitSLE: true},
				{name: "omitted from ledger"},
				{name: "present in ledger", amendments: [][32]byte{feature.ID}, enabled: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var sleData []byte
					if !tc.omitSLE {
						var err error
						sleData, err = pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{
							Amendments: tc.amendments,
						})
						require.NoError(t, err)
					}
					mock := &mockFeatureLedger{
						mockLedgerService: newMockLedgerService(),
						view:              &stubAmendmentsView{amendmentsData: sleData},
					}
					ctx := &types.RpcContext{
						Context:    context.Background(),
						Role:       types.RoleAdmin,
						ApiVersion: types.ApiVersion1,
						Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
					}
					params, err := json.Marshal(map[string]any{"feature": feature.Name})
					require.NoError(t, err)
					result, rpcErr := method.Handle(ctx, params)
					require.Nil(t, rpcErr)

					expectedInfo := map[string]any{
						"name":      feature.Name,
						"enabled":   tc.enabled,
						"supported": true,
					}
					if !tc.enabled {
						expectedInfo["vetoed"] = false
						if featureCase.retired {
							expectedInfo["vetoed"] = "Obsolete"
						}
					}
					require.Equal(t, map[string]any{featureHex: expectedInfo}, marshalToMap(t, result))
				})
			}
		})
	}
}

func marshalToMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func TestFeatureValidatedMajority(t *testing.T) {
	const closeTime uint32 = 700_000_000
	did := amendment.FeatureDID
	id := strings.ToUpper(hex.EncodeToString(did[:]))
	view := func(majorities ...pseudo.MajorityEntry) *stubAmendmentsView {
		t.Helper()
		data, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{Majorities: majorities})
		require.NoError(t, err)
		return &stubAmendmentsView{amendmentsData: data}
	}
	empty := view()
	gain := view(pseudo.MajorityEntry{Amendment: did, CloseTime: closeTime})
	for _, tc := range []struct {
		name              string
		validated, closed *stubAmendmentsView
		want              bool
	}{
		{"no validated ledger", nil, gain, false},
		{"pending gain", empty, gain, false},
		{"validated gain", gain, gain, true},
		{"pending loss", gain, empty, true},
		{"validated loss", empty, empty, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &mockFeatureLedger{mockLedgerService: newMockLedgerService(), view: tc.validated, closed: tc.closed}
			method := &handlers.FeatureMethod{}
			for _, version := range []int{1, 2, 3} {
				ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleGuest, ApiVersion: version, Services: newTestServices(ledger)}
				list, rpcErr := method.Handle(ctx, nil)
				require.Nil(t, rpcErr)
				entries := list.(map[string]any)["features"].(map[string]any)
				if tc.validated == nil {
					const key = "303ACB16CF8DBD3B5C34F131A9D19A7DE01AE05F480A8A682B869D1B4AAC8CFC"
					require.Equal(t, map[string]any{"name": "fixCleanup3_1_3", "enabled": false, "supported": true}, entries[key])
					admin := *ctx
					admin.Role = types.RoleAdmin
					result, err := method.Handle(&admin, json.RawMessage(`{"feature":"fixCleanup3_1_3"}`))
					require.Nil(t, err)
					require.Equal(t, map[string]any{
						key: map[string]any{"name": "fixCleanup3_1_3", "enabled": false, "supported": true, "vetoed": false},
					}, result)
				}
				single, rpcErr := method.Handle(ctx, json.RawMessage(`{"feature":"DID"}`))
				require.Nil(t, rpcErr)
				response := single.(map[string]any)
				require.NotContains(t, response[id], "majority")
				for _, obj := range []map[string]any{entries[id].(map[string]any), response} {
					value, present := obj["majority"]
					require.Equal(t, tc.want, present)
					if tc.want {
						require.Equal(t, closeTime, value)
					}
				}
			}
		})
	}
}
