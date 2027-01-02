package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type majorityHistoryLedger struct {
	*mockFeatureLedger
	table *amendment.Table
}

func (l *majorityHistoryLedger) Table() *amendment.Table { return l.table }
func (*majorityHistoryLedger) GetClosedLedgerView() (types.LedgerStateView, error) {
	panic("feature consulted the unvalidated closed ledger")
}

func (l *majorityHistoryLedger) SetAmendmentVoteIf(_ context.Context, id [32]byte, vetoed bool, eligible func() bool) error {
	if eligible() {
		if vetoed {
			l.table.Veto(id)
		} else {
			l.table.UpVote(id)
		}
	}
	return nil
}

func TestFeatureRetainsFormerMajority(t *testing.T) {
	registry, err := handlers.BuildRegistry()
	require.NoError(t, err)
	id := amendment.FeatureMPTokensV2
	hash := protocol.Hash256Hex(id)
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ledger := &majorityHistoryLedger{
				mockFeatureLedger: &mockFeatureLedger{mockLedgerService: newMockLedgerService()},
				table:             amendment.NewTable(),
			}
			services := types.NewServiceContainer(ledger)
			services.BetaRPCAPI = version == 3
			srv := &Server{registry: registry, timeout: time.Second, services: types.NewTestServiceGraph(services)}
			query := func(selector ...string) map[string]any {
				t.Helper()
				param := ""
				if len(selector) > 0 {
					param = fmt.Sprintf(`,"feature":%q`, selector[0])
				}
				response := postJSON(t, srv, fmt.Sprintf(`{"method":"feature","params":[{"api_version":%d%s}]}`, version, param))
				require.Equal(t, 200, response.Code)
				return decodeEnvelope(t, response.Body.Bytes())
			}
			for i, majority := range []uint32{700_000_000, 0, 702_000_000} {
				seq := uint32(257 + 256*i)
				majorities := make(map[[32]byte]uint32)
				sle := &pseudo.AmendmentsSLE{}
				listed := map[string]any{"enabled": false, "supported": false}
				if majority != 0 {
					majorities[id] = majority
					sle.Majorities = []pseudo.MajorityEntry{{Amendment: id, CloseTime: majority}}
					listed["majority"] = float64(majority)
				}
				data, err := pseudo.SerializeAmendmentsSLE(sle)
				require.NoError(t, err)
				ledger.view = &stubAmendmentsView{amendmentsData: data}
				ledger.closedLedgerIndex, ledger.validatedLedgerIndex = seq+256, seq
				require.True(t, ledger.table.NeedValidatedLedger(seq))
				ledger.table.DoValidatedLedger(seq, nil, majorities)
				expected, warned := ledger.table.FirstUnsupportedExpected()
				require.Equal(t, majority != 0, warned)
				if warned {
					require.Equal(t, majority+14*24*60*60, expected)
				}
				features := query()["features"].(map[string]any)
				require.Equal(t, len(amendment.SupportedFeatures())+1, len(features))
				require.Equal(t, listed, features[hash])
				single := query(hash)
				require.Equal(t, single, query(""))
				require.Equal(t, map[string]any{"enabled": false, "supported": false}, single[hash])
				if majority != 0 {
					require.Equal(t, float64(majority), single["majority"])
				} else {
					require.NotContains(t, single, "majority")
					ledger.table.SetLastVote(&amendment.LastVote{
						TrustedValidations: 5, Threshold: 4, Votes: map[[32]byte]int{id: 3},
					})
					admin := &types.RpcContext{
						Context: t.Context(), Services: srv.services, Role: types.RoleAdmin, ApiVersion: version,
					}
					reply, rpcErr := (&handlers.FeatureMethod{}).Handle(admin, json.RawMessage(`{"feature":"","vetoed":false}`))
					require.Nil(t, rpcErr)
					require.True(t, ledger.table.IsUpVoted(id))
					require.Equal(t, map[string]any{hash: map[string]any{
						"enabled": false, "supported": false, "vetoed": false,
						"count": 3, "validations": 5, "threshold": 4,
					}}, reply)
					require.Equal(t, single, query(hash))
				}
				missing := query("MPTokensV2")
				require.Equal(t, "badFeature", missing["error"])
				require.Equal(t, float64(40), missing["error_code"])
			}
		})
	}
}
