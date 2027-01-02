package lending_test

import (
	"encoding/hex"
	"strings"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestLoanBrokerSetChecksDebtMaximumBeforeDomain(t *testing.T) {
	env := newLendingEnv(t)
	env.EnableFeature("LendingProtocolV1_1")
	env.EnableFeature("LendingProtocolV1_2")
	env.EnableFeature("fixCleanup3_4_0")
	env.Close()
	owner := jtx.NewAccount("owner")
	borrower := jtx.NewAccount("borrower")
	env.FundAmount(owner, 10_000_000_000)
	env.FundAmount(borrower, 10_000_000_000)

	vaultSeq := env.Seq(owner)
	kind := vault.VaultKindClosedEnded
	subscription := env.NowRipple() + 60
	redemption := subscription + 100_000
	create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "XRP"})
	create.Common.Fee = reserveIncrement
	create.VaultKind = &kind
	create.SubscriptionDate = &subscription
	create.RedemptionDate = &redemption
	jtx.RequireTxSuccess(t, env.Submit(create))
	vid := vaultID(owner, vaultSeq)
	jtx.RequireTxSuccess(t, env.Submit(vault.NewVaultDeposit(owner.Address, vid, tx.NewXRPAmount(50_000_000))))

	brokerSeq := env.Seq(owner)
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerSet(owner.Address, vid)))
	bid := brokerID(owner, brokerSeq)

	loanSet := lending.NewLoanSet(borrower.Address, bid, "20000000")
	paymentInterval := uint32(61)
	paymentTotal := uint32(3)
	gracePeriod := uint32(60)
	loanSet.PaymentInterval = &paymentInterval
	loanSet.PaymentTotal = &paymentTotal
	loanSet.GracePeriod = &gracePeriod
	loanSet.GetCommon().Fee = "20"
	env.CloseToParentCloseTime(subscription + 1)
	jtx.RequireTxSuccess(t, submitCounterSignedLoanSet(t, env, borrower, owner, loanSet))

	raw, err := hex.DecodeString(bid)
	require.NoError(t, err)
	brokerKey := keylet.LoanBrokerByID([32]byte(raw))
	brokerBefore, err := env.LedgerEntry(brokerKey)
	require.NoError(t, err)
	balanceBefore, sequenceBefore := env.Balance(owner), env.Seq(owner)

	update := lending.NewLoanBrokerSet(owner.Address, vid)
	update.LoanBrokerID = &bid
	debtMax := "1"
	update.DebtMaximum = &debtMax
	domain := strings.Repeat("AB", 32)
	update.DomainID = &domain
	jtx.RequireTxClaimed(t, env.Submit(update), "tecLIMIT_EXCEEDED")
	require.Equal(t, balanceBefore-env.BaseFee(), env.Balance(owner))
	require.Equal(t, sequenceBefore+1, env.Seq(owner))
	brokerAfter, err := env.LedgerEntry(brokerKey)
	require.NoError(t, err)
	require.Equal(t, brokerBefore, brokerAfter)
}
