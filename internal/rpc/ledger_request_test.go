package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type ledgerRequestMock struct {
	*mockLedgerService
	byHash             map[[32]byte]types.LedgerReader
	hashes             map[uint32][32]byte
	seqErr             error
	validatedLedgerAge time.Duration
}

func (m *ledgerRequestMock) GetLedgerByHash(h [32]byte) (types.LedgerReader, error) {
	if l, ok := m.byHash[h]; ok {
		return l, nil
	}
	return nil, svcerr.ErrLedgerNotFound
}

type ledgerRequestView struct {
	types.LedgerStateView
	seq    uint32
	hashes map[uint32][32]byte
	err    error
}

func (m *ledgerRequestMock) GetValidatedLedgerAge() time.Duration { return m.validatedLedgerAge }

func (m *ledgerRequestMock) GetLedgerViewByShortcut(_ context.Context, shortcut string) (types.LedgerStateView, types.LedgerReader, error) {
	if shortcut != "validated" {
		panic("ledger_request queried " + shortcut)
	}
	return &ledgerRequestView{seq: m.validatedLedgerIndex, hashes: m.hashes, err: m.seqErr}, nil, nil
}

func (v *ledgerRequestView) LedgerSeq() uint32 { return v.seq }

func (v *ledgerRequestView) HashOfSeqContext(_ context.Context, seq uint32) ([32]byte, bool, error) {
	hash, ok := v.hashes[seq]
	return hash, ok, v.err
}

func newLedgerRequestMock() *ledgerRequestMock {
	mock := &ledgerRequestMock{mockLedgerService: newMockLedgerService()}
	mock.serverInfo.HaveValidated = true
	mock.serverInfo.ValidatedLedgerSeq = mock.validatedLedgerIndex
	mock.serverInfo.ValidatedLedgerCloseTime = time.Now().Unix() - protocol.RippleEpochUnix
	return mock
}

func TestLedgerRequest_TracksLocallyCompletedLedger(t *testing.T) {
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	target := svc.GetClosedLedger()
	require.Equal(t, uint32(2), target.Sequence())
	hash := protocol.Hash256Hex(target.Hash())
	_, err = svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	svc.SetValidatedLedgerAgeClock(svc.GetValidatedLedger().CloseTime)
	services := types.NewServiceContainer(rpcadapter.NewLedgerServiceAdapter(svc))
	rpcadapter.BindStandaloneAcquisitions(t.Context(), services, svc.AcquireLocalLedger)
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(services),
	}
	for _, params := range []string{`{"ledger_hash":"` + hash + `"}`, `{"ledger_index":2}`} {
		services.FetchInfoClear()
		result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(params))
		require.Nil(t, rpcErr)
		require.Equal(t, uint32(2), result.(map[string]any)["ledger_index"])
		info, rpcErr := (&handlers.FetchInfoMethod{}).Handle(ctx, json.RawMessage(`{}`))
		require.Nil(t, rpcErr)
		require.Equal(t, map[string]any{"info": map[string]any{"2": map[string]any{
			"hash": hash, "complete": true, "timeouts": 0,
			"have_header": true, "have_state": true, "have_transactions": true,
		}}}, info)
	}
}

func TestLedgerRequest_RetainedFailureBeforeCacheFallback(t *testing.T) {
	hash := [32]byte{0x42}
	tracker := inbound.NewTrackerWithClock(nil)
	tracker.Track(inbound.NewGeneric(hash, 2, 0, nil))
	tracker.Remove(hash, false)
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 3
	mock.hashes = map[uint32][32]byte{2: hash}
	mock.byHash = map[[32]byte]types.LedgerReader{
		hash: &mockLedgerReader{seq: 2, hash: hash, closed: true},
	}
	request := rpcadapter.NewLedgerRequester(func(context.Context, *inbound.Ledger) (*ledger.Ledger, error) {
		t.Fatal("retained failure triggered a new lookup")
		return nil, nil
	}, func(h [32]byte, seq uint32, local inbound.LocalLookup) (*ledger.Ledger, map[string]any, error) {
		return tracker.RequestLocal(h, seq, nil, nil, local)
	})
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock, RequestLedger: request}),
	}
	failed := map[string]any{"hash": protocol.Hash256Hex(hash), "failed": true, "have_header": false, "timeouts": 0}
	for _, params := range []string{`{"ledger_hash":"` + protocol.Hash256Hex(hash) + `"}`, `{"ledger_index":2}`} {
		mock.standalone = false
		result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(params))
		require.Nil(t, rpcErr)
		require.Equal(t, failed, result)

		mock.standalone = true
		result, rpcErr = (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(params))
		require.Nil(t, rpcErr)
		require.Equal(t, uint32(2), result.(map[string]any)["ledger_index"])
		require.Equal(t, failed, tracker.RPCInfo()["2"])
	}
}

func TestLedgerRequest_ServesLocalLedgerByHash(t *testing.T) {
	var hash [32]byte
	hash[0], hash[31] = 0xAB, 0xCD
	lr := &mockLedgerReader{seq: 5, hash: hash, closed: true, validated: true, totalDrops: 99000000, closeTime: 776000030, closeFlags: 1}

	mock := newLedgerRequestMock()
	mock.byHash = map[[32]byte]types.LedgerReader{hash: lr}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_hash":"`+hex.EncodeToString(hash[:])+`"}`))
	require.Nil(t, rpcErr)

	resp, ok := result.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, uint32(5), resp["ledger_index"])
	ledger, ok := resp["ledger"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, strings.ToUpper(hex.EncodeToString(hash[:])), ledger["ledger_hash"])
	assert.Equal(t, "5", ledger["ledger_index"])
	assert.Equal(t, true, ledger["close_time_estimated"])
	for _, key := range []string{"accepted", "seqNum", "totalCoins"} {
		assert.NotContains(t, ledger, key)
	}
	assert.Equal(t, "2024-Aug-03 11:33:50.000000000 UTC", ledger["close_time_human"])
	assert.Equal(t, "2024-08-03T11:33:50Z", ledger["close_time_iso"])
	ctx.ApiVersion = types.ApiVersion2
	result, rpcErr = (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_hash":"`+hex.EncodeToString(hash[:])+`"}`))
	require.Nil(t, rpcErr)
	assert.Equal(t, uint32(5), result.(map[string]any)["ledger"].(map[string]any)["ledger_index"])
}

func TestLedgerRequest_ServesLocalLedgerByIndex(t *testing.T) {
	var hash [32]byte
	hash[0] = 0x11
	lr := &mockLedgerReader{seq: 1, hash: hash, closed: true, validated: true}

	mock := newLedgerRequestMock()
	mock.hashes = map[uint32][32]byte{1: hash}
	mock.byHash = map[[32]byte]types.LedgerReader{hash: lr}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_index": 1}`))
	require.Nil(t, rpcErr)

	resp, ok := result.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, uint32(1), resp["ledger_index"])
	ledger, ok := resp["ledger"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, ledger, "close_time_human")
	assert.NotContains(t, ledger, "close_time_iso")
}

// TestLedgerRequest_AcquiringTargetReturnsBareSnapshot covers rippled's common
// not-local path: when the target hash is known and its ledger is being
// fetched, rippled returns the bare acquisition snapshot as the result, with no
// error wrapper (RPCHelpers.cpp:1137-1138).
func TestLedgerRequest_AcquiringTargetReturnsBareSnapshot(t *testing.T) {
	var hash [32]byte
	hash[0] = 0x42
	hexHash := hex.EncodeToString(hash[:])

	acquiring := map[string]any{
		"hash":        strings.ToUpper(hexHash),
		"have_header": false,
		"peers":       1,
		"timeouts":    0,
	}
	var gotHash [32]byte
	mock := newLedgerRequestMock()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger: mock,
			RequestLedger: func(_ context.Context, h [32]byte, seq uint32) (types.LedgerReader, map[string]any, error) {
				gotHash = h
				return nil, acquiring, nil
			},
		}),
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_hash":"`+hexHash+`"}`))
	require.Nil(t, rpcErr)

	resp, ok := result.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, acquiring, resp, "target acquisition returns the bare snapshot")
	assert.Nil(t, resp["error"], "the bare snapshot must not carry an error field")
	assert.Equal(t, hash, gotHash, "the requested hash must be forwarded to the acquisition coordinator")
}

func TestLedgerRequest_AcceptsRippledZeroHashEncoding(t *testing.T) {
	var fullHash [32]byte
	fullHash[0] = 0x42
	fullHashText := hex.EncodeToString(fullHash[:])
	acquiring := map[string]any{"hash": strings.ToUpper(fullHashText), "have_header": false}

	for _, test := range []struct {
		name string
		hash string
		want [32]byte
	}{
		{name: "zero shorthand", hash: "0"},
		{name: "zero shorthand with embedded NUL", hash: "0\x00"},
		{name: "full hash with embedded NUL", hash: fullHashText + "\x00", want: fullHash},
	} {
		t.Run(test.name, func(t *testing.T) {
			mock := newLedgerRequestMock()
			var gotHash [32]byte
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleAdmin,
				ApiVersion: types.ApiVersion1,
				Services: types.NewTestServiceGraph(&types.ServiceContainer{
					Ledger: mock,
					RequestLedger: func(_ context.Context, hash [32]byte, _ uint32) (types.LedgerReader, map[string]any, error) {
						gotHash = hash
						return nil, acquiring, nil
					},
				}),
			}
			params, err := json.Marshal(map[string]string{"ledger_hash": test.hash})
			require.NoError(t, err)

			result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr)
			assert.Equal(t, acquiring, result)
			assert.Equal(t, test.want, gotHash)
		})
	}
}

func TestLedgerRequest_AcquiringReferenceReturnsLgrNotFound(t *testing.T) {
	var hash [32]byte
	hash[0] = 0x42
	hexHash := hex.EncodeToString(hash[:])

	acquiring := map[string]any{
		"hash":        strings.ToUpper(hexHash),
		"have_header": false,
		"peers":       1,
		"timeouts":    0,
	}
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 600
	mock.hashes = map[uint32][32]byte{256: hash}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger: mock,
			RequestLedger: func(_ context.Context, h [32]byte, seq uint32) (types.LedgerReader, map[string]any, error) {
				require.Equal(t, hash, h)
				require.Equal(t, uint32(256), seq)
				return nil, acquiring, nil
			},
		}),
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_index":1}`))
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	response := buildXrplResponseBody(map[string]any{"ripplerpc": "2.0"}, result, rpcErr, nil)
	require.NotContains(t, response, "result")
	require.Equal(t, map[string]any{
		"status":     "error",
		"error":      "lgrNotFound",
		"error_code": rpcerrors.RpcLGR_NOT_FOUND,
		"code":       rpcerrors.RpcLGR_NOT_FOUND,
		"message":    "acquiring ledger containing requested index",
		"acquiring":  acquiring,
	}, response["error"])
}

type ledgerRequestReference struct {
	*mockLedgerReader
	ancestor [32]byte
}

func TestLedgerRequest_CompletedReferenceReturnsSummaryUnderAcquiring(t *testing.T) {
	ref := &mockLedgerReader{seq: 256, hash: [32]byte{0x42}, closed: true}
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 600
	mock.hashes = map[uint32][32]byte{256: ref.hash}
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger: mock,
			RequestLedger: func(_ context.Context, hash [32]byte, seq uint32) (types.LedgerReader, map[string]any, error) {
				require.Equal(t, ref.hash, hash)
				require.Equal(t, ref.seq, seq)
				return ref, nil, nil
			},
		}),
	}
	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":1}`))
	require.Nil(t, result)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcLGR_NOT_FOUND, rpcErr.Code)
	require.Equal(t, "acquiring ledger containing requested index", rpcErr.Message)
	acquiring := rpcErr.Extra["acquiring"].(map[string]any)
	require.Equal(t, uint32(256), acquiring["ledger_index"])
	require.Equal(t, protocol.Hash256Hex(ref.hash), acquiring["ledger_hash"])
	require.NotContains(t, acquiring, "ledger")
}

func (r *ledgerRequestReference) HashOfSeqContext(_ context.Context, seq uint32) ([32]byte, bool, error) {
	return r.ancestor, seq == 1, nil
}

func TestLedgerRequest_UsesValidatedAncestorAcrossReference(t *testing.T) {
	ref, target, fork := [32]byte{0x11}, [32]byte{0x22}, [32]byte{0x33}
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 600
	mock.hashes = map[uint32][32]byte{256: ref}
	mock.byHash = map[[32]byte]types.LedgerReader{
		ref: &ledgerRequestReference{
			mockLedgerReader: &mockLedgerReader{seq: 256, hash: ref, closed: true},
			ancestor:         target,
		},
		target: &mockLedgerReader{seq: 1, hash: fork, closed: true},
	}
	ctx := &types.RpcContext{
		Context:    t.Context(),
		ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger: mock,
			RequestLedger: func(_ context.Context, h [32]byte, seq uint32) (types.LedgerReader, map[string]any, error) {
				require.Equal(t, target, h)
				require.Equal(t, uint32(1), seq)
				return nil, map[string]any{"have_header": false}, nil
			},
		}),
	}
	params := json.RawMessage(`{"ledger_index":1}`)
	method := &handlers.LedgerRequestMethod{}
	result, rpcErr := method.Handle(ctx, params)
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]any{"have_header": false}, result)

	mock.byHash[target] = &mockLedgerReader{seq: 1, hash: target, closed: true}
	result, rpcErr = method.Handle(ctx, params)
	require.Nil(t, rpcErr)
	ledger := result.(map[string]any)["ledger"].(map[string]any)
	require.Equal(t, protocol.Hash256Hex(target), ledger["ledger_hash"])
}

func TestLedgerRequest_SequenceReadFailure(t *testing.T) {
	mock := newLedgerRequestMock()
	mock.seqErr = context.Canceled
	ctx := &types.RpcContext{
		Context: context.Background(),
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Ledger: mock,
			RequestLedger: func(context.Context, [32]byte, uint32) (types.LedgerReader, map[string]any, error) {
				t.Fatal("unexpected acquisition after a failed read")
				return nil, nil, nil
			},
		}),
	}
	_, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":1}`))
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
}

func TestLedgerRequest_NotReadyWithoutSubsystem(t *testing.T) {
	var hash [32]byte
	hash[0] = 0x77
	mock := newLedgerRequestMock()
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}), // RequestLedger nil
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_hash":"`+hex.EncodeToString(hash[:])+`"}`))
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcNOT_READY, rpcErr.Code)
	assert.Equal(t, "findCreate failed to return an inbound ledger", rpcErr.Message)
}

func TestLedgerRequest_ValidatedLedgerFreshness(t *testing.T) {
	const staleAge = 121 * time.Second
	tests := []struct {
		name       string
		apiVersion int
		setup      func(*ledgerRequestMock)
		wantCode   int
		wantToken  string
		wantMsg    string
	}{
		{
			name:       "stale API v1",
			apiVersion: types.ApiVersion1,
			setup: func(mock *ledgerRequestMock) {
				mock.validatedLedgerAge = staleAge
			},
			wantCode:  rpcerrors.RpcNO_CURRENT,
			wantToken: "noCurrent",
			wantMsg:   "Current ledger is unavailable.",
		},
		{
			name:       "stale API v2",
			apiVersion: types.ApiVersion2,
			setup: func(mock *ledgerRequestMock) {
				mock.validatedLedgerAge = staleAge
			},
			wantCode:  rpcerrors.RpcNOT_SYNCED,
			wantToken: "notSynced",
			wantMsg:   "Not synced to the network.",
		},
		{
			name:       "missing validated ledger",
			apiVersion: types.ApiVersion2,
			setup: func(mock *ledgerRequestMock) {
				mock.validatedLedgerAge = 14 * 24 * time.Hour
			},
			wantCode:  rpcerrors.RpcNOT_SYNCED,
			wantToken: "notSynced",
			wantMsg:   "Not synced to the network.",
		},
		{
			name:       "zero validated sequence",
			apiVersion: types.ApiVersion1,
			setup: func(mock *ledgerRequestMock) {
				mock.validatedLedgerIndex = 0
			},
			wantCode:  rpcerrors.RpcNO_CURRENT,
			wantToken: "noCurrent",
			wantMsg:   "Current ledger is unavailable.",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newLedgerRequestMock()
			test.setup(mock)
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleAdmin,
				ApiVersion: test.apiVersion,
				Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
			}

			result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
				json.RawMessage(`{"ledger_index":1}`))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.wantCode, rpcErr.Code)
			assert.Equal(t, test.wantToken, rpcErr.ErrorString)
			assert.Equal(t, test.wantMsg, rpcErr.Message)
		})
	}
}

func TestLedgerRequest_ValidatedLedgerAgeBoundary(t *testing.T) {
	mock := newLedgerRequestMock()
	mock.serverInfo.ValidatedLedgerCloseTime = time.Now().Unix() - protocol.RippleEpochUnix - 121
	mock.validatedLedgerAge = 120 * time.Second
	hash := [32]byte{0x11}
	mock.hashes = map[uint32][32]byte{1: hash}
	mock.byHash = map[[32]byte]types.LedgerReader{hash: &mockLedgerReader{seq: 1, hash: hash, closed: true, validated: true}}
	ctx := &types.RpcContext{
		Context:  context.Background(),
		Role:     types.RoleAdmin,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}
	method := &handlers.LedgerRequestMethod{}
	params := json.RawMessage(`{"ledger_index":1}`)
	for _, version := range []int{types.ApiVersion1, types.ApiVersion2} {
		ctx.ApiVersion = version
		result, rpcErr := method.Handle(ctx, params)
		require.Nil(t, rpcErr, "API v%d at 120 seconds", version)
		require.NotNil(t, result)
	}
	mock.validatedLedgerAge += time.Second
	for _, version := range []int{types.ApiVersion1, types.ApiVersion2} {
		ctx.ApiVersion = version
		result, rpcErr := method.Handle(ctx, params)
		require.Nil(t, result)
		require.NotNil(t, rpcErr)
		if version == types.ApiVersion1 {
			assert.Equal(t, rpcerrors.RpcNO_CURRENT, rpcErr.Code)
		} else {
			assert.Equal(t, rpcerrors.RpcNOT_SYNCED, rpcErr.Code)
		}
	}
}

func TestLedgerRequest_HashDoesNotRequireFreshValidatedLedger(t *testing.T) {
	var hash [32]byte
	hash[0] = 0xAB
	mock := newLedgerRequestMock()
	mock.validatedLedgerAge = 121 * time.Second
	mock.byHash = map[[32]byte]types.LedgerReader{
		hash: &mockLedgerReader{seq: 1, hash: hash, closed: true, validated: true},
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_hash":"`+hex.EncodeToString(hash[:])+`"}`))
	require.Nil(t, rpcErr)
	assert.NotNil(t, result)
}

func TestLedgerRequest_IndexTypePrecedesFreshness(t *testing.T) {
	mock := newLedgerRequestMock()
	mock.validatedLedgerAge = 121 * time.Second
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	for _, test := range []struct {
		params  string
		code    int
		message string
	}{
		{`{"ledger_index":"1"}`, rpcerrors.RpcINVALID_PARAMS, "Invalid field 'ledger_index', not number."},
		{`{"ledger_index":0}`, rpcerrors.RpcNOT_SYNCED, "Not synced to the network."},
		{`{"ledger_index":2147483648}`, rpcerrors.RpcNOT_SYNCED, "Not synced to the network."},
	} {
		result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(test.params))
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, test.code, rpcErr.Code)
		assert.Equal(t, test.message, rpcErr.Message)
	}
}

func TestLedgerRequest_IndexSignedConversion(t *testing.T) {
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 10
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	for _, test := range []struct {
		name      string
		params    string
		wantCode  int
		wantToken string
		wantMsg   string
	}{
		{
			name:      "signed int maximum is bounded normally",
			params:    `{"ledger_index":2147483647}`,
			wantCode:  rpcerrors.RpcINVALID_PARAMS,
			wantToken: "invalidParams",
			wantMsg:   "Ledger index too large",
		},
		{
			name:      "unsigned value above signed range is internal",
			params:    `{"ledger_index":2147483648}`,
			wantCode:  rpcerrors.RpcINTERNAL,
			wantToken: "internal",
			wantMsg:   "Internal error.",
		},
		{
			name:      "unsigned maximum is internal",
			params:    `{"ledger_index":4294967295}`,
			wantCode:  rpcerrors.RpcINTERNAL,
			wantToken: "internal",
			wantMsg:   "Internal error.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(test.params))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.wantCode, rpcErr.Code)
			assert.Equal(t, test.wantToken, rpcErr.ErrorString)
			assert.Equal(t, test.wantCode == rpcerrors.RpcINTERNAL, rpcErr.IsHandlerException())
			assert.Equal(t, test.wantMsg, rpcErr.Message)
		})
	}
}

func TestLedgerRequest_NegativeSignedIndexWrapsBeforeBounds(t *testing.T) {
	const wrapped = uint32(1 << 31)
	var hash [32]byte
	hash[0] = 0x11
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 3_000_000_000
	mock.hashes = map[uint32][32]byte{wrapped: hash}
	mock.byHash = map[[32]byte]types.LedgerReader{
		hash: &mockLedgerReader{seq: wrapped, hash: hash, closed: true, validated: true},
	}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}

	result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx,
		json.RawMessage(`{"ledger_index":-2147483648}`))
	require.Nil(t, rpcErr)
	response, ok := result.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, wrapped, response["ledger_index"])
}

func TestLedgerRequest_SelectorErrorsMatchRippled(t *testing.T) {
	mock := newLedgerRequestMock()
	mock.validatedLedgerIndex = 10
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleAdmin,
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock}),
	}
	const exactlyOne = "Exactly one of 'ledger_hash' or 'ledger_index' can be specified."
	tests := []struct {
		name    string
		params  string
		message string
	}{
		{"none", `{}`, exactlyOne},
		{"both", `{"ledger_index":1,"ledger_hash":"` + strings.Repeat("0", 64) + `"}`, exactlyOne},
		{"empty hash and index", `{"ledger_index":1,"ledger_hash":""}`, exactlyOne},
		{"empty hash", `{"ledger_hash":""}`, "Invalid field 'ledger_hash', not hex string."},
		{"short hash", `{"ledger_hash":"x"}`, "Invalid field 'ledger_hash', not hex string."},
		{"numeric hash", `{"ledger_hash":5}`, "Invalid field 'ledger_hash', not hex string."},
		{"string index", `{"ledger_index":"1"}`, "Invalid field 'ledger_index', not number."},
		{"null index", `{"ledger_index":null}`, "Invalid field 'ledger_index', not number."},
		{"below signed minimum", `{"ledger_index":-2147483649}`, "Invalid parameters."},
		{"above unsigned maximum", `{"ledger_index":4294967296}`, "Invalid parameters."},
		{"negative index", `{"ledger_index":-1}`, "Ledger index too large"},
		{"zero index", `{"ledger_index":0}`, "Ledger index too small"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, rpcErr := (&handlers.LedgerRequestMethod{}).Handle(ctx, json.RawMessage(test.params))
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, test.message, rpcErr.Message)
		})
	}
}
