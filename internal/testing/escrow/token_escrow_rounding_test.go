package escrow_test

import (
	"fmt"
	"testing"
	"time"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/escrow"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func newIOURoundingEnv(t *testing.T, largeMantissa bool) (env *jtx.TestEnv, gw, alice, bob *jtx.Account) {
	t.Helper()
	env = jtx.NewTestEnv(t)
	env.EnableFeature("TokenEscrow")
	if !largeMantissa {
		for _, feature := range []string{"SingleAssetVault", "LendingProtocol", "MPTokensV2"} {
			env.DisableFeature(feature)
		}
	}
	gw, alice, bob = jtx.NewAccount("gateway"), jtx.NewAccount("alice"), jtx.NewAccount("bob")
	fund5000(env, gw, alice, bob)
	jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(gw).AllowTrustLineLocking().Build()))
	env.Close()
	env.Trust(alice, usd(9_000_000_000_000_000, gw))
	env.Trust(bob, usd(9_000_000_000_000_000, gw))
	env.Close()
	return env, gw, alice, bob
}

func TestIOUEscrow_CreatePrecisionLossBoundary(t *testing.T) {
	tests := []struct {
		mantissa int64
		want     string
	}{
		{mantissa: 1_500_000_000_000_000, want: "tesSUCCESS"},
		{mantissa: 1_999_800_000_000_000, want: "tecPRECISION_LOSS"},
		{mantissa: 1_999_800_019_997_999, want: "tecPRECISION_LOSS"},
		{mantissa: 1_999_800_019_998_000, want: "tesSUCCESS"},
		{mantissa: 8_999_100_089_990_997, want: "tesSUCCESS"},
	}
	for _, largeMantissa := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("largeMantissa=%t/amount=%de-15", largeMantissa, tt.mantissa), func(t *testing.T) {
				env, gw, alice, bob := newIOURoundingEnv(t, largeMantissa)
				jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, alice, usd(1_000_000_000_000_000, gw)).Build()))
				env.Close()

				sequence := env.Seq(alice)
				result := env.Submit(escrow.EscrowCreate(alice, bob, 0).
					IOUAmount(tx.NewIssuedAmount(tt.mantissa, -15, "USD", gw.Address)).
					FinishTime(env.Now().Add(time.Second)).Build())
				env.Close()

				require.Equal(t, tt.want, result.Code)
				require.Equal(t, sequence+1, env.Seq(alice))
				require.Equal(t, tt.want == "tesSUCCESS", env.LedgerEntryExists(keylet.Escrow(alice.ID, sequence)))
			})
		}
	}
}
