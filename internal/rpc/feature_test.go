package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFeatureNoParams tests that calling feature with no params returns all features.
// Based on rippled Feature_test.cpp testNoParams()
func TestFeatureNoParams(t *testing.T) {
	mock := newMockLedgerService()
	services := newTestServices(mock)

	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Call with nil params (no parameters)
	result, rpcErr := method.Handle(ctx, nil)

	require.Nil(t, rpcErr, "Expected no error for feature with no params")
	require.NotNil(t, result, "Expected result")

	// Convert to map
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Response should have a "features" key
	require.Contains(t, resp, "features", "Response should contain 'features' key")

	features := resp["features"].(map[string]any)

	// There should be at least some features registered
	allFeatures := amendment.SupportedFeatures()
	require.Greater(t, len(allFeatures), 0, "There should be at least some features")
	assert.Equal(t, len(allFeatures), len(features),
		"All supported features should be returned")

	// Verify each feature has the expected structure
	for hexID, featureData := range features {
		feature := featureData.(map[string]any)
		assert.Contains(t, feature, "name", "Feature %s should have 'name'", hexID)
		assert.Contains(t, feature, "enabled", "Feature %s should have 'enabled'", hexID)
		assert.Contains(t, feature, "supported", "Feature %s should have 'supported'", hexID)

		// Name should be a non-empty string
		name, ok := feature["name"].(string)
		assert.True(t, ok, "Feature name should be a string")
		assert.NotEmpty(t, name, "Feature name should not be empty")

		// enabled and supported should be booleans
		enabled, ok := feature["enabled"].(bool)
		assert.True(t, ok, "Feature enabled should be a boolean")
		_, ok = feature["supported"].(bool)
		assert.True(t, ok, "Feature supported should be a boolean")

		// vetoed is admin-only and only for not-yet-enabled amendments
		// (rippled injectJson). This ctx is admin, so vetoed is present iff !enabled.
		if enabled {
			assert.NotContains(t, feature, "vetoed", "enabled feature %s must not report vetoed", hexID)
		} else {
			assert.Contains(t, feature, "vetoed", "not-enabled feature %s should report vetoed for admin", hexID)
		}
	}
}

// TestFeatureNoParamsEmptyObject tests that calling feature with empty params returns all features.
func TestFeatureNoParamsEmptyObject(t *testing.T) {
	mock := newMockLedgerService()
	services := newTestServices(mock)

	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	paramsJSON, err := json.Marshal(map[string]any{})
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr, "Expected no error for feature with empty params")
	require.NotNil(t, result, "Expected result")

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	require.Contains(t, resp, "features")
	features := resp["features"].(map[string]any)
	assert.Greater(t, len(features), 0, "Should return all features")
}

// TestFeatureSingleLookupByName tests looking up a single feature by name.
// Based on rippled Feature_test.cpp testSingleFeature()
func TestFeatureSingleLookupByName(t *testing.T) {
	mock := newMockLedgerService()
	services := newTestServices(mock)

	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Pick the first feature from the registry to test with
	allFeatures := amendment.SupportedFeatures()
	require.Greater(t, len(allFeatures), 0, "Need at least one feature for test")
	testFeature := allFeatures[0]

	params := map[string]any{
		"feature": testFeature.Name,
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr, "Expected no error for valid feature name lookup")
	require.NotNil(t, result, "Expected result")

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Response should contain exactly one entry keyed by hex ID
	assert.Equal(t, 1, len(resp), "Single feature lookup should return one entry")

	expectedHexID := strings.ToUpper(hex.EncodeToString(testFeature.ID[:]))
	require.Contains(t, resp, expectedHexID, "Response should contain feature hex ID")

	feature := resp[expectedHexID].(map[string]any)
	assert.Equal(t, testFeature.Name, feature["name"], "Feature name should match")
	assert.Contains(t, feature, "enabled")
	assert.Contains(t, feature, "supported")
	// vetoed is admin-only and only for not-yet-enabled amendments (ctx is admin).
	if enabled, _ := feature["enabled"].(bool); enabled {
		assert.NotContains(t, feature, "vetoed")
	} else {
		assert.Contains(t, feature, "vetoed")
	}
}

// TestFeatureSingleLookupByHexID tests looking up a single feature by hex ID.
// Based on rippled Feature_test.cpp testNonAdmin - single feature by hex
func TestFeatureSingleLookupByHexID(t *testing.T) {
	mock := newMockLedgerService()
	services := newTestServices(mock)

	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Pick a feature and use its hex ID
	allFeatures := amendment.SupportedFeatures()
	require.Greater(t, len(allFeatures), 0, "Need at least one feature for test")
	testFeature := allFeatures[0]

	hexID := strings.ToUpper(hex.EncodeToString(testFeature.ID[:]))

	params := map[string]any{
		"feature": hexID,
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	require.Nil(t, rpcErr, "Expected no error for valid feature hex ID lookup")
	require.NotNil(t, result, "Expected result")

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Response should contain exactly one entry
	assert.Equal(t, 1, len(resp), "Single feature lookup should return one entry")
	require.Contains(t, resp, hexID)

	feature := resp[hexID].(map[string]any)
	assert.Equal(t, testFeature.Name, feature["name"])
	assert.Contains(t, feature, "enabled")
	assert.Contains(t, feature, "supported")
	// vetoed is admin-only and only for not-yet-enabled amendments (ctx is admin).
	if enabled, _ := feature["enabled"].(bool); enabled {
		assert.NotContains(t, feature, "vetoed")
	} else {
		assert.Contains(t, feature, "vetoed")
	}
}

// TestFeatureInvalidName tests that looking up a non-existent feature name returns error.
// Based on rippled Feature_test.cpp testInvalidFeature()
func TestFeatureInvalidName(t *testing.T) {
	mock := newMockLedgerService()
	services := newTestServices(mock)

	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name    string
		feature string
	}{
		{"unknown feature name", "AllTheThings"},
		{"unknown feature ID", "1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF1234567890ABCDEF"},
		{"case sensitive mismatch", "multisignreserve"}, // wrong case
		{"empty-ish string", "x"},
		{"random string", "notAFeature"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"feature": tc.feature,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for invalid feature name")
			require.NotNil(t, rpcErr, "Expected error for invalid feature name")
			assert.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code, "rippled returns rpcBAD_FEATURE for an unknown feature")
			assert.Equal(t, "badFeature", rpcErr.ErrorString)
			assert.Equal(t, "Feature unknown or invalid.", rpcErr.Message)
		})
	}
}

type featureVoteLedgerService struct {
	*mockLedgerService
	table     *amendment.Table
	afterVote func()
}

func (s *featureVoteLedgerService) Table() *amendment.Table { return s.table }

func (s *featureVoteLedgerService) SetAmendmentVote(_ context.Context, id [32]byte, vetoed bool) error {
	_, _ = s.table.ApplyVote(id, vetoed)
	if s.afterVote != nil {
		s.afterVote()
	}
	return nil
}

func TestFeatureUnknownIDPermissionsAndDynamicRecords(t *testing.T) {
	unknown := [32]byte{0xA1, 0xB2, 0xC3, 0xD4}
	hexID := strings.ToUpper(hex.EncodeToString(unknown[:]))
	service := &featureVoteLedgerService{
		mockLedgerService: newMockLedgerService(),
		table:             amendment.NewTable(),
	}
	services := newTestServices(service)
	method := &handlers.FeatureMethod{}
	params, err := json.Marshal(map[string]any{"feature": hexID, "vetoed": true})
	require.NoError(t, err)

	guestCtx := &types.RpcContext{
		Context:  context.Background(),
		Role:     types.RoleGuest,
		Services: services,
	}
	result, rpcErr := method.Handle(guestCtx, params)
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcNO_PERMISSION, rpcErr.Code)
	assert.Equal(t, "noPermission", rpcErr.ErrorString)
	assert.Nil(t, service.table.FeatureByID(unknown), "guest must not create a dynamic record")

	adminCtx := &types.RpcContext{
		Context:  context.Background(),
		Role:     types.RoleAdmin,
		Services: services,
	}
	service.afterVote = func() {
		service.table.SetLastVote(&amendment.LastVote{
			TrustedValidations: 3, Votes: map[[32]byte]int{unknown: 2},
		})
	}
	result, rpcErr = method.Handle(adminCtx, params)
	require.Nil(t, rpcErr)
	entry, ok := result.(map[string]any)[hexID].(map[string]any)
	require.True(t, ok, "veto response must be keyed by the canonical ID")
	assert.Equal(t, false, entry["enabled"])
	assert.Equal(t, false, entry["supported"])
	assert.Equal(t, true, entry["vetoed"])
	assert.Equal(t, 2, entry["count"])
	assert.Equal(t, 3, entry["validations"])
	assert.NotContains(t, entry, "name")

	result, rpcErr = method.Handle(adminCtx, nil)
	require.Nil(t, rpcErr)
	features := result.(map[string]any)["features"].(map[string]any)
	assert.Contains(t, features, hexID, "veto-created unknown IDs must be listed")

	fresh := [32]byte{0xE1, 0xF2, 0x03, 0x14}
	freshHex := strings.ToUpper(hex.EncodeToString(fresh[:]))
	freshParams, err := json.Marshal(map[string]any{"feature": freshHex, "vetoed": false})
	require.NoError(t, err)
	result, rpcErr = method.Handle(adminCtx, freshParams)
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
	assert.Equal(t, "badFeature", rpcErr.ErrorString)

	named := [32]byte{0x21, 0x32, 0x43, 0x54}
	service.table.LoadVote(named, "DynamicFeature", false)
	namedHex := strings.ToUpper(hex.EncodeToString(named[:]))
	result, rpcErr = method.Handle(adminCtx, mapRaw(t, map[string]any{"feature": "DynamicFeature"}))
	require.Nil(t, rpcErr)
	namedEntry := result.(map[string]any)[namedHex].(map[string]any)
	assert.Equal(t, "DynamicFeature", namedEntry["name"])

	result, rpcErr = method.Handle(adminCtx, mapRaw(t, map[string]any{"feature": "dynamicfeature"}))
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
}

func TestFeatureFieldNamesAndEmbeddedNUL(t *testing.T) {
	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{Role: types.RoleGuest, Services: newTestServices(newMockLedgerService())}
	result, rpcErr := method.Handle(ctx, json.RawMessage(`{"Feature":false}`))
	require.Nil(t, rpcErr)
	require.Contains(t, result, "features")

	result, rpcErr = method.Handle(ctx, json.RawMessage(`{"feature":"DID\u0000suffix","VETOED":true}`))
	require.Nil(t, rpcErr)
	require.Contains(t, result, strings.ToUpper(hex.EncodeToString(amendment.FeatureDID[:])))
}

func mapRaw(t *testing.T, value map[string]any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return encoded
}

// TestFeatureResponseStructure validates the structure of each feature entry.
// Based on rippled Feature_test.cpp testNoParams() - validates enabled/supported/vetoed fields
func TestFeatureResponseStructure(t *testing.T) {
	mock := newMockLedgerService()
	services := newTestServices(mock)

	method := &handlers.FeatureMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	result, rpcErr := method.Handle(ctx, nil)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	features := resp["features"].(map[string]any)

	for hexID, featureData := range features {
		feature := featureData.(map[string]any)

		t.Run("feature_"+hexID[:8], func(t *testing.T) {
			// Verify hex ID is valid 64-char hex string
			assert.Equal(t, 64, len(hexID), "Feature hex ID should be 64 characters")
			_, err := hex.DecodeString(hexID)
			assert.NoError(t, err, "Feature hex ID should be valid hex")

			// Verify structure: {name, supported, enabled, vetoed}
			name := feature["name"].(string)
			assert.NotEmpty(t, name)

			supported := feature["supported"].(bool)
			enabled := feature["enabled"].(bool)

			// If enabled, it must be supported
			if enabled {
				assert.True(t, supported, "Enabled feature %s must be supported", name)
			}

			// vetoed is admin-only and only for not-yet-enabled amendments
			// (rippled injectJson). This ctx is admin: present iff !enabled.
			vetoed, hasVetoed := feature["vetoed"]
			if enabled {
				assert.False(t, hasVetoed, "enabled feature %s must not report vetoed", name)
			} else {
				require.True(t, hasVetoed, "not-enabled feature %s should report vetoed for admin", name)
				// vetoed can be bool or string "Obsolete"
				switch v := vetoed.(type) {
				case bool:
					// Valid
					_ = v
				case string:
					assert.Equal(t, "Obsolete", v, "String vetoed value should be 'Obsolete'")
				default:
					t.Errorf("vetoed for feature %s has unexpected type %T", name, vetoed)
				}
			}
		})
	}
}

// TestFeatureMethodMetadata tests the method's metadata functions.
// Verifies the public (USER) access role; admin-only fields are gated inside the
// handler, not at the command level (rippled Handler.cpp: {"feature", Role::USER}).
func TestFeatureMethodMetadata(t *testing.T) {
	method := &handlers.FeatureMethod{}

	t.Run("RequiredRole is Guest", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"feature should be a public (USER) command, not admin-gated")
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}
