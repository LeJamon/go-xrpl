package handlers

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestChannelAuthorizeLoadSelectionFollowsSigningBoundary(t *testing.T) {
	ctx := &types.RpcContext{
		ApiVersion: types.ApiVersion1,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{
			Capabilities: types.RPCCapabilities{SigningEnabled: true},
		}),
	}

	_, rpcErr := (&ChannelAuthorizeMethod{}).Handle(ctx, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.ErrorString != "invalidParams" {
		t.Fatalf("error = %v, want invalidParams", rpcErr)
	}
	if ctx.LoadCost != uint32(resource.FeeHeavyBurdenRPC().Cost()) {
		t.Fatalf("load cost = %d, want heavy burden", ctx.LoadCost)
	}

	disabled := &types.RpcContext{
		ApiVersion: types.ApiVersion1,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{}),
	}
	_, rpcErr = (&ChannelAuthorizeMethod{}).Handle(disabled, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != rpcerrors.RpcNOT_SUPPORTED {
		t.Fatalf("disabled signing error = %v, want notSupported", rpcErr)
	}
	if disabled.LoadCost != 0 {
		t.Fatalf("disabled signing load cost = %d, want zero before load selection", disabled.LoadCost)
	}
}

func TestChannelVerifyLoadSelectionFollowsRequiredFields(t *testing.T) {
	missing := &types.RpcContext{ApiVersion: types.ApiVersion1}
	_, rpcErr := (&ChannelVerifyMethod{}).Handle(missing, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.ErrorString != "invalidParams" {
		t.Fatalf("missing-field error = %v, want invalidParams", rpcErr)
	}
	if missing.LoadCost != 0 {
		t.Fatalf("missing-field load cost = %d, want zero before load selection", missing.LoadCost)
	}

	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1}
	_, rpcErr = (&ChannelVerifyMethod{}).Handle(ctx, json.RawMessage(`{
		"public_key":"not-a-key",
		"channel_id":"0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF",
		"amount":"1",
		"signature":"AA"
	}`))
	if rpcErr == nil || rpcErr.Code != rpcerrors.RpcPUBLIC_MALFORMED {
		t.Fatalf("public-key error = %v, want publicMalformed", rpcErr)
	}
	if ctx.LoadCost != uint32(resource.FeeHeavyBurdenRPC().Cost()) {
		t.Fatalf("load cost = %d, want heavy burden", ctx.LoadCost)
	}
}
