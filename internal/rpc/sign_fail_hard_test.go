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
		for _, failHard := range []string{`"false"`, `1`, `null`, `[]`, `{}`} {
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

type multisignedSubmitRecorder struct {
	*mockLedgerServiceSubmit
	failHard bool
}

func (m *multisignedSubmitRecorder) SubmitTransactionFailHard(txJSON []byte, blob string) (*types.SubmitResult, error) {
	m.failHard = true
	return m.SubmitTransaction(txJSON, blob)
}

func TestSubmitMultisignedUsesExactFailHardField(t *testing.T) {
	txJSON, err := json.Marshal(validMultisignedTxJSON(t))
	require.NoError(t, err)
	for _, tc := range []struct {
		fields string
		want   bool
	}{
		{`"FAIL_HARD":true`, false},
		{`"FAIL_HARD":"ignored"`, false},
		{`"fail_hard":true,"FAIL_HARD":false`, true},
		{`"fail_hard":false,"FAIL_HARD":true`, false},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			mock := &multisignedSubmitRecorder{mockLedgerServiceSubmit: newMockLedgerServiceSubmit()}
			ctx := &types.RpcContext{ApiVersion: types.ApiVersion1, Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})}
			params := json.RawMessage(`{` + tc.fields + `,"tx_json":` + string(txJSON) + `}`)
			_, rpcErr := (&handlers.SubmitMultisignedMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr)
			require.Equal(t, 1, mock.submitCalls)
			require.Equal(t, tc.want, mock.failHard)
		})
	}
}
