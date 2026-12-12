package lending_test

import (
	"encoding/hex"
	"strings"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	txsign "github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestLoanManageDefaultFixedPrecisionIntegralCoverTruncates(t *testing.T) {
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
	subscription := env.NowRipple() + 60
	redemption := subscription + 100_000
	kind := vault.VaultKindClosedEnded
	create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "XRP"})
	create.Common.Fee = reserveIncrement
	create.VaultKind = &kind
	create.SubscriptionDate = &subscription
	create.RedemptionDate = &redemption
	jtx.RequireTxSuccess(t, env.Submit(create))
	vaultID := vaultID(owner, vaultSeq)
	vaultKey := keylet.Vault(owner.AccountID(), vaultSeq)
	jtx.RequireTxSuccess(t, env.Submit(vault.NewVaultDeposit(owner.Address, vaultID, tx.NewXRPAmount(50_325_985))))

	brokerSeq := env.Seq(owner)
	brokerSet := lending.NewLoanBrokerSet(owner.Address, vaultID)
	managementFeeRate := uint16(1_000)
	coverRateMinimum := uint32(13_000)
	coverRateLiquidation := uint32(100_000)
	brokerSet.ManagementFeeRate = &managementFeeRate
	brokerSet.CoverRateMinimum = &coverRateMinimum
	brokerSet.CoverRateLiquidation = &coverRateLiquidation
	jtx.RequireTxSuccess(t, env.Submit(brokerSet))

	brokerID := brokerID(owner, brokerSeq)
	brokerKey := keylet.LoanBroker(owner.AccountID(), brokerSeq)
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerCoverDeposit(
		owner.Address,
		brokerID,
		tx.NewXRPAmount(10_000_000),
	)))

	loanSet := lending.NewLoanSet(borrower.Address, brokerID, "20000005")
	loanOriginationFee := "1000000"
	loanServiceFee := "500000"
	interestRate := uint32(5_000)
	paymentInterval := uint32(61)
	paymentTotal := uint32(3)
	gracePeriod := uint32(60)
	loanSet.LoanOriginationFee = &loanOriginationFee
	loanSet.LoanServiceFee = &loanServiceFee
	loanSet.InterestRate = &interestRate
	loanSet.PaymentInterval = &paymentInterval
	loanSet.PaymentTotal = &paymentTotal
	loanSet.GracePeriod = &gracePeriod
	loanSet.Counterparty = owner.Address
	loanSet.GetCommon().Fee = "20"
	loanSet.GetCommon().SigningPubKey = strings.ToUpper(borrower.PublicKeyHex())
	signature, err := txsign.SignCounterpartyWithRules(
		loanSet,
		strings.ToUpper(owner.PublicKeyHex()),
		"00"+strings.ToUpper(owner.PrivateKeyHex()),
		env.Rules(),
	)
	if err != nil {
		t.Fatalf("sign LoanSet: %v", err)
	}
	loanSet.GetCommon().CounterpartySignature = signature
	env.CloseToParentCloseTime(subscription + 1)
	jtx.RequireTxSuccess(t, env.Submit(loanSet))

	loanKey := keylet.Loan(brokerKey.Key, 1)
	loan := decodeLendingEntry(t, env, loanKey)
	broker := decodeLendingEntry(t, env, brokerKey)
	assertLendingField(t, "LoanBroker", broker, "DebtTotal", "20000005")
	vaultSLE := decodeLendingEntry(t, env, vaultKey)
	assertLendingField(t, "Vault", vaultSLE, "LEVersion", int(vault.VaultVersionFixedPrecision))
	assertLendingField(t, "Vault", vaultSLE, "AssetsAvailable", "30325980")
	brokerAccount := lendingAccountID(t, broker, "LoanBroker")
	vaultAccount := lendingAccountID(t, vaultSLE, "Vault")

	nextPaymentDueDate, ok := loan["NextPaymentDueDate"].(uint32)
	if !ok {
		t.Fatalf("Loan NextPaymentDueDate = %v, want uint32", loan["NextPaymentDueDate"])
	}
	env.CloseToParentCloseTime(nextPaymentDueDate + gracePeriod + 1)

	loanID := strings.ToUpper(hex.EncodeToString(loanKey.Key[:]))
	manage := lending.NewLoanManage(owner.Address, loanID)
	flags := lending.TfLoanDefault
	manage.GetCommon().Flags = &flags
	jtx.RequireTxSuccess(t, env.Submit(manage))

	// The liquidation cover is 13% of 20000005 drops, 2600000.65, truncated to 2600000.
	broker = decodeLendingEntry(t, env, brokerKey)
	assertLendingField(t, "LoanBroker", broker, "CoverAvailable", "7400000")
	vaultSLE = decodeLendingEntry(t, env, vaultKey)
	assertLendingField(t, "Vault", vaultSLE, "AssetsAvailable", "32925980")
	assertLendingField(t, "Vault", vaultSLE, "AssetsTotal", "32925980")
	assertLendingAccountBalance(t, env, brokerAccount, 7_400_000)
	assertLendingAccountBalance(t, env, vaultAccount, 32_925_980)
}
