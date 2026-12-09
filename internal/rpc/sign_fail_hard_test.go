package rpc

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// A non-boolean fail_hard is rejected first, without the deprecation notice.
func TestSigningMethodsRejectNonBooleanFailHard(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Role: types.RoleAdmin, Services: newSubmitTestServices(mock)}
	want := map[string]any{
		"error":         "invalidParams",
		"error_code":    rpcerrors.RpcINVALID_PARAMS,
		"error_message": "Invalid field 'fail_hard', not boolean.",
	}
	for _, method := range []struct {
		name   string
		handle func(*types.RpcContext, json.RawMessage) (any, *rpcerrors.RpcError)
	}{
		{"sign", (&handlers.SignMethod{}).Handle},
		{"sign_for", (&handlers.SignForMethod{}).Handle},
		{"submit_multisigned", (&handlers.SubmitMultisignedMethod{}).Handle},
	} {
		for _, failHard := range []string{`"false"`, `1`, `null`} {
			t.Run(method.name+"/"+failHard, func(t *testing.T) {
				result, rpcErr := method.handle(ctx, json.RawMessage(`{"fail_hard":`+failHard+`,"tx_json":{}}`))
				require.Nil(t, result)
				require.NotNil(t, rpcErr)
				require.Equal(t, want, rpcErr.ResponseFields())
			})
		}
	}
	require.Zero(t, mock.submitCalls)
}
