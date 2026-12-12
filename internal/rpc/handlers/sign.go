package handlers

import (
	"encoding/json"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// SignMethod handles the sign RPC method
type SignMethod struct{ baseHandler }

func (m *SignMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (result any, rpcErr *rpcerrors.RpcError) {
	if rpcErr := rejectDisabledSigning(ctx); rpcErr != nil {
		return nil, rpcErr
	}
	setLoadHeavy(ctx)
	fields, rpcErr := rawJSONFields(params)
	if rpcErr != nil {
		return addSigningDeprecation(nil, rpcErr)
	}
	if _, rpcErr := parseSubmitFailHard(fields["fail_hard"]); rpcErr != nil {
		return nil, rpcErr
	}
	defer func() {
		result, rpcErr = addSigningDeprecation(result, rpcErr)
	}()

	signed, rpcErr := signTransactionJSON(ctx, params, fields)
	if rpcErr != nil {
		return nil, rpcErr
	}

	return formatSignResult(*signed, ctx.ApiVersion), nil
}

func (m *SignMethod) RequiredRole() types.Role {
	return types.RoleUser // Signing requires user privileges
}
