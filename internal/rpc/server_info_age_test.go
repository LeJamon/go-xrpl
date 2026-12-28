package rpc

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
)

type signTimeAgedLedger struct {
	*mockLedgerServiceServerInfo
	age time.Duration
}

func (l *signTimeAgedLedger) GetValidatedLedgerAge() time.Duration { return l.age }

func TestServerInfoValidatedLedgerAgeFollowsSignTime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		signAge    time.Duration
		closedFrom time.Duration
		want       int64
	}{
		{"close time rounded into the future", 3 * time.Second, -5 * time.Second, 3},
		{"close time rounded down", 3 * time.Second, 13 * time.Second, 3},
		{"stalled for an hour", time.Hour, time.Hour + 5*time.Second, 3600},
		{"just under the threshold", 999_999 * time.Second, 30 * time.Second, 999_999},
		{"at the threshold", 1_000_000 * time.Second, 30 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &signTimeAgedLedger{newMockLedgerServiceServerInfo(), tc.signAge}
			ledger.serverInfo.ValidatedLedgerSeq = 5
			ledger.serverInfo.ValidatedLedgerCloseTime = protocol.RippleSeconds(time.Now().Add(-tc.closedFrom))
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: ledger}),
			}
			validated := callServerStatus(t, ctx, true)["validated_ledger"].(map[string]any)
			if got := validated["age"]; got != tc.want {
				t.Errorf("validated_ledger.age = %v, want %d", got, tc.want)
			}
		})
	}
}
