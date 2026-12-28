package payment

import (
	"bytes"
	"errors"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	ledgercore "github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
)

// maxEncodedDrops is the largest amount a serialized native amount can hold.
const maxEncodedDrops = 1<<61 - 1

// PaymentSandbox provides isolated, reversible state changes for payment processing.
// It wraps a LedgerView and tracks modifications without immediately applying them.
// Credits made during payment execution are tracked via DeferredCredits to prevent
// liquidity double-counting across different payment paths.
//
// Based on rippled's PaymentSandbox implementation.
type PaymentSandbox struct {
	// parent is the parent PaymentSandbox (nil for root sandbox)
	parent *PaymentSandbox

	// view is the underlying ledger view (used only for root sandbox)
	view tx.LedgerView

	fees          drops.Fees
	numberContext state.NumberContext

	// modifications holds modified ledger entries (key -> new data)
	modifications map[[32]byte][]byte

	// preImages holds original ledger entries before modification (for metadata)
	preImages map[[32]byte][]byte

	// insertions holds newly created ledger entries
	insertions map[[32]byte][]byte

	// deletions holds deleted ledger entry keys
	deletions map[[32]byte]bool

	// Ordered union of live insertions and modifications; avoids rescanning
	// every overlay map at each step of an offer-book walk.
	succKeys state.OrderedLedgerKeys

	// deletedFinalStates holds the final state of modified entries before deletion
	// This is needed for correct metadata generation (PreviousFields/FinalFields in DeletedNode)
	deletedFinalStates map[[32]byte][]byte

	// replaced holds keys erased and then re-inserted while the entry still
	// exists below this sandbox. The re-inserted entry is a fresh object, so it
	// must reach the view as erase+insert rather than as an in-place update.
	replaced map[[32]byte]bool

	// tab holds deferred credits for balance adjustments
	tab *DeferredCredits

	// wideBalances holds the XRP balances that do not fit an encoded AccountRoot.
	wideBalances map[[20]byte]uint64

	// dropsDestroyed tracks XRP destroyed during this sandbox's operations
	dropsDestroyed drops.XRPAmount

	// txHash is the current transaction hash (for PreviousTxnID updates)
	txHash [32]byte

	// ledgerSeq is the current ledger sequence (for PreviousTxnLgrSeq updates)
	ledgerSeq uint32

	// openLedger mirrors rippled's view.open(): true when the transaction is
	// being applied against the open ledger (local submission / TxQ retry),
	// false during closed-view consensus apply. It selects the FAILED_PROCESSING
	// TER variant (tel vs tec) in the XRP-movement balance guards.
	openLedger bool

	// fundsFailure records that an XRP-movement primitive tripped its
	// insufficient-balance guard during this sandbox's execution. It carries the
	// defensive FAILED_PROCESSING condition up to the flow/cross result layer,
	// playing the role of rippled's Throw<FlowException>(telFAILED_PROCESSING).
	fundsFailure bool
}

var _ ledgercore.AtomicWriter = (*PaymentSandbox)(nil)

// DeferredCredits tracks credits that shouldn't be spendable mid-transaction.
// This prevents consuming liquidity from one path from affecting other paths.
type DeferredCredits struct {
	// credits maps (lowAccount, highAccount, currency) -> adjustment
	credits map[deferredKey]*deferredValue
	mpt     map[[24]byte]*deferredMPTValue

	// ownerCounts tracks the maximum reserve-bearing count state seen for each account.
	ownerCounts map[[20]byte]tx.OwnerCounts
}

// deferredKey is the key for deferred credits lookup
// Accounts are stored in canonical order (low < high)
type deferredKey struct {
	low      [20]byte
	high     [20]byte
	currency string
}

// deferredValue holds the accumulated credits and original balance
type deferredValue struct {
	lowAcctCredits     tx.Amount
	highAcctCredits    tx.Amount
	lowAcctOrigBalance tx.Amount
}

type deferredMPTHolderValue struct {
	debit       uint64
	origBalance uint64
}

type deferredMPTValue struct {
	holders     map[[20]byte]*deferredMPTHolderValue
	credit      uint64
	origBalance int64
	selfDebit   uint64
}

// Adjustment represents the deferred credit adjustments for a balance lookup
type Adjustment struct {
	Debits      tx.Amount
	Credits     tx.Amount
	OrigBalance tx.Amount
}

// NewPaymentSandbox snapshots the fee schedule of the ledger being queried.
func NewPaymentSandbox(view tx.LedgerView) *PaymentSandbox {
	fees, err := state.FeesForView(view)
	if err != nil {
		fees = drops.DefaultFees()
	}
	return newPaymentSandbox(view, fees)
}

// NewPaymentSandboxForApply uses the parent ledger's schedule for the whole close.
func NewPaymentSandboxForApply(ctx *tx.ApplyContext) *PaymentSandbox {
	return newPaymentSandbox(ctx.View, ctx.Config.Fees())
}

func newPaymentSandbox(view tx.LedgerView, fees drops.Fees) *PaymentSandbox {
	return &PaymentSandbox{
		parent:             nil,
		view:               view,
		fees:               fees,
		numberContext:      tx.NumberContextForRules(view.Rules()),
		modifications:      make(map[[32]byte][]byte),
		preImages:          make(map[[32]byte][]byte),
		insertions:         make(map[[32]byte][]byte),
		deletions:          make(map[[32]byte]bool),
		deletedFinalStates: make(map[[32]byte][]byte),
		tab:                newDeferredCredits(),
	}
}

// Fees returns the schedule captured when the sandbox was created.
func (s *PaymentSandbox) Fees() drops.Fees {
	return s.fees
}

// DebugCounts returns the number of modifications, insertions, and deletions in this sandbox
func (s *PaymentSandbox) DebugCounts() (int, int, int) {
	return len(s.modifications), len(s.insertions), len(s.deletions)
}

// SetTransactionContext sets the current transaction hash and ledger sequence
// for PreviousTxnID/PreviousTxnLgrSeq updates when modifying ledger objects.
func (s *PaymentSandbox) SetTransactionContext(txHash [32]byte, ledgerSeq uint32) {
	s.txHash = txHash
	s.ledgerSeq = ledgerSeq
}

// TransactionContext returns the current transaction hash and ledger sequence
func (s *PaymentSandbox) TransactionContext() ([32]byte, uint32) {
	// Walk up the chain to find the root sandbox with the context
	if s.txHash != [32]byte{} || s.ledgerSeq != 0 {
		return s.txHash, s.ledgerSeq
	}
	if s.parent != nil {
		return s.parent.TransactionContext()
	}
	return s.txHash, s.ledgerSeq
}

// NewChildSandbox creates a child PaymentSandbox on top of a parent.
// Changes are pushed to the parent when Apply() is called.
func NewChildSandbox(parent *PaymentSandbox) *PaymentSandbox {
	txHash, ledgerSeq := parent.TransactionContext()
	return &PaymentSandbox{
		parent:             parent,
		fees:               parent.fees,
		txHash:             txHash,
		ledgerSeq:          ledgerSeq,
		openLedger:         parent.openLedger,
		numberContext:      parent.NumberContext(),
		view:               nil, // Use parent's view
		modifications:      make(map[[32]byte][]byte),
		preImages:          make(map[[32]byte][]byte),
		insertions:         make(map[[32]byte][]byte),
		deletions:          make(map[[32]byte]bool),
		deletedFinalStates: make(map[[32]byte][]byte),
		tab:                newDeferredCredits(),
	}
}

// SetOpenLedger records whether this sandbox is applying against the open
// ledger. It is set once from EngineConfig.IsViewOpen at the flow entry point
// and propagated to child sandboxes. Mirrors rippled's view.open().
func (s *PaymentSandbox) SetOpenLedger(open bool) {
	s.openLedger = open
}

// SetNumberContext installs the immutable Number context for this flow.
func (s *PaymentSandbox) SetNumberContext(numberContext state.NumberContext) {
	s.numberContext = numberContext
}

// NumberContext returns the Number context shared by every step in this flow.
func (s *PaymentSandbox) NumberContext() state.NumberContext {
	if s.parent != nil {
		return s.parent.NumberContext()
	}
	return s.numberContext
}

// IsOpenLedger reports whether this sandbox chain is applying against the open
// ledger, walking up to the root. Mirrors rippled's view.open().
func (s *PaymentSandbox) IsOpenLedger() bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.openLedger {
			return true
		}
	}
	return false
}

// markFundsFailure records that an XRP-movement primitive could not move funds
// because the sender's balance was insufficient. The flag is set on the whole
// sandbox chain up to the root so it survives even when the child sandbox that
// tripped the guard is discarded (a dry strand). This propagates the defensive
// FAILED_PROCESSING condition to the flow/cross result layer.
func (s *PaymentSandbox) markFundsFailure() {
	for cur := s; cur != nil; cur = cur.parent {
		cur.fundsFailure = true
	}
}

// HasFundsFailure reports whether an XRP-movement guard tripped anywhere in
// this sandbox chain.
func (s *PaymentSandbox) HasFundsFailure() bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.fundsFailure {
			return true
		}
	}
	return false
}

// newDeferredCredits creates a new DeferredCredits instance
func newDeferredCredits() *DeferredCredits {
	return &DeferredCredits{
		credits:     make(map[deferredKey]*deferredValue),
		mpt:         make(map[[24]byte]*deferredMPTValue),
		ownerCounts: make(map[[20]byte]tx.OwnerCounts),
	}
}

// makeKey creates a canonical key for deferred credits lookup.
// Accounts are ordered so that low < high.
func makeKey(a1, a2 [20]byte, currency string) deferredKey {
	if bytes.Compare(a1[:], a2[:]) < 0 {
		return deferredKey{low: a1, high: a2, currency: currency}
	}
	return deferredKey{low: a2, high: a1, currency: currency}
}

// Read reads a ledger entry from the sandbox or underlying view
func (s *PaymentSandbox) Read(k keylet.Keylet) ([]byte, error) {
	key := k.Key

	// Check deletions first
	if s.deletions[key] {
		return nil, nil
	}

	// Check local modifications
	if data, ok := s.modifications[key]; ok {
		if !state.MatchesKeyletType(k, data) {
			return nil, nil
		}
		return data, nil
	}

	// Check local insertions
	if data, ok := s.insertions[key]; ok {
		if !state.MatchesKeyletType(k, data) {
			return nil, nil
		}
		return data, nil
	}

	// Check parent sandbox
	if s.parent != nil {
		data, err := s.parent.Read(k)
		if err != nil || data == nil || state.MatchesKeyletType(k, data) {
			return data, err
		}
		return nil, nil
	}

	// Read from underlying view
	if s.view != nil {
		data, err := s.view.Read(k)
		if err != nil || data == nil || state.MatchesKeyletType(k, data) {
			return data, err
		}
		return nil, nil
	}

	return nil, nil
}

// Exists checks if a ledger entry exists in the sandbox or underlying view
func (s *PaymentSandbox) Exists(k keylet.Keylet) (bool, error) {
	key := k.Key
	if s.deletions[key] {
		return false, nil
	}
	if data, ok := s.modifications[key]; ok {
		return state.MatchesKeyletType(k, data), nil
	}
	if data, ok := s.insertions[key]; ok {
		return state.MatchesKeyletType(k, data), nil
	}
	if s.parent != nil {
		return s.parent.Exists(k)
	}
	if s.view != nil {
		return s.view.Exists(k)
	}
	return false, nil
}

// Insert adds a new ledger entry to the sandbox
func (s *PaymentSandbox) Insert(k keylet.Keylet, data []byte) error {
	key := k.Key
	// Copy data to avoid external mutations
	dataCopy := make([]byte, len(data))
	copy(dataCopy, data)

	// If re-inserting a previously deleted entry, check whether it existed
	// in the base view. If so, this is effectively a modification (the base
	// view still has the old entry), not a fresh insertion. Without this,
	// ApplyToView would attempt Insert on the base view and fail with
	// "entry already exists".
	// Reference: rippled OpenView::insert → if erased && existed in parent → modify
	if _, wasDeleted := s.deletions[key]; wasDeleted {
		// Check if the entry existed in the base view before this sandbox
		origData, err := s.readOriginal(k)
		if err != nil {
			return err
		}
		delete(s.deletions, key)
		s.succKeys.Add(key)
		if origData != nil {
			// Entry exists in base → treat as modification
			s.modifications[key] = dataCopy
			s.markReplaced(key)
			return nil
		}
		// Entry was inserted+deleted within this sandbox → re-insert
		s.insertions[key] = dataCopy
		return nil
	}

	s.succKeys.Add(key)
	s.insertions[key] = dataCopy
	return nil
}

// Update modifies an existing ledger entry in the sandbox
func (s *PaymentSandbox) Update(k keylet.Keylet, data []byte) error {
	key := k.Key
	// Copy data to avoid external mutations
	dataCopy := make([]byte, len(data))
	copy(dataCopy, data)

	// If it was an insertion, update the insertion
	if _, ok := s.insertions[key]; ok {
		s.succKeys.Add(key)
		s.insertions[key] = dataCopy
		return nil
	}

	// Capture pre-image if we haven't already
	if _, hasPreImage := s.preImages[key]; !hasPreImage {
		// Get the original value from parent chain or underlying view
		origData, err := s.readOriginal(k)
		if err != nil {
			return err
		}
		if origData != nil {
			preImageCopy := make([]byte, len(origData))
			copy(preImageCopy, origData)
			s.preImages[key] = preImageCopy
		}
	}

	s.succKeys.Add(key)
	s.modifications[key] = dataCopy
	return nil
}

// readOriginal reads the original value from parent chain or underlying view,
// bypassing any local modifications in this sandbox.
func (s *PaymentSandbox) readOriginal(k keylet.Keylet) ([]byte, error) {
	// If we have a parent, ask the parent for the original
	if s.parent != nil {
		return s.parent.Read(k)
	}
	// Otherwise read from the underlying view
	if s.view != nil {
		return s.view.Read(k)
	}
	return nil, nil
}

// Erase marks a ledger entry for deletion
func (s *PaymentSandbox) Erase(k keylet.Keylet) error {
	key := k.Key
	s.succKeys.Remove(key)
	if _, inserted := s.insertions[key]; inserted {
		delete(s.insertions, key)
		return nil
	}
	// If this entry was modified, save the final state before deletion
	// This is needed for correct metadata generation (PreviousFields vs FinalFields)
	if modData, ok := s.modifications[key]; ok {
		// Save the modified data as the final state before deletion
		finalCopy := make([]byte, len(modData))
		copy(finalCopy, modData)
		if s.deletedFinalStates == nil {
			s.deletedFinalStates = make(map[[32]byte][]byte)
		}
		s.deletedFinalStates[key] = finalCopy
	}
	delete(s.modifications, key)
	delete(s.insertions, key)
	delete(s.replaced, key)
	s.deletions[key] = true
	return nil
}

func (s *PaymentSandbox) markReplaced(key [32]byte) {
	if s.replaced == nil {
		s.replaced = make(map[[32]byte]bool)
	}
	s.replaced[key] = true
}

// getDeletedFinalState retrieves the final state of a deleted entry
func (s *PaymentSandbox) getDeletedFinalState(key [32]byte) []byte {
	if s.deletedFinalStates == nil {
		return nil
	}
	return s.deletedFinalStates[key]
}

// readXRPAccount reads an AccountRoot with the balance last set by
// updateXRPBalance, even when its encoding cannot hold it.
func (s *PaymentSandbox) readXRPAccount(accountID [20]byte) (*state.AccountRoot, error) {
	account, err := tx.ReadAccountRoot(s, accountID)
	if err != nil || account == nil {
		return nil, err
	}
	if balance, ok := s.wideBalances[accountID]; ok {
		account.Balance = balance
	}
	return account, nil
}

func (s *PaymentSandbox) updateXRPBalance(accountID [20]byte, account *state.AccountRoot, balance uint64) error {
	account.Balance = min(balance, maxEncodedDrops)
	data, err := state.SerializeAccountRoot(account)
	if err != nil {
		return err
	}
	if err := s.Update(keylet.Account(accountID), data); err != nil {
		return err
	}
	if balance <= maxEncodedDrops {
		delete(s.wideBalances, accountID)
		return nil
	}
	if s.wideBalances == nil {
		s.wideBalances = make(map[[20]byte]uint64)
	}
	s.wideBalances[accountID] = balance
	return nil
}

func (s *PaymentSandbox) creditXRP(accountID [20]byte, account *state.AccountRoot, drops int64) error {
	balance, err := tx.NewXRPAmount(int64(account.Balance)).AddWithNumberContext(
		tx.NewXRPAmount(drops), s.NumberContext(), state.RoundToNearest,
	)
	if err != nil {
		return err
	}
	return s.updateXRPBalance(accountID, account, uint64(balance.Drops()))
}

// AdjustDropsDestroyed records XRP that has been destroyed
func (s *PaymentSandbox) AdjustDropsDestroyed(drops drops.XRPAmount) error {
	s.dropsDestroyed = s.dropsDestroyed.Add(drops)
	return nil
}

func (s *PaymentSandbox) ApplyAtomically(apply func(ledgercore.Writer) error) error {
	staged := NewChildSandbox(s)
	if err := apply(staged); err != nil {
		return err
	}
	return staged.Apply(s)
}

// TxExists delegates to the parent sandbox or underlying view.
// Reference: rippled ReadView::txExists()
func (s *PaymentSandbox) TxExists(txID [32]byte) (bool, error) {
	if s.parent != nil {
		return s.parent.TxExists(txID)
	}
	if s.view != nil {
		return s.view.TxExists(txID)
	}
	return false, nil
}

// Rules returns the amendment rules, delegating to parent or view.
func (s *PaymentSandbox) Rules() *amendment.Rules {
	if s.parent != nil {
		return s.parent.Rules()
	}
	if s.view != nil {
		return s.view.Rules()
	}
	return nil
}

// LedgerSeq returns the building ledger sequence, delegating to parent or view.
// Falls through to the view if the parent reports 0 (e.g. a parent wrapped over
// a snapshotView with no resolved ledger), so the engine's Config.LedgerSequence
// can still surface through.
// Reference: rippled ReadView::seq().
func (s *PaymentSandbox) LedgerSeq() uint32 {
	if s.parent != nil {
		if seq := s.parent.LedgerSeq(); seq != 0 {
			return seq
		}
	}
	if s.view != nil {
		return s.view.LedgerSeq()
	}
	return 0
}

// ForEach iterates over all state entries visible from this sandbox
func (s *PaymentSandbox) ForEach(fn func(key [32]byte, data []byte) bool) error {
	// Track visited keys to avoid duplicates
	visited := make(map[[32]byte]bool)

	// Visit local insertions
	for key, data := range s.insertions {
		if s.deletions[key] {
			continue
		}
		visited[key] = true
		if !fn(key, data) {
			return nil
		}
	}

	// Visit local modifications
	for key, data := range s.modifications {
		if s.deletions[key] || visited[key] {
			continue
		}
		visited[key] = true
		if !fn(key, data) {
			return nil
		}
	}

	// Visit parent or underlying view
	if s.parent != nil {
		return s.parent.ForEach(func(key [32]byte, data []byte) bool {
			if s.deletions[key] || visited[key] {
				return true // Skip but continue iteration
			}
			return fn(key, data)
		})
	}

	if s.view != nil {
		return s.view.ForEach(func(key [32]byte, data []byte) bool {
			if s.deletions[key] || visited[key] {
				return true // Skip but continue iteration
			}
			return fn(key, data)
		})
	}

	return nil
}

// Succ returns the first entry with key > the given key.
// Combines local entries with parent/view results.
// Reference: rippled ReadView::succ()
func (s *PaymentSandbox) Succ(key [32]byte) ([32]byte, []byte, bool, error) {
	var bestKey [32]byte
	var bestData []byte
	found := false

	searchLocal := key
	for {
		k, ok := s.succKeys.Successor(searchLocal)
		if !ok {
			break
		}
		if s.deletions[k] {
			searchLocal = k
			continue
		}
		bestKey, bestData, found = k, s.modifications[k], true
		if data, ok := s.insertions[k]; ok {
			bestData = data
		}
		break
	}

	// Delegate to parent or view, looping past deleted entries.
	// When the base returns an entry that's been locally deleted,
	// we must ask for the NEXT one (using the deleted key as new search key).
	searchBase := key
	for {
		var baseKey [32]byte
		var baseData []byte
		var baseFound bool
		var err error

		if s.parent != nil {
			baseKey, baseData, baseFound, err = s.parent.Succ(searchBase)
		} else if s.view != nil {
			baseKey, baseData, baseFound, err = s.view.Succ(searchBase)
		}
		if err != nil {
			return [32]byte{}, nil, false, err
		}

		if !baseFound {
			break
		}

		if s.deletions[baseKey] {
			// This entry was deleted locally — skip it and look for the next one
			searchBase = baseKey
			continue
		}

		// Check if local data overrides base data (modification)
		if modData, ok := s.modifications[baseKey]; ok {
			baseData = modData
		}

		if !found || bytes.Compare(baseKey[:], bestKey[:]) < 0 {
			bestKey = baseKey
			bestData = baseData
			found = true
		}
		break
	}

	return bestKey, bestData, found, nil
}

// Credit records a credit from sender to receiver.
// This is called when currency moves between accounts during payment execution.
func (s *PaymentSandbox) Credit(sender, receiver [20]byte, amount tx.Amount, preCreditSenderBalance tx.Amount) {
	s.tab.credit(sender, receiver, amount, preCreditSenderBalance, s.NumberContext())
}

// CreditHook records a credit from sender to receiver.
// This is the hook interface used by View implementations to track credits.
// Reference: rippled PaymentSandbox::creditHook in PaymentSandbox.cpp
func (s *PaymentSandbox) CreditHook(sender, receiver [20]byte, amount tx.Amount, preCreditSenderBalance tx.Amount) {
	s.tab.credit(sender, receiver, amount, preCreditSenderBalance, s.NumberContext())
}

func (s *PaymentSandbox) CreditHookMPT(
	sender, receiver [20]byte,
	id [24]byte,
	amount, preCreditHolderBalance uint64,
	preCreditIssuerBalance int64,
) {
	s.tab.creditMPT(sender, receiver, id, amount, preCreditHolderBalance, preCreditIssuerBalance)
}

func (s *PaymentSandbox) IssuerSelfDebitHookMPT(id [24]byte, amount uint64, origBalance int64) {
	if amount == 0 {
		return
	}
	v, exists := s.tab.mpt[id]
	if !exists {
		v = &deferredMPTValue{
			holders:     make(map[[20]byte]*deferredMPTHolderValue),
			origBalance: origBalance,
		}
		s.tab.mpt[id] = v
	}
	v.selfDebit += amount
}

// credit records a credit in the deferred credits table
func (dc *DeferredCredits) credit(sender, receiver [20]byte, amount tx.Amount, preCreditSenderBalance tx.Amount, numberContext state.NumberContext) {
	if sender == receiver {
		return // No self-credits
	}

	// Amount should be non-negative
	if amount.IsNegative() {
		return
	}

	key := makeKey(sender, receiver, amount.Currency)
	v, exists := dc.credits[key]

	if !exists {
		// Initialize zero amounts matching the type of the credit amount.
		// XRP amounts must use native zeros to avoid type mismatch in Add/Sub.
		var zeroAmt tx.Amount
		if amount.IsNative() {
			zeroAmt = tx.NewXRPAmount(0)
		} else {
			zeroAmt = tx.NewIssuedAmount(0, -100, amount.Currency, amount.Issuer)
		}
		v = &deferredValue{
			lowAcctCredits:     zeroAmt,
			highAcctCredits:    zeroAmt,
			lowAcctOrigBalance: zeroAmt,
		}

		if bytes.Compare(sender[:], receiver[:]) < 0 {
			// sender is low account
			v.highAcctCredits = amount
			v.lowAcctOrigBalance = preCreditSenderBalance
		} else {
			// sender is high account
			v.lowAcctCredits = amount
			v.lowAcctOrigBalance = preCreditSenderBalance.Negate()
		}

		dc.credits[key] = v
	} else {
		// Only record the balance the first time
		if bytes.Compare(sender[:], receiver[:]) < 0 {
			v.highAcctCredits, _ = v.highAcctCredits.AddWithNumberContext(amount, numberContext, state.RoundToNearest)
		} else {
			v.lowAcctCredits, _ = v.lowAcctCredits.AddWithNumberContext(amount, numberContext, state.RoundToNearest)
		}
	}
}

func (dc *DeferredCredits) creditMPT(
	sender, receiver [20]byte,
	id [24]byte,
	amount, preCreditHolderBalance uint64,
	preCreditIssuerBalance int64,
) {
	if sender == receiver || amount == 0 {
		return
	}
	issuer := mptIssuer(id)
	v, exists := dc.mpt[id]
	if !exists {
		v = &deferredMPTValue{
			holders:     make(map[[20]byte]*deferredMPTHolderValue),
			origBalance: preCreditIssuerBalance,
		}
		dc.mpt[id] = v
	}

	if sender == issuer {
		v.credit += amount
		if _, exists := v.holders[receiver]; !exists {
			v.holders[receiver] = &deferredMPTHolderValue{origBalance: preCreditHolderBalance}
		}
		return
	}

	holder, exists := v.holders[sender]
	if !exists {
		holder = &deferredMPTHolderValue{origBalance: preCreditHolderBalance}
		v.holders[sender] = holder
	}
	holder.debit += amount
}

// adjustments returns the deferred credit adjustments for a balance lookup
func (dc *DeferredCredits) adjustments(main, other [20]byte, currency string) *Adjustment {
	key := makeKey(main, other, currency)
	v, exists := dc.credits[key]
	if !exists {
		return nil
	}

	if bytes.Compare(main[:], other[:]) < 0 {
		// main is low account
		return &Adjustment{
			Debits:      v.highAcctCredits,
			Credits:     v.lowAcctCredits,
			OrigBalance: v.lowAcctOrigBalance,
		}
	}

	// main is high account
	return &Adjustment{
		Debits:      v.lowAcctCredits,
		Credits:     v.highAcctCredits,
		OrigBalance: v.lowAcctOrigBalance.Negate(),
	}
}

// ownerCount records the owner count for an account
func (dc *DeferredCredits) ownerCount(id [20]byte, current, next tx.OwnerCounts) {
	v := current
	if next.MoreRestrictiveThan(v) {
		v = next
	}
	existing, exists := dc.ownerCounts[id]
	if !exists {
		dc.ownerCounts[id] = v
	} else if v.MoreRestrictiveThan(existing) {
		dc.ownerCounts[id] = v
	}
}

// getOwnerCount returns the recorded owner count for an account
func (dc *DeferredCredits) getOwnerCount(id [20]byte) (tx.OwnerCounts, bool) {
	v, ok := dc.ownerCounts[id]
	return v, ok
}

// apply merges deferred credits into another DeferredCredits
func (dc *DeferredCredits) apply(to *DeferredCredits, numberContext state.NumberContext) {
	for key, fromVal := range dc.credits {
		toVal, exists := to.credits[key]
		if !exists {
			// Copy the entire value
			to.credits[key] = &deferredValue{
				lowAcctCredits:     fromVal.lowAcctCredits,
				highAcctCredits:    fromVal.highAcctCredits,
				lowAcctOrigBalance: fromVal.lowAcctOrigBalance,
			}
		} else {
			// Accumulate credits, don't update origBalance
			toVal.lowAcctCredits, _ = toVal.lowAcctCredits.AddWithNumberContext(fromVal.lowAcctCredits, numberContext, state.RoundToNearest)
			toVal.highAcctCredits, _ = toVal.highAcctCredits.AddWithNumberContext(fromVal.highAcctCredits, numberContext, state.RoundToNearest)
		}
	}

	for id, fromVal := range dc.mpt {
		toVal, exists := to.mpt[id]
		if !exists {
			toVal = &deferredMPTValue{
				holders:     make(map[[20]byte]*deferredMPTHolderValue, len(fromVal.holders)),
				credit:      fromVal.credit,
				origBalance: fromVal.origBalance,
				selfDebit:   fromVal.selfDebit,
			}
			for account, holder := range fromVal.holders {
				copyHolder := *holder
				toVal.holders[account] = &copyHolder
			}
			to.mpt[id] = toVal
			continue
		}

		toVal.credit += fromVal.credit
		toVal.selfDebit += fromVal.selfDebit
		for account, fromHolder := range fromVal.holders {
			toHolder, exists := toVal.holders[account]
			if !exists {
				copyHolder := *fromHolder
				toVal.holders[account] = &copyHolder
				continue
			}
			toHolder.debit += fromHolder.debit
		}
	}

	for id, fromCount := range dc.ownerCounts {
		toCount, exists := to.ownerCounts[id]
		if !exists {
			to.ownerCounts[id] = fromCount
		} else if fromCount.MoreRestrictiveThan(toCount) {
			to.ownerCounts[id] = fromCount
		}
	}
}

// BalanceHook adjusts a reported balance by subtracting deferred credits.
// This prevents liquidity double-counting across payment paths.
func (s *PaymentSandbox) BalanceHook(account, issuer [20]byte, amount tx.Amount) tx.Amount {
	currency := amount.Currency

	// Initialize with zeroed amount matching the type of the input amount.
	// XRP amounts are native; IOU amounts are non-native. Mixing types in
	// Add/Sub operations causes errors, so the delta must be the same type.
	// Reference: rippled PaymentSandbox::balanceHook uses STAmount which
	// handles both native and IOU transparently.
	var delta tx.Amount
	if amount.IsNative() {
		delta = tx.NewXRPAmount(0)
	} else {
		delta = tx.NewIssuedAmount(0, -100, currency, amount.Issuer)
	}
	lastBal := amount
	minBal := amount

	// Walk up the sandbox chain
	for curSB := s; curSB != nil; curSB = curSB.parent {
		if adj := curSB.tab.adjustments(account, issuer, currency); adj != nil {
			delta, _ = delta.AddWithNumberContext(adj.Debits, s.NumberContext(), state.RoundToNearest)
			lastBal = adj.OrigBalance
			if lastBal.Compare(minBal) < 0 {
				minBal = lastBal
			}
		}
	}

	// Compute adjusted amount: min(amount, lastBal - delta, minBal)
	adjustedFromOrig, _ := lastBal.SubWithNumberContext(delta, s.NumberContext(), state.RoundToNearest)

	result := amount
	if adjustedFromOrig.Compare(result) < 0 {
		result = adjustedFromOrig
	}
	if minBal.Compare(result) < 0 {
		result = minBal
	}

	// A negative XRP balance is not an error - just return zero
	if issuer == [20]byte{} && result.IsNegative() {
		return tx.NewXRPAmount(0)
	}

	return result
}

func (s *PaymentSandbox) BalanceHookMPT(account [20]byte, id [24]byte, amount int64) int64 {
	issuer := mptIssuer(id)
	accountIsHolder := account != issuer
	var delta uint64
	lastBalance := amount
	minimumBalance := amount

	for current := s; current != nil; current = current.parent {
		adjustment, exists := current.tab.mpt[id]
		if !exists {
			continue
		}
		if accountIsHolder {
			if holder, exists := adjustment.holders[account]; exists {
				delta = addMPTDeferred(delta, holder.debit)
				lastBalance = int64(holder.origBalance)
			}
		} else {
			delta = addMPTDeferred(delta, adjustment.credit)
			lastBalance = adjustment.origBalance
		}
		minimumBalance = min(minimumBalance, lastBalance)
	}

	adjusted := min(amount, minimumBalance)
	if lastBalance <= 0 || delta >= uint64(lastBalance) {
		return 0
	}
	adjusted = min(adjusted, lastBalance-int64(delta))
	if adjusted <= 0 {
		return 0
	}
	return adjusted
}

func (s *PaymentSandbox) BalanceHookSelfIssueMPT(id [24]byte, amount int64) int64 {
	var selfDebited uint64
	lastBalance := amount
	for current := s; current != nil; current = current.parent {
		if adjustment, exists := current.tab.mpt[id]; exists {
			selfDebited = addMPTDeferred(selfDebited, adjustment.selfDebit)
			lastBalance = adjustment.origBalance
		}
	}
	if lastBalance <= 0 || selfDebited >= uint64(lastBalance) {
		return 0
	}
	return lastBalance - int64(selfDebited)
}

func addMPTDeferred(current, amount uint64) uint64 {
	if ^uint64(0)-current < amount {
		return ^uint64(0)
	}
	return current + amount
}

// OwnerCountHook returns the maximum owner count seen for an account
// during payment processing.
func (s *PaymentSandbox) OwnerCountHook(account [20]byte, count uint32) uint32 {
	return s.OwnerCountsHook(account, tx.OwnerCounts{Owner: count}).Owner
}

// OwnerCountsHook returns the maximum reserve-bearing count state seen for an
// account during payment processing.
func (s *PaymentSandbox) OwnerCountsHook(account [20]byte, counts tx.OwnerCounts) tx.OwnerCounts {
	result := counts
	for curSB := s; curSB != nil; curSB = curSB.parent {
		if adj, ok := curSB.tab.getOwnerCount(account); ok {
			if adj.MoreRestrictiveThan(result) {
				result = adj
			}
		}
	}
	return result
}

// AdjustOwnerCount records an owner count change for an account
func (s *PaymentSandbox) AdjustOwnerCount(account [20]byte, cur, next uint32) {
	s.AdjustOwnerCounts(account, tx.OwnerCounts{Owner: cur}, tx.OwnerCounts{Owner: next})
}

// AdjustOwnerCounts records a reserve-bearing count change for an account.
func (s *PaymentSandbox) AdjustOwnerCounts(account [20]byte, current, next tx.OwnerCounts) {
	s.tab.ownerCount(account, current, next)
}

// Apply merges this sandbox's changes into a parent PaymentSandbox.
// Returns an error if to is not this sandbox's parent.
func (s *PaymentSandbox) Apply(to *PaymentSandbox) error {
	if s.parent != to {
		return errors.New("PaymentSandbox.Apply: parent mismatch")
	}
	if len(s.wideBalances) > 0 {
		return errXRPBalanceOutOfRange
	}

	var reinserted map[[32]byte]bool
	for key := range s.insertions {
		if !to.deletions[key] {
			continue
		}
		original, err := to.readOriginal(keylet.Keylet{Key: key})
		if err != nil {
			return err
		}
		if reinserted == nil {
			reinserted = make(map[[32]byte]bool)
		}
		reinserted[key] = original != nil
	}

	// Apply ledger item changes
	for key := range s.deletions {
		to.succKeys.Remove(key)
		if _, inserted := to.insertions[key]; inserted {
			delete(to.insertions, key)
			delete(to.modifications, key)
			delete(to.deletedFinalStates, key)
			continue
		}
		// Before marking as deleted in parent, save the final state if we have one
		// or if parent has a modification that should become the final state
		if finalState, ok := s.deletedFinalStates[key]; ok {
			// Child has a final state for this deletion
			if to.deletedFinalStates == nil {
				to.deletedFinalStates = make(map[[32]byte][]byte)
			}
			finalCopy := make([]byte, len(finalState))
			copy(finalCopy, finalState)
			to.deletedFinalStates[key] = finalCopy
		} else if modData, ok := to.modifications[key]; ok {
			// Parent has a modification that will be deleted - save it as final state
			if to.deletedFinalStates == nil {
				to.deletedFinalStates = make(map[[32]byte][]byte)
			}
			finalCopy := make([]byte, len(modData))
			copy(finalCopy, modData)
			to.deletedFinalStates[key] = finalCopy
		}
		to.deletions[key] = true
		delete(to.modifications, key)
		delete(to.insertions, key)
		delete(to.replaced, key)
	}

	for key, data := range s.insertions {
		to.succKeys.Add(key)
		if existed, wasDeleted := reinserted[key]; wasDeleted {
			delete(to.deletions, key)
			if existed {
				to.modifications[key] = data
				to.markReplaced(key)
			} else {
				to.insertions[key] = data
			}
			continue
		}
		// If parent has this as a modification, keep it as modification
		if _, ok := to.modifications[key]; ok {
			to.modifications[key] = data
		} else {
			to.insertions[key] = data
		}
	}

	for key, data := range s.modifications {
		if to.deletions[key] {
			continue
		}
		to.succKeys.Add(key)
		if _, inserted := to.insertions[key]; inserted {
			to.insertions[key] = data
		} else {
			to.modifications[key] = data
			if s.replaced[key] {
				to.markReplaced(key)
			}
		}
	}

	// Propagate preImages (only if parent doesn't already have one)
	for key, data := range s.preImages {
		if _, hasPreImage := to.preImages[key]; !hasPreImage {
			preImageCopy := make([]byte, len(data))
			copy(preImageCopy, data)
			to.preImages[key] = preImageCopy
		}
	}

	// Propagate deletedFinalStates (only if parent doesn't already have one)
	for key, data := range s.deletedFinalStates {
		if _, hasFinalState := to.deletedFinalStates[key]; !hasFinalState {
			if to.deletedFinalStates == nil {
				to.deletedFinalStates = make(map[[32]byte][]byte)
			}
			finalCopy := make([]byte, len(data))
			copy(finalCopy, data)
			to.deletedFinalStates[key] = finalCopy
		}
	}

	// Apply deferred credits
	s.tab.apply(to.tab, s.NumberContext())

	// Apply drops destroyed
	to.dropsDestroyed = to.dropsDestroyed.Add(s.dropsDestroyed)
	return nil
}

// ApplyToView merges this sandbox's changes into an underlying LedgerView.
// This should only be called on a root sandbox (parent == nil).
func (s *PaymentSandbox) ApplyToView(view tx.LedgerView) error {
	if s.parent != nil {
		return errors.New("PaymentSandbox.ApplyToView: not a root sandbox")
	}
	if len(s.wideBalances) > 0 {
		return errXRPBalanceOutOfRange
	}

	// Apply deletions - but first apply any final state modifications
	for key := range s.deletions {
		if finalState := s.getDeletedFinalState(key); finalState != nil {
			if err := view.Update(keylet.Keylet{Key: key}, finalState); err != nil {
				return err
			}
		}
		if err := view.Erase(keylet.Keylet{Key: key}); err != nil {
			return err
		}
	}

	// Apply insertions
	for key, data := range s.insertions {
		if err := view.Insert(keylet.Keylet{Key: key}, data); err != nil {
			return err
		}
	}

	// Apply modifications
	for key, data := range s.modifications {
		k := keylet.Keylet{Key: key}
		if s.replaced[key] {
			if err := view.Erase(k); err != nil {
				return err
			}
			if err := view.Insert(k, data); err != nil {
				return err
			}
			continue
		}
		if err := view.Update(k, data); err != nil {
			return err
		}
	}

	// Apply drops destroyed
	if s.dropsDestroyed.Drops() != 0 {
		if err := view.AdjustDropsDestroyed(s.dropsDestroyed); err != nil {
			return err
		}
	}

	return nil
}

// Reset clears all changes from this sandbox
func (s *PaymentSandbox) Reset() {
	s.succKeys = nil
	s.modifications = make(map[[32]byte][]byte)
	s.preImages = make(map[[32]byte][]byte)
	s.insertions = make(map[[32]byte][]byte)
	s.deletions = make(map[[32]byte]bool)
	s.deletedFinalStates = make(map[[32]byte][]byte)
	s.replaced = nil
	s.tab = newDeferredCredits()
	s.wideBalances = nil
	s.dropsDestroyed = drops.XRPAmount(0)
}

// View returns the underlying LedgerView for this sandbox chain
func (s *PaymentSandbox) View() tx.LedgerView {
	if s.view != nil {
		return s.view
	}
	if s.parent != nil {
		return s.parent.View()
	}
	return nil
}

// Modifications returns the modifications map for debugging
func (s *PaymentSandbox) Modifications() map[[32]byte][]byte {
	return s.modifications
}

// Insertions returns the insertions map for debugging
func (s *PaymentSandbox) Insertions() map[[32]byte][]byte {
	return s.insertions
}

// Deletions returns the deletions map for debugging
func (s *PaymentSandbox) Deletions() map[[32]byte]bool {
	return s.deletions
}
