package handlers

import (
	"encoding/json"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// PingMethod handles the ping RPC method
type PingMethod struct{ baseHandler }

func (m *PingMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	response := map[string]any{}

	// Add role info based on RPC context (matches rippled Ping.cpp)
	if ctx != nil {
		switch ctx.Role {
		case types.RoleAdmin:
			response["role"] = "admin"
		case types.RoleIdentified, types.RoleProxy:
			if ctx.Role == types.RoleIdentified {
				response["role"] = "identified"
				response["username"] = ctx.GatewayUser
			} else {
				response["role"] = "proxied"
			}
			if ctx.ForwardedFor != "" {
				response["ip"] = ctx.ForwardedFor
			}
		default:
			// Guest/User don't get role info in response
		}
	}

	return response, nil
}
