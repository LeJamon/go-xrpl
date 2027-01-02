package rpc

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/stretchr/testify/require"
)

func TestPathFindStreamStepFields(t *testing.T) {
	peer := pathFindSessionAccountAddress(pathFindSessionAccount(1))
	account := payment.PathStep{Type: int(payment.PathTypeAccount), Account: peer}
	book := payment.PathStep{Type: int(payment.PathTypeCurrency | payment.PathTypeIssuer), Currency: "USD", Issuer: peer}
	native := payment.PathStep{Type: int(payment.PathTypeCurrency), Currency: "XRP"}
	token := payment.PathStep{Type: int(payment.PathTypeMPT), MPTIssuanceID: "000000010101010101010101010101010101010101010101"}
	session := &PathFindSession{dstAmount: tx.NewXRPAmount(100)}
	result := &pathfinder.PathRequestResult{Alternatives: []pathfinder.PathAlternative{{
		SourceAmount:  tx.NewXRPAmount(200),
		PathsComputed: [][]payment.PathStep{{account}, {native, account, book}, {token}},
	}}}
	check := func(event *PathFindEvent) {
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
		require.JSONEq(t, `[
 [{"type":1,"account":"`+peer+`"}],
 [{"type":16,"currency":"XRP"},{"type":1,"account":"`+peer+`"},{"type":48,"currency":"USD","issuer":"`+peer+`"}],
 [{"type":64,"mpt_issuance_id":"`+token.MPTIssuanceID+`"}]
 ]`, string(reply.Alternatives[0].Computed))
	}
	check(session.CommitResult(result, false))
	check(session.CommitResult(result, true))
	check(session.Status())
	check(session.CommitResult(result, true))
	check(session.Close())
}
