package lending_test

import (
	"encoding/hex"
	"strconv"
	"strings"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

const (
	vaultVersionLegacy = uint8(0)
	xrpVaultTerm       = uint32(946_000_000)
)

var vaultVersionNames = map[uint8]string{
	vaultVersionLegacy:               "legacy",
	vault.VaultVersionCashBasis:      "cash basis",
	vault.VaultVersionFixedPrecision: "fixed precision",
}

type xrpVaultFixture struct {
	t                 *testing.T
	env               *jtx.TestEnv
	owner, borrower   *jtx.Account
	holders           []*jtx.Account
	vaultID, brokerID string
	vaultKey, loanKey keylet.Keylet
	brokerKey         keylet.Keylet
	redemption        uint32
}

func newVersionedLendingEnv(t *testing.T, version uint8) *jtx.TestEnv {
	t.Helper()
	env := newLendingEnv(t)
	env.EnableFeature("fixCleanup3_4_0")
	if version >= vault.VaultVersionCashBasis {
		env.EnableFeature("LendingProtocolV1_1")
	}
	if version >= vault.VaultVersionFixedPrecision {
		env.EnableFeature("LendingProtocolV1_2")
	}
	env.Close()
	return env
}

func newXRPVaultFixture(t *testing.T, version uint8, configure func(*lending.LoanBrokerSet), deposits ...int64) *xrpVaultFixture {
	t.Helper()
	env := newVersionedLendingEnv(t, version)
	f := &xrpVaultFixture{t: t, env: env, owner: jtx.NewAccount("owner"), borrower: jtx.NewAccount("borrower")}
	env.FundAmount(f.owner, 10_000_000_000)
	env.FundAmount(f.borrower, 10_000_000_000)

	sequence := env.Seq(f.owner)
	create := vault.NewVaultCreate(f.owner.Address, tx.Asset{Currency: "XRP"})
	create.Common.Fee = reserveIncrement
	kind, subscription := vault.VaultKindClosedEnded, env.NowRipple()+60
	f.redemption = subscription + xrpVaultTerm
	if version != vaultVersionLegacy {
		create.VaultKind, create.SubscriptionDate, create.RedemptionDate = &kind, &subscription, &f.redemption
	}
	jtx.RequireTxSuccess(t, env.Submit(create))
	f.vaultID, f.vaultKey = vaultID(f.owner, sequence), keylet.Vault(f.owner.AccountID(), sequence)
	require.Equal(t, version, f.vault().LEVersion)

	for i, deposit := range deposits {
		holder := jtx.NewAccount("holder" + strconv.Itoa(i))
		env.FundAmount(holder, uint64(deposit)+10_000_000_000)
		jtx.RequireTxSuccess(t, env.Submit(vault.NewVaultDeposit(holder.Address, f.vaultID, tx.NewXRPAmount(deposit))))
		f.holders = append(f.holders, holder)
	}
	if version != vaultVersionLegacy {
		env.CloseToParentCloseTime(subscription + 1)
	}

	sequence = env.Seq(f.owner)
	broker := lending.NewLoanBrokerSet(f.owner.Address, f.vaultID)
	if configure != nil {
		configure(broker)
	}
	jtx.RequireTxSuccess(t, env.Submit(broker))
	f.brokerID, f.brokerKey = brokerID(f.owner, sequence), keylet.LoanBroker(f.owner.AccountID(), sequence)
	f.loanKey = keylet.Loan(f.brokerKey.Key, 1)
	return f
}

func (f *xrpVaultFixture) vault() *vault.VaultLending {
	f.t.Helper()
	info, err := vault.ReadVaultLending(f.env.Ledger(), f.vaultKey)
	require.NoError(f.t, err)
	require.NotNil(f.t, info)
	return info
}

func (f *xrpVaultFixture) submitLoan(principal string, configure func(*lending.LoanSet)) jtx.TxResult {
	f.t.Helper()
	set := lending.NewLoanSet(f.borrower.Address, f.brokerID, principal)
	set.GetCommon().Fee = "20"
	if configure != nil {
		configure(set)
	}
	return submitCounterSignedLoanSet(f.t, f.env, f.borrower, f.owner, set)
}

func (f *xrpVaultFixture) loanID() string {
	return strings.ToUpper(hex.EncodeToString(f.loanKey.Key[:]))
}

func (f *xrpVaultFixture) closePastDue(seconds uint32) {
	f.t.Helper()
	due, ok := decodeLendingEntry(f.t, f.env, f.loanKey)["NextPaymentDueDate"].(uint32)
	require.True(f.t, ok)
	f.env.CloseToParentCloseTime(due + seconds)
}
