// Package amm_test contains tests for AMM delete transactions.
// Reference: rippled/src/test/app/AMM_test.cpp - AMMDelete related tests
package amm_test

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/ticket"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// TestAMMDelete tests AMM deletion scenarios.
// Reference: rippled AMM_test.cpp ammDelete tests
func TestAMMDelete(t *testing.T) {
	// Delete after withdrawAll
	// Reference: amm.ammDelete(alice, ter(terNO_AMM)) - trying to delete already deleted AMM
	t.Run("DeleteAlreadyDeletedAMM", func(t *testing.T) {
		env := setupAMM(t)

		// Withdraw all to delete AMM
		withdrawTx := amm.AMMWithdraw(env.Alice, amm.XRP(), env.USD).
			WithdrawAll().
			Build()
		result := env.Submit(withdrawTx)
		if !result.Success {
			t.Fatalf("Withdraw all should succeed: %s", result.Code)
		}
		env.Close()

		// Try to delete an already deleted AMM
		deleteTx := amm.AMMDelete(env.Alice, amm.XRP(), env.USD).Build()
		result = env.Submit(deleteTx)
		amm.ExpectTER(t, result, ter.TerNO_AMM.String())
	})

	// Delete non-existent AMM
	t.Run("DeleteNonExistentAMM", func(t *testing.T) {
		env := amm.NewAMMTestEnv(t)
		env.Fund()
		env.Close()

		// Try to delete AMM that was never created
		deleteTx := amm.AMMDelete(env.Alice, env.USD, env.GBP).Build()
		result := env.Submit(deleteTx)
		amm.ExpectTER(t, result, ter.TerNO_AMM.String())
	})

	// Delete AMM that still has LP tokens (should fail)
	// Reference: AMMDelete can only delete empty AMMs or those with too many trustlines
	t.Run("DeleteAMMWithLPTokens", func(t *testing.T) {
		env := setupAMM(t)

		// Try to delete AMM that still has LP tokens
		deleteTx := amm.AMMDelete(env.Carol, amm.XRP(), env.USD).Build()
		result := env.Submit(deleteTx)

		amm.ExpectTER(t, result, "tecAMM_NOT_EMPTY")
	})

	// Invalid flags for AMMDelete
	t.Run("InvalidFlags", func(t *testing.T) {
		env := setupAMM(t)

		deleteTx := amm.AMMDelete(env.Alice, amm.XRP(), env.USD).
			Flags(amm.TfWithdrawAll). // Invalid flag for delete
			Build()
		result := env.Submit(deleteTx)
		amm.ExpectTER(t, result, ter.TemINVALID_FLAG.String())
	})
}

// TestAMMDeleteAfterWithdraw tests delete after withdrawal scenarios.
// Reference: rippled - withdrawing all tokens and then verifying AMM can be deleted
func TestAMMDeleteAfterWithdraw(t *testing.T) {
	// After all LP tokens are withdrawn, AMM should be automatically deleted
	// Calling AMMDelete on it should return terNO_AMM
	t.Run("DeleteAfterFullWithdrawal", func(t *testing.T) {
		env := setupAMM(t)

		// Withdraw all tokens - this should delete the AMM
		withdrawTx := amm.AMMWithdraw(env.Alice, amm.XRP(), env.USD).
			WithdrawAll().
			Build()
		result := env.Submit(withdrawTx)
		if !result.Success {
			t.Fatalf("Withdraw all should succeed: %s", result.Code)
		}
		env.Close()

		// AMM should no longer exist
		// Any operation on it should return terNO_AMM
		depositTx := amm.AMMDeposit(env.Carol, amm.XRP(), env.USD).
			Amount(amm.XRPAmount(100)).
			SingleAsset().
			Build()
		result = env.Submit(depositTx)
		amm.ExpectTER(t, result, ter.TerNO_AMM.String())

		t.Log("AMM correctly deleted after full withdrawal")
	})
}

// TestAutoDeleteAMM tests auto-deletion behavior with many trust lines.
// In rippled, maxDeletableAMMTrustLines = 512. When an AMM has more trust
// lines than this limit, withdrawAll puts the AMM in an empty state rather
// than fully deleting it, because the trust lines cannot all be deleted in
// one transaction. Operations on the empty AMM fail with tecAMM_EMPTY,
// except deposit with tfTwoAssetIfEmpty which re-seeds the pool.
// Reference: rippled AMM_test.cpp testAutoDelete
func TestAutoDeleteAMM(t *testing.T) {
	// First block: AMM with maxDeletableAMMTrustLines + 10 trust lines.
	// After withdrawAll, AMM is in empty state (not fully deleted).
	// Operations fail with tecAMM_EMPTY. Deposit with tfTwoAssetIfEmpty re-seeds.
	// Then withdrawAll again fully deletes the AMM.
	// Reference: rippled AMM_test.cpp testAutoDelete first block
	t.Run("EmptyState_OperationsFail", func(t *testing.T) {
		if testing.Short() {
			t.Skip("Skipping: creates 522 accounts (slow)")
		}

		const maxDeletable = 512
		const numAccounts = maxDeletable + 10 // 522

		env := amm.NewAMMTestEnv(t)
		// Fund gw and alice with enough XRP and USD
		env.FundWithIOUs(10000, 0)
		env.Close()

		// GW creates AMM with XRP(10000) and USD(10000)
		createTx := amm.AMMCreate(env.GW, amm.XRPAmount(10000), amm.IOUAmount(env.GW, "USD", 10000)).Build()
		result := env.Submit(createTx)
		if !result.Success {
			t.Fatalf("Failed to create AMM: %s", result.Code)
		}
		env.Close()

		// Get LP token issue info for trust line creation
		xrpAsset := amm.XRP()
		usdAsset := env.USD
		pool := env.ReadAMMAccount(xrpAsset, usdAsset)
		require.NotNil(t, pool)
		require.NotZero(t, env.TrustLineFlags(pool, env.GW, "USD")&state.LsfAMMNode)

		// Create numAccounts accounts, each with an LP token trust line
		for i := range numAccounts {
			a := jtx.NewAccount(fmt.Sprintf("lp%d", i))
			env.FundAmount(a, uint64(jtx.XRP(1000)))
			env.Close()

			// Create trust line for LP tokens
			lptAmount := amm.LPTokenAmount(env, xrpAsset, usdAsset, 10000)
			trustTx := trustset.TrustSet(a, lptAmount).Build()
			result := env.Submit(trustTx)
			if !result.Success {
				t.Fatalf("Failed to create trust line for account %d: %s", i, result.Code)
			}
			env.Close()
		}

		// GW withdraws all — AMM goes to empty state (too many trust lines)
		withdrawTx := amm.AMMWithdraw(env.GW, xrpAsset, usdAsset).
			WithdrawAll().
			Build()
		result = env.Submit(withdrawTx)
		if !result.Success {
			t.Fatalf("WithdrawAll should succeed: %s", result.Code)
		}
		env.Close()

		// AMM should still exist (in empty state)
		ammData := env.ReadAMMData(xrpAsset, usdAsset)
		if ammData == nil {
			t.Fatal("AMM should still exist in empty state")
		}

		// Bid should fail with tecAMM_EMPTY
		bidTx := amm.AMMBid(env.Alice, xrpAsset, usdAsset).
			BidMin(amm.LPTokenAmount(env, xrpAsset, usdAsset, 1000)).
			Build()
		result = env.Submit(bidTx)
		amm.ExpectTER(t, result, ter.TecAMM_EMPTY.String())

		// Vote should fail with tecAMM_EMPTY
		voteTx := amm.AMMVote(env.Alice, xrpAsset, usdAsset, 100).Build()
		result = env.Submit(voteTx)
		amm.ExpectTER(t, result, ter.TecAMM_EMPTY.String())

		// Withdraw should fail with tecAMM_EMPTY
		withdrawTx2 := amm.AMMWithdraw(env.Alice, xrpAsset, usdAsset).
			LPTokenIn(amm.LPTokenAmount(env, xrpAsset, usdAsset, 100)).
			LPToken().
			Build()
		result = env.Submit(withdrawTx2)
		amm.ExpectTER(t, result, ter.TecAMM_EMPTY.String())

		// Regular deposit should fail with tecAMM_EMPTY
		depositTx := amm.AMMDeposit(env.Alice, xrpAsset, usdAsset).
			Amount(amm.IOUAmount(env.GW, "USD", 100)).
			SingleAsset().
			Build()
		result = env.Submit(depositTx)
		amm.ExpectTER(t, result, ter.TecAMM_EMPTY.String())

		require.False(t, env.TrustLineExists(pool, env.GW, "USD"))
		env.Trust(env.Alice, env.GW, "USD", 0)
		env.Close()

		// A full issuer directory puts the new pool line on page 1 only
		// if the pool is credited before Alice's emptied line is removed.
		issuerDir := keylet.OwnerDir(env.GW.ID)
		raw, err := env.LedgerEntry(issuerDir)
		require.NoError(t, err)
		dir, err := state.ParseDirectoryNode(raw)
		require.NoError(t, err)
		require.Zero(t, dir.IndexNext)
		require.Less(t, len(dir.Indexes), 32)
		jtx.RequireTxSuccess(t, env.Submit(ticket.TicketCreate(env.GW, uint32(32-len(dir.Indexes))).Build()))
		env.Close()

		depositEmpty := amm.AMMDeposit(env.Alice, xrpAsset, usdAsset).
			Amount(amm.XRPAmount(10000)).
			Amount2(amm.IOUAmount(env.GW, "USD", 10000)).
			TwoAssetIfEmpty().TradingFee(1000).
			Build()
		result = env.Submit(depositEmpty)
		if !result.Success {
			t.Fatalf("Deposit with tfTwoAssetIfEmpty should succeed: %s", result.Code)
		}
		env.Close()

		require.True(t, env.TrustLineExists(pool, env.GW, "USD"))
		require.Zero(t, env.TrustLineFlags(pool, env.GW, "USD")&state.LsfAMMNode)
		require.False(t, env.TrustLineExists(env.Alice, env.GW, "USD"))
		require.True(t, env.LedgerEntryExists(keylet.DirPage(issuerDir.Key, 1)))

		// Alice withdraws all — now AMM should be fully deleted (fewer trust lines)
		withdrawAll2 := amm.AMMWithdraw(env.Alice, xrpAsset, usdAsset).
			WithdrawAll().
			Build()
		result = env.Submit(withdrawAll2)
		if !result.Success {
			t.Fatalf("Second withdrawAll should succeed: %s", result.Code)
		}
		env.Close()

		// AMM should no longer exist
		ammData = env.ReadAMMData(xrpAsset, usdAsset)
		if ammData != nil {
			t.Fatal("AMM should be fully deleted after second withdrawAll")
		}
	})

	// Second block: AMM with maxDeletableAMMTrustLines*2 + 10 trust lines.
	// After withdrawAll, AMMDelete must be called twice.
	// Reference: rippled AMM_test.cpp testAutoDelete second block
	t.Run("MultipleDeleteCalls", func(t *testing.T) {
		if testing.Short() {
			t.Skip("Skipping: creates 1034 accounts (very slow)")
		}

		const maxDeletable = 512
		const numAccounts = maxDeletable*2 + 10 // 1034

		env := amm.NewAMMTestEnv(t)
		env.FundWithIOUs(30000, 0)
		env.Close()

		// GW creates AMM
		createTx := amm.AMMCreate(env.GW, amm.XRPAmount(10000), amm.IOUAmount(env.GW, "USD", 10000)).Build()
		result := env.Submit(createTx)
		if !result.Success {
			t.Fatalf("Failed to create AMM: %s", result.Code)
		}
		env.Close()

		xrpAsset := amm.XRP()
		usdAsset := env.USD

		// Create numAccounts LP token trust lines
		for i := range numAccounts {
			a := jtx.NewAccount(fmt.Sprintf("lp%d", i))
			env.FundAmount(a, uint64(jtx.XRP(1000)))
			env.Close()

			lptAmount := amm.LPTokenAmount(env, xrpAsset, usdAsset, 10000)
			trustTx := trustset.TrustSet(a, lptAmount).Build()
			result := env.Submit(trustTx)
			if !result.Success {
				t.Fatalf("Failed to create trust line for account %d: %s", i, result.Code)
			}
			env.Close()
		}

		// GW withdraws all
		withdrawTx := amm.AMMWithdraw(env.GW, xrpAsset, usdAsset).
			WithdrawAll().
			Build()
		result = env.Submit(withdrawTx)
		if !result.Success {
			t.Fatalf("WithdrawAll should succeed: %s", result.Code)
		}
		env.Close()

		// AMM should still exist
		ammData := env.ReadAMMData(xrpAsset, usdAsset)
		if ammData == nil {
			t.Fatal("AMM should still exist after withdrawAll")
		}

		// First AMMDelete — returns tecINCOMPLETE (partial cleanup)
		deleteTx := amm.AMMDelete(env.Alice, xrpAsset, usdAsset).Build()
		result = env.Submit(deleteTx)
		amm.ExpectTER(t, result, ter.TecINCOMPLETE.String())

		// AMM should still exist
		ammData = env.ReadAMMData(xrpAsset, usdAsset)
		if ammData == nil {
			t.Fatal("AMM should still exist after first AMMDelete")
		}

		// Second AMMDelete — deletes remaining trust lines and AMM
		deleteTx2 := amm.AMMDelete(env.Alice, xrpAsset, usdAsset).Build()
		result = env.Submit(deleteTx2)
		if !result.Success {
			t.Fatalf("Second AMMDelete should succeed: %s", result.Code)
		}
		env.Close()

		// AMM should no longer exist
		ammData = env.ReadAMMData(xrpAsset, usdAsset)
		if ammData != nil {
			t.Fatal("AMM should be fully deleted after second AMMDelete")
		}

		// Third AMMDelete — terNO_AMM
		deleteTx3 := amm.AMMDelete(env.Alice, xrpAsset, usdAsset).Build()
		result = env.Submit(deleteTx3)
		amm.ExpectTER(t, result, ter.TerNO_AMM.String())
	})
}
