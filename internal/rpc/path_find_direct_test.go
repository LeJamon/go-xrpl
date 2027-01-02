package rpc

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/stretchr/testify/require"
)

func TestPathFindDirectComputedPaths(t *testing.T) {
	src, dst := pathFindSessionAccount(1), pathFindSessionAccount(2)
	view := newPathFindSessionLedger()
	for _, account := range [][20]byte{src, dst} {
		pathFindSessionAddAccount(t, view, account)
	}
	pathFindSessionAddRippleState(t, view, src, dst, "USD", 0)
	destination := pathFindSessionAccountAddress(dst)
	params := `{"source_account":"` + pathFindSessionAccountAddress(src) + `","destination_account":"` + destination + `","destination_amount":{"currency":"USD","issuer":"` + destination + `","value":"7"}}`
	session, rpcErr := ParseAndCreateSession([]byte(params), "direct")
	require.Nil(t, rpcErr)
	check := func(event *PathFindEvent, want string) {
		t.Helper()
		raw, err := json.Marshal(event)
		require.NoError(t, err)
		var reply struct {
			Alternatives []struct {
				Computed json.RawMessage `json:"paths_computed"`
			} `json:"alternatives"`
		}
		require.NoError(t, json.Unmarshal(raw, &reply))
		require.Len(t, reply.Alternatives, 1)
		require.JSONEq(t, want, string(reply.Alternatives[0].Computed))
	}
	check(session.Execute(view, false), "[]")
	check(session.Execute(view, true), "[]")
	check(session.Status(), "[]")
	empty := session.CommitResult(&pathfinder.PathRequestResult{}, true)
	raw, err := json.Marshal(empty)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"alternatives":[]`)
	indirect := &pathfinder.PathRequestResult{Alternatives: []pathfinder.PathAlternative{{
		SourceAmount: tx.NewXRPAmount(100), PathsComputed: [][]payment.PathStep{{{Type: 16, Currency: "XRP"}}},
	}}}
	check(session.CommitResult(indirect, true), `[[{"type":16,"currency":"XRP"}]]`)
	check(session.Execute(view, true), "[]")
	check(session.Close(), "[]")
}
