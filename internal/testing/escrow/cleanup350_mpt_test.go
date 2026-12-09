package escrow_test

import (
	"fmt"
	"testing"
	"time"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/escrow"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestMPTEscrowCleanup350LargeLockedRate(t *testing.T) {
	const overflowAmount int64 = 200_000_000_000_000_000
	const controlAmount int64 = 186_000_000_000_000_000

	for _, cleanup340 := range []bool{false, true} {
		for _, cleanup350 := range []bool{false, true} {
			name := fmt.Sprintf("fixCleanup3_4_0=%v/fixCleanup3_5_0=%v", cleanup340, cleanup350)
			for _, amount := range []int64{overflowAmount, controlAmount} {
				received := map[bool]map[int64]int64{
					false: {overflowAmount: 198_019_801_980_198_020, controlAmount: 184_158_415_841_584_159},
					true:  {overflowAmount: 198_019_801_980_198_019, controlAmount: 184_158_415_841_584_158},
				}[cleanup340][amount]
				testMPTEscrowLargeLockedRate(t, name, amount, received, amount == overflowAmount && !cleanup340 && !cleanup350,
					map[string]bool{"MPTokensV2": false, "fixCleanup3_4_0": cleanup340, "fixCleanup3_5_0": cleanup350})
			}
		}
	}
}

func testMPTEscrowLargeLockedRate(t *testing.T, name string, amount, received int64, overflows bool, features map[string]bool) {
	t.Run(fmt.Sprintf("%s/amount=%d", name, amount), func(t *testing.T) {
		env := jtx.NewTestEnv(t)
		for feature, enabled := range features {
			if enabled {
				env.EnableFeature(feature)
			} else {
				env.DisableFeature(feature)
			}
		}
		env.Close()

		gw, alice, bob := jtx.NewAccount("gw"), jtx.NewAccount("alice"), jtx.NewAccount("bob")
		token := mpt.NewMPTTester(t, env, gw, mpt.MPTInit{Holders: []*jtx.Account{alice, bob}})
		token.Create(mpt.CreateOpts{
			Flags:       mpt.TfMPTCanEscrow | mpt.TfMPTCanTransfer,
			TransferFee: mpt.PtrUint16(1_000),
		})
		token.Authorize(mpt.AuthorizeOpts{Account: alice})
		token.Authorize(mpt.AuthorizeOpts{Account: bob})
		token.Pay(gw, alice, amount)
		env.Close()

		seq := env.Seq(alice)
		jtx.RequireTxSuccess(t, env.Submit(escrow.EscrowCreate(alice, bob, 0).
			MPTAmount(token.MPTAmount(amount)).
			FinishTime(env.Now().Add(time.Second)).
			CancelTime(env.Now().Add(500*time.Second)).
			Build()))
		env.Close()
		require.Equal(t, uint64(amount), token.HolderLockedAmount(alice))
		require.Equal(t, uint64(amount), token.IssuanceLockedAmount())

		result := env.Submit(escrow.EscrowFinish(bob, alice, seq).Build())
		token.RequireMPTokenAmount(alice, 0)
		if overflows {
			jtx.RequireTxFail(t, result, "tefEXCEPTION")
			require.True(t, env.LedgerEntryExists(keylet.Escrow(alice.ID, seq)))
			token.RequireMPTokenAmount(bob, 0)
			require.Equal(t, uint64(amount), token.HolderLockedAmount(alice))
			require.Equal(t, uint64(amount), token.IssuanceLockedAmount())
			return
		}

		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.False(t, env.LedgerEntryExists(keylet.Escrow(alice.ID, seq)))
		token.RequireMPTokenAmount(bob, received)
		xferFee := uint64(amount - received)
		expectedEscrow := xferFee
		if env.FeatureEnabled("fixTokenEscrowV1") {
			expectedEscrow = 0
		}
		require.Equal(t, expectedEscrow, token.HolderLockedAmount(alice))
		require.Equal(t, expectedEscrow, token.IssuanceLockedAmount())
	})
}
