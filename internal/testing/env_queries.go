package jtx

import (
	"encoding/hex"
	"fmt"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/LeJamon/go-xrpl/keylet"
)

type ledgerEntryReader interface {
	Exists(keylet.Keylet) (bool, error)
	Read(keylet.Keylet) ([]byte, error)
}

func readExistingEntry(reader ledgerEntryReader, entryKey keylet.Keylet) ([]byte, bool, error) {
	exists, err := reader.Exists(entryKey)
	if err != nil {
		return nil, false, fmt.Errorf("check ledger entry existence: %w", err)
	}
	if !exists {
		return nil, false, nil
	}
	data, err := reader.Read(entryKey)
	if err != nil {
		return nil, false, fmt.Errorf("read ledger entry: %w", err)
	}
	if data == nil {
		return nil, false, fmt.Errorf("ledger entry exists but cannot be read")
	}
	return data, true, nil
}

func readAccountRoot(reader ledgerEntryReader, accountID [20]byte) (*state.AccountRoot, bool, error) {
	data, exists, err := readExistingEntry(reader, keylet.Account(accountID))
	if err != nil || !exists {
		return nil, exists, err
	}
	accountRoot, err := state.ParseAccountRoot(data)
	if err != nil {
		return nil, false, fmt.Errorf("parse account root: %w", err)
	}
	return accountRoot, true, nil
}

func readRippleState(reader ledgerEntryReader, lineKey keylet.Keylet) (*state.RippleState, bool, error) {
	data, exists, err := readExistingEntry(reader, lineKey)
	if err != nil || !exists {
		return nil, exists, err
	}
	rippleState, err := state.ParseRippleState(data)
	if err != nil {
		return nil, false, fmt.Errorf("parse ripple state: %w", err)
	}
	return rippleState, true, nil
}

func (e *TestEnv) Balance(acc *Account) uint64 {
	e.t.Helper()
	accountRoot, exists, err := readAccountRoot(e.ledger, acc.ID)
	if err != nil {
		e.t.Fatalf("Failed to read account: %v", err)
	}
	if !exists {
		return 0
	}
	return accountRoot.Balance
}

// IOUBalance returns the IOU balance of an account for a specific currency and issuer.
// The balance is returned from the perspective of the holder (not the issuer).
// Positive means the holder has tokens, negative means they owe tokens.
func (e *TestEnv) IOUBalance(holder, issuer *Account, currency string) *state.Amount {
	e.t.Helper()

	lineKey := keylet.Line(holder.ID, issuer.ID, currency)
	rs, exists, err := readRippleState(e.ledger, lineKey)
	if err != nil {
		e.t.Fatalf("Failed to read trust line: %v", err)
	}
	if !exists {
		zero := state.NewIssuedAmountFromFloat64(0, currency, issuer.Address)
		return &zero
	}

	// Determine if holder is low or high account
	// Balance sign convention: positive means low owes high
	isLow := keylet.IsLowAccount(holder.ID, issuer.ID)

	balance := rs.Balance
	if !isLow {
		// If holder is high account, negate the balance
		// (positive balance means low owes high, so high has positive tokens)
		balance = balance.Negate()
	}

	// RippleState Balance stores zero issuer; override with actual issuer address.
	// This ensures amounts returned here can be used directly in payments.
	balance.Issuer = issuer.Address

	return &balance
}

// LookupIOUBalance returns an IOU balance and whether its trust line exists.
// Callers that assert ledger state must distinguish a missing line from a
// present zero balance; IOUBalance retains the legacy zero-on-absence behavior
// for tests that intentionally query optional holdings.
func (e *TestEnv) LookupIOUBalance(holder, issuer *Account, currency string) (*state.Amount, bool) {
	e.t.Helper()

	lineKey := keylet.Line(holder.ID, issuer.ID, currency)
	rs, exists, err := readRippleState(e.ledger, lineKey)
	if err != nil {
		e.t.Fatalf("Failed to read trust line: %v", err)
	}
	if !exists {
		return nil, false
	}

	isLow := keylet.IsLowAccount(holder.ID, issuer.ID)
	balance := rs.Balance
	if !isLow {
		balance = balance.Negate()
	}
	balance.Issuer = issuer.Address
	return &balance, true
}

// BalanceIOU returns the IOU balance of an account for a specific currency and issuer as float64.
// This is a convenience method for tests that need simple numeric comparisons.
func (e *TestEnv) BalanceIOU(holder *Account, currency string, issuer *Account) float64 {
	e.t.Helper()

	balance := e.IOUBalance(holder, issuer, currency)
	if balance == nil {
		return 0.0
	}

	return balance.Float64()
}

// Exists checks if an account exists in the ledger.
func (e *TestEnv) Exists(acc *Account) bool {
	e.t.Helper()

	accountKey := keylet.Account(acc.ID)
	exists, err := e.ledger.Exists(accountKey)
	if err != nil {
		e.t.Fatalf("Failed to check account existence: %v", err)
	}
	return exists
}

// VaultExists reports whether a vault ledger entry with the given 64-char hex
// ID exists.
func (e *TestEnv) VaultExists(id string) bool {
	e.t.Helper()
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != 32 {
		e.t.Fatalf("VaultExists: invalid vault id %q", id)
	}
	var key [32]byte
	copy(key[:], raw)
	exists, eerr := e.ledger.Exists(keylet.VaultByID(key))
	if eerr != nil {
		e.t.Fatalf("Failed to check vault existence: %v", eerr)
	}
	return exists
}

// TrustLineExists checks if a trust line exists between two accounts for a currency.
func (e *TestEnv) TrustLineExists(acc1, acc2 *Account, currency string) bool {
	e.t.Helper()

	lineKey := keylet.Line(acc1.ID, acc2.ID, currency)
	exists, err := e.ledger.Exists(lineKey)
	if err != nil {
		e.t.Fatalf("Failed to check trust line existence: %v", err)
	}
	return exists
}

// TrustLineFlags returns the flags on a trust line between two accounts.
// Returns the flags from the perspective of 'account' (which side's flags).
func (e *TestEnv) TrustLineFlags(account, counterparty *Account, currency string) uint32 {
	e.t.Helper()

	lineKey := keylet.Line(account.ID, counterparty.ID, currency)
	rs, exists, err := readRippleState(e.ledger, lineKey)
	if err != nil {
		e.t.Fatalf("Failed to read trust line: %v", err)
	}
	if !exists {
		return 0
	}

	return rs.Flags
}

// HasNoRipple checks if the account's side of the trust line has NoRipple set.
func (e *TestEnv) HasNoRipple(account, counterparty *Account, currency string) bool {
	e.t.Helper()

	lineKey := keylet.Line(account.ID, counterparty.ID, currency)
	rs, exists, err := readRippleState(e.ledger, lineKey)
	if err != nil {
		e.t.Fatalf("Failed to read trust line: %v", err)
	}
	if !exists {
		return false
	}

	// Determine if account is low or high
	isLow := keylet.IsLowAccount(account.ID, counterparty.ID)

	if isLow {
		return (rs.Flags & state.LsfLowNoRipple) != 0
	}
	return (rs.Flags & state.LsfHighNoRipple) != 0
}

// Seq returns the current sequence number for an account.
// It fatals if the account does not exist, matching rippled's Env which throws
// when querying a non-existent account.
func (e *TestEnv) Seq(acc *Account) uint32 {
	e.t.Helper()
	accountRoot, exists, err := readAccountRoot(e.ledger, acc.ID)
	if err != nil {
		e.t.Fatalf("Failed to read account: %v", err)
	}
	if !exists {
		e.t.Fatalf("Seq: account %s does not exist", acc.Name)
	}
	return accountRoot.Sequence
}

// Ledger returns the current open ledger.
func (e *TestEnv) Ledger() *ledger.Ledger {
	return e.ledger
}

// Rules returns the amendment rules committed for the current ledger view.
// Staged EnableFeature and DisableFeature changes take effect after Close.
func (e *TestEnv) Rules() *amendment.Rules {
	return e.rulesBuilder.Build()
}

// LastClosedLedger returns the most recently closed ledger (LCL), the
// parent of the current open ledger. Useful for replay-style tests that
// need to anchor on a real, fully-constructed parent ledger (e.g.,
// post-state derivation tests that replay txs from one closed ledger
// into a verified successor).
func (e *TestEnv) LastClosedLedger() *ledger.Ledger {
	return e.lastClosedLedger
}

// LedgerSeq returns the current ledger sequence number.
func (e *TestEnv) LedgerSeq() uint32 {
	return e.ledger.Sequence()
}

// MasterAccount returns the master account for the test environment.
func (e *TestEnv) MasterAccount() *Account {
	return e.accounts["master"]
}

// CredentialKeylet returns the keylet for the credential identified by subject,
// issuer and credential type. Shared by the suites that build credential SLEs.
func CredentialKeylet(subject, issuer *Account, credType string) keylet.Keylet {
	return keylet.Credential(subject.ID, issuer.ID, []byte(credType))
}

// AccountInfo returns detailed account information.
func (e *TestEnv) AccountInfo(acc *Account) *AccountInfo {
	e.t.Helper()
	accountRoot, exists, err := readAccountRoot(e.ledger, acc.ID)
	if err != nil {
		e.t.Fatalf("Failed to read account: %v", err)
	}
	if !exists {
		return nil
	}

	// Convert FirstNFTokenSequence from HasFirstNFTSeq/uint32 to *uint32
	var firstNFTSeq *uint32
	if accountRoot.HasFirstNFTSeq {
		v := accountRoot.FirstNFTokenSequence
		firstNFTSeq = &v
	}

	return &AccountInfo{
		Address:              acc.Address,
		Balance:              accountRoot.Balance,
		Sequence:             accountRoot.Sequence,
		OwnerCount:           accountRoot.OwnerCount,
		Flags:                accountRoot.Flags,
		MintedNFTokens:       accountRoot.MintedNFTokens,
		BurnedNFTokens:       accountRoot.BurnedNFTokens,
		FirstNFTokenSequence: firstNFTSeq,
		NFTokenMinter:        accountRoot.NFTokenMinter,
		RegularKey:           accountRoot.RegularKey,
		Domain:               accountRoot.Domain,
		EmailHash:            accountRoot.EmailHash,
		MessageKey:           accountRoot.MessageKey,
		WalletLocator:        accountRoot.WalletLocator,
		AccountTxnID:         accountRoot.AccountTxnID,
		HasAccountTxnID:      accountRoot.HasAccountTxnID,
		TransferRate:         accountRoot.TransferRate,
		TicketCount:          accountRoot.TicketCount,
	}
}

// AccountInfo contains account information from the ledger.
type AccountInfo struct {
	Address              string
	Balance              uint64
	Sequence             uint32
	OwnerCount           uint32
	Flags                uint32
	MintedNFTokens       uint32
	BurnedNFTokens       uint32
	FirstNFTokenSequence *uint32
	NFTokenMinter        string
	RegularKey           string
	Domain               string
	EmailHash            string
	MessageKey           string
	WalletLocator        string
	AccountTxnID         [32]byte
	HasAccountTxnID      bool
	TransferRate         uint32
	TicketCount          uint32
}

// MintedCount returns the number of NFTokens minted by this issuer.
// Reference: rippled's mintedCount() test helper.
func (e *TestEnv) MintedCount(acc *Account) uint32 {
	e.t.Helper()
	info := e.AccountInfo(acc)
	if info == nil {
		return 0
	}
	return info.MintedNFTokens
}

// BurnedCount returns the number of NFTokens burned for this issuer.
// Reference: rippled's burnedCount() test helper.
func (e *TestEnv) BurnedCount(acc *Account) uint32 {
	e.t.Helper()
	info := e.AccountInfo(acc)
	if info == nil {
		return 0
	}
	return info.BurnedNFTokens
}

// BaseFee returns the base fee in drops.
func (e *TestEnv) BaseFee() uint64 {
	return e.baseFee
}

// ReserveBase returns the base reserve in drops.
func (e *TestEnv) ReserveBase() uint64 {
	return e.reserveBase
}

// ReserveIncrement returns the reserve increment in drops.
func (e *TestEnv) ReserveIncrement() uint64 {
	return e.reserveIncrement
}

// TxInLedger returns the number of transactions applied to the current open ledger.
// This is useful for TxQ-related test assertions (e.g., checkMetrics).
func (e *TestEnv) TxInLedger() uint32 {
	return e.txInLedger
}

// EscalatedFee returns the fee (in drops) a transaction should pay to bypass
// the queue and get directly into the current open ledger. This matches
// rippled's auto-fill fee computation in TransactionSign.cpp:
//
//	escalatedFee = toDrops(openLedgerFeeLevel - 1, baseFee) + 1
//
// Reference: rippled getCurrentNetworkFee() in TransactionSign.cpp
func (e *TestEnv) EscalatedFee() uint64 {
	if e.txQueue == nil {
		return e.baseFee
	}
	feeLevel := e.txQueue.RequiredFeeLevel(e.txInLedger)
	if uint64(feeLevel) <= txq.BaseLevel {
		return e.baseFee
	}
	// fee = toDrops(feeLevel - 1, baseFee) + 1
	return txq.FeeLevel(uint64(feeLevel)-1).ToDrops(e.baseFee) + 1
}

// OpenLedgerFee returns the fee (in drops) needed to bypass the queue for a
// transaction with the given customBaseFee. This is used for batch transactions
// where the "base fee" is the batch fee (which is higher than the standard base
// fee due to signers and inner transactions).
//
// Reference: rippled Batch_test.cpp openLedgerFee():
//
//	toDrops(metrics.openLedgerFeeLevel, batchFee) + 1
func (e *TestEnv) OpenLedgerFee(customBaseFee uint64) uint64 {
	if e.txQueue == nil {
		return customBaseFee
	}
	feeLevel := e.txQueue.RequiredFeeLevel(e.txInLedger)
	if uint64(feeLevel) <= txq.BaseLevel {
		return customBaseFee
	}
	return feeLevel.ToDrops(customBaseFee) + 1
}

// OwnerCount returns the owner count for an account.
// It fatals if the account does not exist, matching rippled's Env which throws
// when querying a non-existent account.
// Reference: rippled's Env::ownerCount(account) in Env.h
func (e *TestEnv) OwnerCount(acc *Account) uint32 {
	e.t.Helper()
	info := e.AccountInfo(acc)
	if info == nil {
		e.t.Fatalf("OwnerCount: account %s does not exist", acc.Name)
	}
	return info.OwnerCount
}

// LedgerEntryExists checks if a ledger entry exists by keylet.
func (e *TestEnv) LedgerEntryExists(key keylet.Keylet) bool {
	e.t.Helper()
	exists, err := e.ledger.Exists(key)
	if err != nil {
		e.t.Fatalf("Failed to check ledger entry existence: %v", err)
	}
	return exists
}

// LedgerEntry reads a raw ledger entry by keylet.
func (e *TestEnv) LedgerEntry(key keylet.Keylet) ([]byte, error) {
	e.t.Helper()
	return e.ledger.Read(key)
}

// Limit returns the trust line limit for an account/issue.
// Returns 0 if the trust line doesn't exist.
// Reference: rippled's Env::limit(account, issue)
func (e *TestEnv) Limit(holder, issuer *Account, currency string) float64 {
	e.t.Helper()

	lineKey := keylet.Line(holder.ID, issuer.ID, currency)
	rs, exists, err := readRippleState(e.ledger, lineKey)
	if err != nil {
		e.t.Fatalf("Failed to read trust line: %v", err)
	}
	if !exists {
		return 0
	}

	// Determine which side is the holder's limit
	isLow := keylet.IsLowAccount(holder.ID, issuer.ID)
	if isLow {
		return rs.LowLimit.Float64()
	}
	return rs.HighLimit.Float64()
}

// IncLedgerSeqForAccDel closes enough ledgers so account deletion is allowed.
// rippled requires the account's sequence + 255 to be <= the current ledger sequence.
// Uses addition instead of subtraction to avoid uint32 underflow.
// Reference: rippled's incLgrSeqForAccDel() in acctdelete.h
func (e *TestEnv) IncLedgerSeqForAccDel(acc *Account) {
	e.t.Helper()

	// AccountDelete requires: seq + 255 <= LedgerSeq (i.e., seq + 255 > LedgerSeq fails)
	// Close ledgers until this condition is met.
	for e.Seq(acc)+255 > e.LedgerSeq() {
		e.Close()
	}
}

// TxQMetrics returns the current TxQ metrics. Fatals the test if TxQ is not
// configured.
// Reference: rippled TxQ::getMetrics(*env.current())
func (e *TestEnv) TxQMetrics() txq.Metrics {
	if e.txQueue == nil {
		e.t.Fatal("TxQMetrics: TxQ not configured")
	}
	return e.txQueue.Metrics(e.txInLedger)
}
