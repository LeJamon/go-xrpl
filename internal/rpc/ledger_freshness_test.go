package rpc

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type freshnessLedger struct {
	*accountOffersMock
	age time.Duration
}

func (m *freshnessLedger) GetValidatedLedgerAge() time.Duration { return m.age }

type freshnessCase struct {
	index                                 uint32
	currentUnavailable, closedUnavailable bool
}

func TestLedgerFreshnessAtUint32Boundary(t *testing.T) {
	registry, err := handlers.BuildRegistry()
	require.NoError(t, err)
	for _, tc := range []freshnessCase{
		{4_294_967_285, false, false},
		{4_294_967_286, true, false},
		{4_294_967_287, true, true},
		{4_294_967_295, true, true},
	} {
		for _, profile := range []string{"fresh", "standalone", "stale"} {
			for _, api := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
				t.Run(fmt.Sprintf("%d/%s/v%d", tc.index, profile, api), func(t *testing.T) {
					tc.check(t, registry, profile, api)
				})
			}
		}
	}
}

func (tc freshnessCase) check(t *testing.T, registry *types.MethodRegistry, profile string, api int) {
	const account = "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn"
	current, closed := tc.index, tc.index-1
	m := &freshnessLedger{newAccountOffersMock(), 119 * time.Second}
	m.currentLedgerIndex, m.closedLedgerIndex, m.validatedLedgerIndex = current, closed, closed
	m.standalone = profile == "standalone"
	stale := profile == "stale"
	if stale {
		m.age = 121 * time.Second
	}
	m.serverInfo = types.LedgerServerInfo{
		Standalone: m.standalone, ServerState: "full", HaveValidated: true,
		OpenLedgerSeq: current, ClosedLedgerSeq: closed, ValidatedLedgerSeq: closed,
		ClosedLedgerHash: [32]byte{byte(closed)},
	}
	hash := protocol.Hash256Hex(m.serverInfo.ClosedLedgerHash)
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: m, BetaRPCAPI: true})
	check := func(method string, params, want map[string]any) {
		t.Helper()
		ctx := &types.RpcContext{Context: t.Context(), ApiVersion: api, Role: types.RoleGuest, Services: services}
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		got, rpcErr := dispatchMethod(registry, nil, services, ctx, method, raw, rpcerrors.RpcErrorForbidden, rpcLog())
		if rpcErr != nil {
			got = rpcErr.ResponseFields()
		}
		assert.Equal(t, want, got, "%s %s", method, raw)
	}
	commandError := map[string]any{"error": "notSynced", "error_code": 18, "error_message": "Not synced to the network."}
	lookupError := map[string]any{"error": "notSynced", "error_code": 18, "error_message": "notSynced"}
	if api == types.ApiVersion1 {
		commandError = map[string]any{"error": "noCurrent", "error_code": 16, "error_message": "Current ledger is unavailable."}
		lookupError = map[string]any{"error": "noNetwork", "error_code": 17, "error_message": "InsufficientNetworkMode"}
	}
	if !m.standalone && (stale || tc.currentUnavailable) {
		check("ledger_current", map[string]any{}, commandError)
		check("ledger_closed", map[string]any{}, commandError)
	} else {
		check("ledger_current", map[string]any{}, map[string]any{"ledger_current_index": current})
		check("ledger_closed", map[string]any{}, map[string]any{"ledger_index": closed, "ledger_hash": hash})
	}

	openOffers := map[string]any{"account": account, "offers": []types.AccountOffer{}, "ledger_current_index": current, "validated": false}
	closedOffers := map[string]any{"account": account, "offers": []types.AccountOffer{}, "ledger_index": closed, "ledger_hash": hash, "validated": true}
	offers := func(params, want map[string]any, unavailable bool) {
		t.Helper()
		params["account"] = account
		if unavailable {
			want = lookupError
		}
		check("account_offers", params, want)
	}
	offers(map[string]any{}, openOffers, stale || tc.currentUnavailable)
	offers(map[string]any{"ledger_index": "current"}, openOffers, stale || tc.currentUnavailable)
	offers(map[string]any{"ledger_index": "closed"}, closedOffers, stale || tc.closedUnavailable)
	offers(map[string]any{"ledger_index": "validated"}, closedOffers, stale)
	offers(map[string]any{"ledger_index": current}, openOffers, stale)
	offers(map[string]any{"ledger_index": closed}, closedOffers, false)
	offers(map[string]any{"ledger_hash": hash}, closedOffers, false)
}

func TestConditionMetLedgerLagBoundary(t *testing.T) {
	m := newMockLedgerService()
	m.serverInfo = types.LedgerServerInfo{
		ServerState: "full", OpenLedgerSeq: 100, ClosedLedgerSeq: 99,
		HaveValidated: true, ValidatedLedgerSeq: 110, ValidatedLedgerCloseTime: rippleNow(),
	}
	ctx := ctxWith(types.ApiVersion1, m)
	require.Nil(t, conditionMet(types.NeedsCurrentLedger, ctx))
	m.serverInfo.ValidatedLedgerSeq++
	rpcErr := conditionMet(types.NeedsCurrentLedger, ctx)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcNO_CURRENT, rpcErr.Code)
}
