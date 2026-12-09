package check_test

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	checkbuilder "github.com/LeJamon/go-xrpl/internal/testing/check"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestCheckCreate_ExpiredDeferredOnRetryPass(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			env.Fund(alice, bob)
			env.Close()

			seq, balance := env.Seq(alice), env.Balance(alice)
			create := checkbuilder.CheckCreate(alice, bob, tx.NewXRPAmount(10_000_000)).Expiration(env.NowRipple()).Build()
			var flags tx.ApplyFlags
			if retry {
				flags = tx.TapRETRY
			}
			result := env.SubmitWithFlags(create, flags)

			require.Equal(t, jtx.TecEXPIRED, result.Code)
			require.Equal(t, !retry, result.Applied)
			if retry {
				require.Equal(t, seq, env.Seq(alice))
				require.Equal(t, balance, env.Balance(alice))
			} else {
				require.Equal(t, seq+1, env.Seq(alice))
				require.Equal(t, balance-env.BaseFee(), env.Balance(alice))
			}
			require.Equal(t, uint32(0), env.OwnerCount(alice))
		})
	}
}
