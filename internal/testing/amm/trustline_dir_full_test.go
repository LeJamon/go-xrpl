package amm_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/ticket"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestAMMCreateCountsLPLineBeforeReleasingDepositLine(t *testing.T) {
	env := amm.NewAMMTestEnv(t)
	env.SetReserves(0, 1)
	env.FundWithIOUs(100, 0)
	env.Trust(env.Alice, env.GW, "USD", 0)
	env.Close()

	accountKey := keylet.Account(env.Alice.ID)
	raw, err := env.LedgerEntry(accountKey)
	require.NoError(t, err)
	account, err := state.ParseAccountRoot(raw)
	require.NoError(t, err)
	account.OwnerCount = math.MaxUint32
	raw, err = state.SerializeAccountRoot(account)
	require.NoError(t, err)
	require.NoError(t, env.Ledger().Update(accountKey, raw))

	create := amm.AMMCreate(env.Alice, amm.XRPAmount(100), amm.IOUAmount(env.GW, "USD", 100)).Build()
	jtx.RequireTxSuccess(t, env.Submit(create))
	require.False(t, env.TrustLineExists(env.Alice, env.GW, "USD"))
	require.Equal(t, uint32(math.MaxUint32-1), env.OwnerCount(env.Alice))
}

func TestAMMNewLPLineReserveWithSponsoredOwnerAtLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{"create", "tecUNFUNDED_AMM"},
		{"deposit-preclaim", "tecINSUF_RESERVE_LINE"},
		{"deposit-apply", "tecUNFUNDED_AMM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := amm.NewAMMTestEnv(t)
			env.SetReserves(0, 1)
			env.FundWithIOUs(500, 0)
			xrp := amm.XRPAmount(100)
			usd := amm.IOUAmount(env.GW, "USD", 100)
			var txn tx.Transaction
			balance := uint64(math.MaxUint32) + uint64(xrp.Drops()) - 1
			if tc.name == "create" {
				txn = amm.AMMCreate(env.Alice, xrp, usd).Build()
			} else {
				jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.GW, xrp, usd).Build()))
				env.Close()
				deposit := amm.AMMDeposit(env.Alice, amm.XRP(), env.USD)
				if tc.name == "deposit-apply" {
					pool := env.ReadAMMData(amm.XRP(), env.USD)
					require.NotNil(t, pool)
					txn = deposit.LPTokenOut(pool.LPTokenBalance).LPToken().Build()
					balance += env.BaseFee()
				} else {
					txn = deposit.Amount(xrp).SingleAsset().Build()
				}
			}

			key := keylet.Account(env.Alice.ID)
			raw, err := env.LedgerEntry(key)
			require.NoError(t, err)
			root, err := state.ParseAccountRoot(raw)
			require.NoError(t, err)
			root.Balance = balance
			root.OwnerCount = math.MaxUint32
			root.SponsoredOwnerCount = 1
			raw, err = state.SerializeAccountRoot(root)
			require.NoError(t, err)
			require.NoError(t, env.Ledger().Update(key, raw))

			result := env.Submit(txn)
			jtx.RequireTxClaimed(t, result, tc.want)
			require.Equal(t, balance-result.Fee, env.Balance(env.Alice))
			require.Equal(t, uint32(math.MaxUint32), env.OwnerCount(env.Alice))
		})
	}
}

func TestAMMTrustLineDirectoryFullKeepsResult(t *testing.T) {
	deposit := func(env *amm.AMMTestEnv) (*jtx.Account, tx.Transaction) {
		return env.Bob, amm.AMMDeposit(env.Bob, amm.XRP(), env.USD).Amount(amm.XRPAmount(10)).SingleAsset().Build()
	}
	create := func(env *amm.AMMTestEnv) (*jtx.Account, tx.Transaction) {
		return env.Carol, amm.AMMCreate(env.Carol, amm.XRPAmount(100), amm.IOUAmount(env.GW, "EUR", 100)).Build()
	}
	for _, fixEnabled := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			full  func(env *amm.AMMTestEnv) *jtx.Account
			build func(env *amm.AMMTestEnv) (*jtx.Account, tx.Transaction)
			// Tickets that bring the full account's owner directory to
			// exactly two full pages, so the next insert needs a new page.
			tickets uint32
		}{
			{name: "deposit/lp-token-line", full: func(env *amm.AMMTestEnv) *jtx.Account { return env.Bob }, build: deposit, tickets: 64},
			{name: "create/lp-token-line", full: func(env *amm.AMMTestEnv) *jtx.Account { return env.Carol }, build: create, tickets: 62},
			{name: "create/pool-line", full: func(env *amm.AMMTestEnv) *jtx.Account { return env.GW }, build: create, tickets: 60},
		} {
			t.Run(fmt.Sprintf("fixDirectoryLimit=%t/%s", fixEnabled, tc.name), func(t *testing.T) {
				env := amm.NewAMMTestEnv(t)
				if !fixEnabled {
					env.DisableFeature("fixDirectoryLimit")
					env.Close()
				}
				env.FundWithIOUs(1000, 0)
				env.Trust(env.Carol, env.GW, "EUR", 1000)
				env.Close()
				env.PayIOU(env.GW, env.Carol, "EUR", 500)
				env.Close()
				env.TestEnv.FundAmount(env.Bob, uint64(jtx.XRP(10_000)))
				env.Close()
				jtx.RequireTxSuccess(t, env.Submit(amm.AMMCreate(env.Alice, amm.XRPAmount(100), amm.IOUAmount(env.GW, "USD", 100)).Build()))
				env.Close()

				owner := tc.full(env)
				jtx.RequireTxSuccess(t, env.Submit(ticket.TicketCreate(owner, tc.tickets).Build()))
				env.Close()
				targetPage := state.DirNodeMaxPages - 1
				if fixEnabled {
					targetPage = math.MaxUint64
				}
				require.NoError(t, env.BumpDirectoryLastPage(owner, targetPage, "OwnerNode"))

				submitter, txn := tc.build(env)
				balanceBefore, sequenceBefore := env.Balance(submitter), env.Seq(submitter)
				ownersBefore := env.OwnerCount(submitter)
				poolBefore := env.AMMPoolXRP(env.ReadAMMAccount(amm.XRP(), env.USD))

				result := env.Submit(txn)
				jtx.RequireTxClaimed(t, result, "tecDIR_FULL")
				require.Equal(t, balanceBefore-result.Fee, env.Balance(submitter))
				require.Equal(t, sequenceBefore+1, env.Seq(submitter))
				require.Equal(t, ownersBefore, env.OwnerCount(submitter))
				require.Equal(t, poolBefore, env.AMMPoolXRP(env.ReadAMMAccount(amm.XRP(), env.USD)))
				require.Nil(t, env.ReadAMMData(amm.XRP(), env.EUR))
			})
		}
	}
}
