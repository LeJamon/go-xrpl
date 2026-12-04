// Package lending_test contains integration tests for the XLS-66 Lending
// Protocol transactors, ported from rippled's LoanBroker_test.cpp / Loan_test.cpp.
package lending_test

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	mpttest "github.com/LeJamon/go-xrpl/internal/testing/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	txsign "github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

const reserveIncrement = "50000000" // one owner reserve increment in drops

// newLendingEnv returns an env with the lending amendment stack enabled.
func newLendingEnv(t *testing.T) *jtx.TestEnv {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.EnableFeature("SingleAssetVault")
	env.EnableFeature("MPTokensV1")
	env.EnableFeature("LendingProtocol")
	env.DisableFeature("LendingProtocolV1_1")
	env.DisableFeature("fixCleanup3_4_0")
	env.Close()
	return env
}

func vaultID(acc *jtx.Account, seq uint32) string {
	k := keylet.Vault(acc.AccountID(), seq)
	return strings.ToUpper(hex.EncodeToString(k.Key[:]))
}

func brokerID(acc *jtx.Account, seq uint32) string {
	k := keylet.LoanBroker(acc.AccountID(), seq)
	return strings.ToUpper(hex.EncodeToString(k.Key[:]))
}

// setupXRPVault creates an XRP vault owned by owner and deposits `deposit` drops
// from owner. Returns the vault ID.
func setupXRPVault(t *testing.T, env *jtx.TestEnv, owner *jtx.Account, deposit uint64) string {
	t.Helper()
	seq := env.Seq(owner)
	create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "XRP"})
	create.Common.Fee = reserveIncrement
	jtx.RequireTxSuccess(t, env.Submit(create))
	id := vaultID(owner, seq)
	dep := vault.NewVaultDeposit(owner.Address, id, tx.NewXRPAmount(int64(deposit)))
	jtx.RequireTxSuccess(t, env.Submit(dep))
	return id
}

// TestLoanBroker_Lifecycle exercises create → cover deposit → cover withdraw →
// delete for an XRP-vault loan broker.
func TestLoanBroker_Lifecycle(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	env.FundAmount(owner, 10_000_000_000) // 10k XRP for reserves
	vid := setupXRPVault(t, env, owner, 2_000_000_000)

	// Create the loan broker.
	brokerSeq := env.Seq(owner)
	set := lending.NewLoanBrokerSet(owner.Address, vid)
	rate := uint16(1000) // 1% management fee
	set.ManagementFeeRate = &rate
	jtx.RequireTxSuccess(t, env.Submit(set))
	bid := brokerID(owner, brokerSeq)
	bidBytes, _ := hex.DecodeString(bid)
	var bk [32]byte
	copy(bk[:], bidBytes)
	if !env.LedgerEntryExists(keylet.LoanBrokerByID(bk)) {
		t.Fatalf("LoanBroker entry not created")
	}

	// Deposit first-loss cover.
	dep := lending.NewLoanBrokerCoverDeposit(owner.Address, bid, tx.NewXRPAmount(500_000_000))
	jtx.RequireTxSuccess(t, env.Submit(dep))

	// Withdraw part of the cover back to the owner. An XRP pseudo-account keeps
	// its base reserve, so only balance-minus-reserve is spendable via withdraw;
	// the remainder is returned on delete.
	wd := lending.NewLoanBrokerCoverWithdraw(owner.Address, bid, tx.NewXRPAmount(200_000_000))
	jtx.RequireTxSuccess(t, env.Submit(wd))

	// Delete the broker; the remaining cover returns to the owner.
	del := lending.NewLoanBrokerDelete(owner.Address, bid)
	jtx.RequireTxSuccess(t, env.Submit(del))
	if env.LedgerEntryExists(keylet.LoanBrokerByID(bk)) {
		t.Fatalf("LoanBroker entry still exists after delete")
	}
}

func TestLoanBrokerSet_MPTVaultCreatesEmptyHolding(t *testing.T) {
	env := newLendingEnv(t)
	issuer := jtx.NewAccount("issuer")
	owner := jtx.NewAccount("owner")
	token := mpttest.NewMPTTester(t, env, issuer, mpttest.MPTInit{
		Holders: []*jtx.Account{owner},
	})
	token.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanTransfer})

	vaultSeq := env.Seq(owner)
	create := vault.NewVaultCreate(owner.Address, tx.Asset{MPTIssuanceID: token.IssuanceID()})
	create.Common.Fee = reserveIncrement
	jtx.RequireTxSuccess(t, env.Submit(create))

	brokerSeq := env.Seq(owner)
	result := env.Submit(lending.NewLoanBrokerSet(owner.Address, vaultID(owner, vaultSeq)))
	jtx.RequireTxSuccess(t, result)
	createdMPTokens := 0
	for _, node := range result.Metadata.AffectedNodes {
		if node.NodeType == "CreatedNode" && node.LedgerEntryType == "MPToken" {
			createdMPTokens++
		}
	}
	if createdMPTokens != 1 {
		t.Fatalf("created MPToken count = %d, want 1", createdMPTokens)
	}

	brokerKey := keylet.LoanBroker(owner.AccountID(), brokerSeq)
	brokerData, err := env.LedgerEntry(brokerKey)
	if err != nil {
		t.Fatalf("read LoanBroker: %v", err)
	}
	brokerFields, err := binarycodec.DecodeBytes(brokerData)
	if err != nil {
		t.Fatalf("decode LoanBroker: %v", err)
	}
	pseudoAddress, ok := brokerFields["Account"].(string)
	if !ok {
		t.Fatalf("LoanBroker Account = %#v, want address", brokerFields["Account"])
	}
	pseudoID, err := state.DecodeAccountID(pseudoAddress)
	if err != nil {
		t.Fatalf("decode broker pseudo-account: %v", err)
	}

	issuanceBytes, err := hex.DecodeString(token.IssuanceID())
	if err != nil {
		t.Fatalf("decode MPTokenIssuanceID: %v", err)
	}
	var issuanceID [24]byte
	copy(issuanceID[:], issuanceBytes)
	holdingData, err := env.LedgerEntry(keylet.MPTokenByID(issuanceID, pseudoID))
	if err != nil {
		t.Fatalf("read broker MPToken: %v", err)
	}
	holdingFields, err := binarycodec.DecodeBytes(holdingData)
	if err != nil {
		t.Fatalf("decode broker MPToken: %v", err)
	}
	if got := holdingFields["Account"]; got != pseudoAddress {
		t.Fatalf("MPToken Account = %v, want %s", got, pseudoAddress)
	}
	gotIssuanceID, ok := holdingFields["MPTokenIssuanceID"].(string)
	if !ok || !strings.EqualFold(gotIssuanceID, token.IssuanceID()) {
		t.Fatalf("MPTokenIssuanceID = %v, want %s", holdingFields["MPTokenIssuanceID"], token.IssuanceID())
	}
	if _, present := holdingFields["MPTAmount"]; present {
		t.Fatalf("empty broker MPToken unexpectedly contains MPTAmount")
	}
}

// TestLoanBroker_AmendmentDisabled asserts LendingProtocol gating.
func TestLoanBroker_AmendmentDisabled(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("SingleAssetVault")
	env.EnableFeature("MPTokensV1")
	env.DisableFeature("LendingProtocol")
	env.Close()
	owner := jtx.NewAccount("owner")
	env.FundAmount(owner, 10_000_000_000)

	set := lending.NewLoanBrokerSet(owner.Address, strings.Repeat("A", 64))
	jtx.RequireTxFail(t, env.Submit(set), jtx.TemDISABLED)
}

// TestLoanBroker_SetNoVault asserts a broker on a missing vault is rejected.
func TestLoanBroker_SetNoVault(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	env.FundAmount(owner, 10_000_000_000)

	set := lending.NewLoanBrokerSet(owner.Address, strings.Repeat("A", 64))
	jtx.RequireTxClaimed(t, env.Submit(set), jtx.TecNO_ENTRY)
}

// TestLoanBroker_SetWrongOwner asserts only the vault owner may open a broker.
func TestLoanBroker_SetWrongOwner(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	other := jtx.NewAccount("other")
	env.FundAmount(owner, 10_000_000_000)
	env.FundAmount(other, 10_000_000_000)
	vid := setupXRPVault(t, env, owner, 1_000_000_000)

	set := lending.NewLoanBrokerSet(other.Address, vid)
	jtx.RequireTxClaimed(t, env.Submit(set), jtx.TecNO_PERMISSION)
}

// TestLoanBroker_CoverDepositInsufficientFunds asserts the funds check.
func TestLoanBroker_CoverDepositInsufficientFunds(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	env.FundAmount(owner, 10_000_000_000)
	vid := setupXRPVault(t, env, owner, 1_000_000_000)

	brokerSeq := env.Seq(owner)
	set := lending.NewLoanBrokerSet(owner.Address, vid)
	jtx.RequireTxSuccess(t, env.Submit(set))
	bid := brokerID(owner, brokerSeq)

	// Deposit more than the owner can spend.
	dep := lending.NewLoanBrokerCoverDeposit(owner.Address, bid, tx.NewXRPAmount(1_000_000_000_000))
	jtx.RequireTxClaimed(t, env.Submit(dep), jtx.TecINSUFFICIENT_FUNDS)
}

func TestLoanBroker_InitialTinyIOUCoverDeposit(t *testing.T) {
	env := newLendingEnv(t)
	issuer := jtx.NewAccount("issuer")
	owner := jtx.NewAccount("owner")
	for _, account := range []*jtx.Account{issuer, owner} {
		env.FundAmount(account, 10_000_000_000)
	}

	env.Trust(owner, tx.NewIssuedAmountFromFloat64(1, "USD", issuer.Address))
	tiny := tx.NewIssuedAmount(1_000_000_000_000_000, -30, "USD", issuer.Address)
	jtx.RequireTxSuccess(t, env.Submit(payment.NewPayment(issuer.Address, owner.Address, tiny)))

	vaultSeq := env.Seq(owner)
	create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "USD", Issuer: issuer.Address})
	create.Common.Fee = reserveIncrement
	jtx.RequireTxSuccess(t, env.Submit(create))

	brokerSeq := env.Seq(owner)
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerSet(owner.Address, vaultID(owner, vaultSeq))))
	bid := brokerID(owner, brokerSeq)
	brokerKey := keylet.LoanBroker(owner.AccountID(), brokerSeq)
	broker := decodeLendingEntry(t, env, brokerKey)
	if _, present := broker["CoverAvailable"]; present {
		t.Fatalf("initial LoanBroker CoverAvailable = %v, want absent", broker["CoverAvailable"])
	}
	jtx.RequireTxClaimed(t, env.Submit(lending.NewLoanBrokerCoverWithdraw(owner.Address, bid, tiny)), jtx.TecINSUFFICIENT_FUNDS)

	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerCoverDeposit(owner.Address, bid, tiny)))

	broker = decodeLendingEntry(t, env, brokerKey)
	if got := broker["CoverAvailable"]; got != "1e-15" {
		t.Fatalf("LoanBroker CoverAvailable = %v, want 1e-15", got)
	}
	pseudoAddress, ok := broker["Account"].(string)
	if !ok {
		t.Fatalf("LoanBroker Account = %v, want address", broker["Account"])
	}
	pseudo := jtx.NewAccountWithAddress("broker", pseudoAddress)
	if got := env.IOUBalance(pseudo, issuer, "USD"); got.Compare(tiny) != 0 {
		t.Fatalf("broker USD balance = %s, want 1e-15", got.Value())
	}
	if got := env.IOUBalance(owner, issuer, "USD").Value(); got != "0" {
		t.Fatalf("owner USD balance = %s, want 0", got)
	}
}

func TestLoanSet_UpwardPaymentCountXRP(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	borrower := jtx.NewAccount("borrower")
	env.FundAmount(owner, 10_000_000_000)
	env.FundAmount(borrower, 10_000_000_000)

	vaultSeq := env.Seq(owner)
	vid := setupXRPVault(t, env, owner, 10_000_000)
	vaultKey := keylet.Vault(owner.AccountID(), vaultSeq)

	brokerSeq := env.Seq(owner)
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerSet(owner.Address, vid)))
	bid := brokerID(owner, brokerSeq)
	brokerKey := keylet.LoanBroker(owner.AccountID(), brokerSeq)

	interestRate := uint32(500)
	paymentInterval := uint32(60)
	paymentTotal := uint32(12)
	loanSet := lending.NewLoanSet(borrower.Address, bid, "1000000")
	loanSet.InterestRate = &interestRate
	loanSet.PaymentInterval = &paymentInterval
	loanSet.PaymentTotal = &paymentTotal
	loanSet.Counterparty = owner.Address
	loanSet.GetCommon().Fee = "20"
	loanSet.GetCommon().SigningPubKey = strings.ToUpper(borrower.PublicKeyHex())
	counterpartySignature, err := txsign.SignCounterpartyWithRules(
		loanSet,
		strings.ToUpper(owner.PublicKeyHex()),
		"00"+strings.ToUpper(owner.PrivateKeyHex()),
		env.Rules(),
	)
	if err != nil {
		t.Fatalf("sign counterparty: %v", err)
	}
	loanSet.GetCommon().CounterpartySignature = counterpartySignature

	borrowerBalance := env.Balance(borrower)
	jtx.RequireTxSuccess(t, env.Submit(loanSet))

	decode := func(name string, k keylet.Keylet) map[string]any {
		t.Helper()
		data, err := env.LedgerEntry(k)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		fields, err := binarycodec.DecodeBytes(data)
		if err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		return fields
	}
	assertField := func(name string, fields map[string]any, field string, want any) {
		t.Helper()
		if got := fields[field]; got != want {
			t.Errorf("%s %s = %v, want %v", name, field, got, want)
		}
	}

	loanKey := keylet.Loan(brokerKey.Key, 1)
	loan := decode("Loan", loanKey)
	assertField("Loan", loan, "PeriodicPayment", "83333.33848930448955")
	assertField("Loan", loan, "PrincipalOutstanding", "1000000")
	assertField("Loan", loan, "TotalValueOutstanding", "1000001")
	if _, ok := loan["LoanScale"]; ok {
		t.Errorf("Loan LoanScale = %v, want omitted", loan["LoanScale"])
	}
	assertField("Loan", loan, "PaymentRemaining", uint32(12))

	vaultFields := decode("Vault", vaultKey)
	assertField("Vault", vaultFields, "AssetsAvailable", "9000000")
	assertField("Vault", vaultFields, "AssetsTotal", "10000001")

	broker := decode("LoanBroker", brokerKey)
	assertField("LoanBroker", broker, "DebtTotal", "1000001")
	assertField("LoanBroker", broker, "LoanSequence", uint32(2))
	assertField("LoanBroker", broker, "OwnerCount", uint32(1))

	accountID := func(name string, fields map[string]any) [20]byte {
		t.Helper()
		address, ok := fields["Account"].(string)
		if !ok {
			t.Fatalf("%s Account = %v, want address", name, fields["Account"])
		}
		id, err := state.DecodeAccountID(address)
		if err != nil {
			t.Fatalf("decode %s Account: %v", name, err)
		}
		return id
	}
	inOwnerDir := func(name string, owner [20]byte) bool {
		t.Helper()
		found := false
		if err := state.DirForEach(env.Ledger(), keylet.OwnerDir(owner), func(item [32]byte) error {
			if item == loanKey.Key {
				found = true
			}
			return nil
		}); err != nil {
			t.Fatalf("read %s owner directory: %v", name, err)
		}
		return found
	}
	brokerAccount := accountID("LoanBroker", broker)
	if !inOwnerDir("LoanBroker", brokerAccount) {
		t.Error("Loan missing from LoanBroker pseudo-account owner directory")
	}
	if !inOwnerDir("borrower", borrower.AccountID()) {
		t.Error("Loan missing from borrower owner directory")
	}
	if inOwnerDir("Vault", accountID("Vault", vaultFields)) {
		t.Error("Loan present in Vault pseudo-account owner directory")
	}
	dirData, err := env.LedgerEntry(keylet.OwnerDir(brokerAccount))
	if err != nil {
		t.Fatalf("read LoanBroker owner directory: %v", err)
	}
	dir, err := state.ParseDirectoryNode(dirData)
	if err != nil {
		t.Fatalf("decode LoanBroker owner directory: %v", err)
	}
	if dir.Owner != brokerAccount {
		t.Fatalf("LoanBroker directory owner = %x, want %x", dir.Owner, brokerAccount)
	}

	if got := env.OwnerCount(borrower); got != 1 {
		t.Errorf("borrower OwnerCount = %d, want 1", got)
	}
	wantBorrowerBalance := borrowerBalance + 1_000_000 - 2*env.BaseFee()
	if got := env.Balance(borrower); got != wantBorrowerBalance {
		t.Errorf("borrower balance = %d, want %d", got, wantBorrowerBalance)
	}
}

func TestLoanSet_ReplayUsesApplicationViewCloseTime(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	borrower := jtx.NewAccount("borrower")
	env.FundAmount(owner, 10_000_000_000)
	env.FundAmount(borrower, 10_000_000_000)

	vid := setupXRPVault(t, env, owner, 2_000_000_000)
	brokerSeq := env.Seq(owner)
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerSet(owner.Address, vid)))
	bid := brokerID(owner, brokerSeq)

	for env.Ledger().CloseTimeResolution() != 10 {
		env.Close()
	}
	env.CloseToParentCloseTime(835360951)
	if got := env.Ledger().CloseTimeResolution(); got != 10 {
		t.Fatalf("close-time resolution: got %d want 10", got)
	}

	env.EnableOpenLedgerReplay()
	interval := uint32(400)
	loanSet := lending.NewLoanSet(borrower.Address, bid, "1000000")
	loanSet.PaymentInterval = &interval
	loanSet.Counterparty = owner.Address
	loanSet.GetCommon().Fee = "20"
	loanSet.GetCommon().SigningPubKey = strings.ToUpper(borrower.PublicKeyHex())
	counterpartySignature, err := txsign.SignCounterpartyWithRules(
		loanSet,
		strings.ToUpper(owner.PublicKeyHex()),
		"00"+strings.ToUpper(owner.PrivateKeyHex()),
		env.Rules(),
	)
	if err != nil {
		t.Fatalf("sign counterparty: %v", err)
	}
	loanSet.GetCommon().CounterpartySignature = counterpartySignature
	jtx.RequireTxSuccess(t, env.Submit(loanSet))

	// Close() advances by one resolution, so seed it to store 835360952 while
	// the build view remains at parent plus resolution (835360961).
	env.SetTime(protocol.FromRippleTime(835360942))
	env.Close()
	closed := env.LastClosedLedger()
	if got := protocol.ToRippleTime(closed.ParentCloseTime()); got != 835360951 {
		t.Fatalf("stored parent close time: got %d want 835360951", got)
	}
	if got := protocol.ToRippleTime(closed.CloseTime()); got != 835360952 {
		t.Fatalf("stored close time: got %d want 835360952", got)
	}

	bidBytes, err := hex.DecodeString(bid)
	if err != nil {
		t.Fatalf("decode broker ID: %v", err)
	}
	var brokerKey [32]byte
	copy(brokerKey[:], bidBytes)
	data, err := env.LedgerEntry(keylet.Loan(brokerKey, 1))
	if err != nil {
		t.Fatalf("read Loan: %v", err)
	}
	loan, err := binarycodec.Decode(hex.EncodeToString(data))
	if err != nil {
		t.Fatalf("decode Loan: %v", err)
	}
	if got := loan["StartDate"]; got != uint32(835360961) {
		t.Fatalf("StartDate: got %v want 835360961", got)
	}
	if got := loan["NextPaymentDueDate"]; got != uint32(835361361) {
		t.Fatalf("NextPaymentDueDate: got %v want 835361361", got)
	}
}

func TestLoanSet_ReplayRechecksScheduleAgainstApplicationViewCloseTime(t *testing.T) {
	env := newLendingEnv(t)
	owner := jtx.NewAccount("owner")
	borrower := jtx.NewAccount("borrower")
	env.FundAmount(owner, 10_000_000_000)
	env.FundAmount(borrower, 10_000_000_000)

	vid := setupXRPVault(t, env, owner, 2_000_000_000)
	brokerSeq := env.Seq(owner)
	jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerSet(owner.Address, vid)))
	bid := brokerID(owner, brokerSeq)

	for env.Ledger().CloseTimeResolution() != 10 {
		env.Close()
	}
	const parentCloseTime = uint32(835360951)
	env.CloseToParentCloseTime(parentCloseTime)
	env.EnableOpenLedgerReplay()

	grace := uint32(5000)
	interval := ^uint32(0) - parentCloseTime - grace
	loanSet := lending.NewLoanSet(borrower.Address, bid, "1000000")
	loanSet.PaymentInterval = &interval
	loanSet.GracePeriod = &grace
	loanSet.Counterparty = owner.Address
	loanSet.GetCommon().Fee = "20"
	loanSet.GetCommon().SigningPubKey = strings.ToUpper(borrower.PublicKeyHex())
	counterpartySignature, err := txsign.SignCounterpartyWithRules(
		loanSet,
		strings.ToUpper(owner.PublicKeyHex()),
		"00"+strings.ToUpper(owner.PrivateKeyHex()),
		env.Rules(),
	)
	if err != nil {
		t.Fatalf("sign counterparty: %v", err)
	}
	loanSet.GetCommon().CounterpartySignature = counterpartySignature
	loanSeq := env.Seq(borrower)
	jtx.RequireTxSuccess(t, env.Submit(loanSet))

	env.SetTime(protocol.FromRippleTime(835360942))
	env.Close()
	if got := env.Seq(borrower); got != loanSeq+1 {
		t.Fatalf("borrower sequence after claimed replay: got %d want %d", got, loanSeq+1)
	}

	bidBytes, err := hex.DecodeString(bid)
	if err != nil {
		t.Fatalf("decode broker ID: %v", err)
	}
	var brokerKey [32]byte
	copy(brokerKey[:], bidBytes)
	if env.LedgerEntryExists(keylet.Loan(brokerKey, 1)) {
		t.Fatal("LoanSet accepted a schedule that overflows from application view close time")
	}

	const applicationCloseTime = uint32(835360962)
	interval = ^uint32(0) - applicationCloseTime - grace
	loanSet = lending.NewLoanSet(borrower.Address, bid, "1000000")
	loanSet.PaymentInterval = &interval
	loanSet.GracePeriod = &grace
	loanSet.Counterparty = owner.Address
	loanSet.GetCommon().Fee = "20"
	loanSet.GetCommon().SigningPubKey = strings.ToUpper(borrower.PublicKeyHex())
	counterpartySignature, err = txsign.SignCounterpartyWithRules(
		loanSet,
		strings.ToUpper(owner.PublicKeyHex()),
		"00"+strings.ToUpper(owner.PrivateKeyHex()),
		env.Rules(),
	)
	if err != nil {
		t.Fatalf("sign boundary counterparty: %v", err)
	}
	loanSet.GetCommon().CounterpartySignature = counterpartySignature
	jtx.RequireTxSuccess(t, env.Submit(loanSet))

	env.SetTime(protocol.FromRippleTime(835360943))
	env.Close()
	data, err := env.LedgerEntry(keylet.Loan(brokerKey, 1))
	if err != nil {
		t.Fatalf("read boundary Loan: %v", err)
	}
	loan, err := binarycodec.Decode(hex.EncodeToString(data))
	if err != nil {
		t.Fatalf("decode boundary Loan: %v", err)
	}
	if got := loan["StartDate"]; got != applicationCloseTime {
		t.Fatalf("boundary StartDate: got %v want %d", got, applicationCloseTime)
	}
	if got := loan["NextPaymentDueDate"]; got != ^uint32(0)-grace {
		t.Fatalf("boundary NextPaymentDueDate: got %v want %d", got, ^uint32(0)-grace)
	}
}

func newCoverClawbackEnv(t *testing.T, cleanup bool) *jtx.TestEnv {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.EnableFeature("SingleAssetVault")
	env.EnableFeature("MPTokensV1")
	env.EnableFeature("LendingProtocol")
	env.EnableFeature("LendingProtocolV1_1")
	if cleanup {
		env.EnableFeature("fixCleanup3_2_0")
	} else {
		env.DisableFeature("fixCleanup3_2_0")
	}
	env.Close()
	return env
}

func submitCounterSignedLoanSet(t *testing.T, env *jtx.TestEnv, borrower, owner *jtx.Account, loanSet *lending.LoanSet) jtx.TxResult {
	t.Helper()
	loanSet.Counterparty = owner.Address
	loanSet.GetCommon().SigningPubKey = strings.ToUpper(borrower.PublicKeyHex())
	signature, err := txsign.SignCounterpartyWithRules(
		loanSet,
		strings.ToUpper(owner.PublicKeyHex()),
		"00"+strings.ToUpper(owner.PrivateKeyHex()),
		env.Rules(),
	)
	if err != nil {
		t.Fatalf("sign LoanSet counterparty: %v", err)
	}
	loanSet.GetCommon().CounterpartySignature = signature
	return env.Submit(loanSet)
}

func TestLoanBrokerCoverClawbackRoundsToAssetPrecision(t *testing.T) {
	cases := []struct {
		name        string
		kind        string
		cover       tx.Amount
		claw        *tx.Amount
		wantCover   string
		wantCover32 string
	}{
		{
			name:  "IOUWithoutAmount",
			kind:  "IOU",
			cover: tx.NewIssuedAmount(1_234_567_890_123_456, -2, "USD", ""),
		},
		{
			name:  "IOUAmountAboveMaximum",
			kind:  "IOU",
			cover: tx.NewIssuedAmount(1_234_567_890_123_456, -2, "USD", ""),
			claw:  func() *tx.Amount { a := tx.NewIssuedAmount(9_999_999_999_999_999, -2, "USD", ""); return &a }(),
		},
		{
			name:        "IOUMaximumFitsPrecision",
			kind:        "IOU",
			cover:       tx.NewIssuedAmount(1_234_567_890_123_456, -3, "USD", ""),
			wantCover:   "0.001",
			wantCover32: "0.001",
		},
		{
			name:        "MPT",
			kind:        "MPT",
			wantCover32: "1",
		},
	}
	for _, cleanup := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, tc.name), func(t *testing.T) {
				env := newCoverClawbackEnv(t, cleanup)
				issuer := jtx.NewAccount("claw-issuer")
				owner := jtx.NewAccount("claw-owner")
				borrower := jtx.NewAccount("claw-borrower")
				lender := jtx.NewAccount("claw-lender")
				for _, account := range []*jtx.Account{issuer, owner, borrower, lender} {
					env.FundAmount(account, 100_000_000_000)
				}

				var asset tx.Asset
				var deposit tx.Amount
				var amount func(tx.Amount) tx.Amount
				var token *mpttest.MPTTester
				switch tc.kind {
				case "IOU":
					jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(issuer).AllowClawback().Build()))
					asset = tx.Asset{Currency: "USD", Issuer: issuer.Address}
					amount = func(a tx.Amount) tx.Amount {
						return tx.NewIssuedAmount(a.Mantissa(), a.Exponent(), "USD", issuer.Address)
					}
					limit := tx.NewIssuedAmount(1, 20, "USD", issuer.Address)
					env.Trust(owner, limit)
					env.Trust(lender, limit)
					jtx.RequireTxSuccess(t, env.Submit(payment.NewPayment(issuer.Address, owner.Address, amount(tc.cover))))
					env.PayIOU(issuer, lender, issuer, "USD", 1_000)
					deposit = tx.NewIssuedAmount(1_000, 0, "USD", issuer.Address)
				case "MPT":
					token = mpttest.NewMPTTester(t, env, issuer, mpttest.MPTInit{Holders: []*jtx.Account{owner, lender}})
					token.Create(mpttest.CreateOpts{Flags: mpttest.TfMPTCanTransfer | mpttest.TfMPTCanClawback})
					token.Authorize(mpttest.AuthorizeOpts{Account: owner})
					token.Authorize(mpttest.AuthorizeOpts{Account: lender})
					token.Pay(issuer, owner, 1_000)
					token.Pay(issuer, lender, 1_000)
					asset = tx.Asset{MPTIssuanceID: token.IssuanceID()}
					tc.cover = token.MPTAmount(1_000)
					deposit = token.MPTAmount(1_000)
					amount = func(a tx.Amount) tx.Amount { return a }
				}
				env.Close()

				vaultSeq := env.Seq(owner)
				kind := vault.VaultKindClosedEnded
				subscription := env.NowRipple() + 30
				redemption := subscription + 1_200
				create := vault.NewVaultCreate(owner.Address, asset)
				create.Common.Fee = reserveIncrement
				create.VaultKind = &kind
				create.SubscriptionDate = &subscription
				create.RedemptionDate = &redemption
				jtx.RequireTxSuccess(t, env.Submit(create))
				vid := vaultID(owner, vaultSeq)
				jtx.RequireTxSuccess(t, env.Submit(vault.NewVaultDeposit(lender.Address, vid, deposit)))

				brokerSeq := env.Seq(owner)
				rate := uint32(1)
				set := lending.NewLoanBrokerSet(owner.Address, vid)
				set.Common.Fee = reserveIncrement
				set.CoverRateMinimum = &rate
				set.CoverRateLiquidation = &rate
				jtx.RequireTxSuccess(t, env.Submit(set))
				bid := brokerID(owner, brokerSeq)
				brokerKey := keylet.LoanBroker(owner.AccountID(), brokerSeq)
				jtx.RequireTxSuccess(t, env.Submit(lending.NewLoanBrokerCoverDeposit(owner.Address, bid, amount(tc.cover))))
				env.CloseToParentCloseTime(subscription + 1)

				loanSet := lending.NewLoanSet(borrower.Address, bid, "100")
				interest := uint32(1_000)
				interval := uint32(60)
				payments := uint32(3)
				loanSet.InterestRate = &interest
				loanSet.PaymentInterval = &interval
				loanSet.GracePeriod = &interval
				loanSet.PaymentTotal = &payments
				loanSet.GetCommon().Fee = "30"
				jtx.RequireTxSuccess(t, submitCounterSignedLoanSet(t, env, borrower, owner, loanSet))
				env.Close()

				broker := decodeLendingEntry(t, env, brokerKey)
				pseudoAddress, ok := broker["Account"].(string)
				if !ok {
					t.Fatalf("LoanBroker Account = %v, want address", broker["Account"])
				}
				pseudo := jtx.NewAccountWithAddress("claw-broker", pseudoAddress)
				beforeBalance := env.Balance(issuer)
				beforeSequence := env.Seq(issuer)
				beforeOwnerCount := env.OwnerCount(issuer)

				clawback := lending.NewLoanBrokerCoverClawback(issuer.Address)
				clawback.LoanBrokerID = &bid
				if tc.claw != nil {
					claw := amount(*tc.claw)
					clawback.Amount = &claw
				}
				result := env.Submit(clawback)
				jtx.RequireTxSuccess(t, result)
				if !result.Applied || result.Metadata == nil {
					t.Fatalf("clawback applied=%t metadata=%v, want applied with metadata", result.Applied, result.Metadata)
				}
				if got := result.Metadata.TransactionResult.String(); got != "tesSUCCESS" {
					t.Fatalf("metadata TransactionResult = %s, want tesSUCCESS", got)
				}
				if result.Fee != env.BaseFee() {
					t.Fatalf("fee = %d, want %d", result.Fee, env.BaseFee())
				}
				if got := env.Balance(issuer); got != beforeBalance-env.BaseFee() {
					t.Fatalf("issuer balance = %d, want %d", got, beforeBalance-env.BaseFee())
				}
				if got := env.Seq(issuer); got != beforeSequence+1 {
					t.Fatalf("issuer sequence = %d, want %d", got, beforeSequence+1)
				}
				if got := env.OwnerCount(issuer); got != beforeOwnerCount {
					t.Fatalf("issuer OwnerCount = %d, want %d", got, beforeOwnerCount)
				}

				want := tc.wantCover
				if cleanup {
					want = tc.wantCover32
				}
				broker = decodeLendingEntry(t, env, brokerKey)
				if want == "" {
					if _, present := broker["CoverAvailable"]; present {
						t.Fatalf("CoverAvailable = %v, want absent", broker["CoverAvailable"])
					}
					want = "0"
				}
				wantNumber, err := state.ParseXRPLNumber(want, state.MantissaScaleLarge, state.RoundToNearest)
				if err != nil {
					t.Fatalf("parse %q: %v", want, err)
				}
				requireLossNumberEqual(t, "CoverAvailable", lossNumber(t, broker, "CoverAvailable"), wantNumber)
				if tc.kind == "MPT" {
					units, err := strconv.ParseInt(want, 10, 64)
					if err != nil {
						t.Fatalf("parse %q: %v", want, err)
					}
					if !token.CheckMPTokenAmount(pseudo, units) {
						t.Fatalf("broker MPT balance differs from CoverAvailable %s", want)
					}
					return
				}
				holding := env.IOUBalance(pseudo, issuer, "USD")
				if got := holding.Compare(tx.NewIssuedAmount(wantNumber.Mantissa(), wantNumber.Exponent(), "USD", issuer.Address)); got != 0 {
					t.Fatalf("broker USD balance = %s, want %s", holding.Value(), want)
				}
			})
		}
	}
}
