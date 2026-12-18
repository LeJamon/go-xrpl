package engine

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"sort"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/applystate"
	"github.com/LeJamon/go-xrpl/internal/tx/credential"
	"github.com/LeJamon/go-xrpl/internal/tx/invariants"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

// applyState holds the per-doApply scratch state shared between the helper
// methods extracted from doApply (payFee, consumeSeqProxy, tec/invariant
// recovery paths, etc.). It mirrors what would be member fields on rippled's
// Transactor instance during a single ::operator()() call.
type applyState struct {
	tx                  txcore.Transaction
	common              *txcore.Common
	accountID           [20]byte
	accountKey          keylet.Keylet
	account             *state.AccountRoot
	originalAccountData []byte
	fee                 uint64
	baseFee             uint64
	// chargedFee is the fee actually deducted from the payer. It equals fee on
	// the success path; recovery clamps it to the authorized spendable amount
	// (rippled Transactor::reset() — `if (fee > spendable) fee = spendable`).
	chargedFee uint64
	// externalFeeDebt carries the signed deficit when a co-signed sponsor's
	// spendable allowance exceeds its serialized balance. The account image is
	// clamped at zero while Apply runs; a destination credit can settle this
	// debt before invariant checks.
	externalFeeDebt uint64
	feePayer        feePayer
	isTicket        bool
	txHash          [32]byte
	metadata        *txcore.Metadata
	table           *applystate.ApplyStateTable
	ctx             context.Context
}

// sourceFeeCharged is the fee deducted from the source account for this tx — the
// transaction fee normally, or 0 when a delegate or sponsor pays externally.
// It feeds ApplyContext.PriorBalance.
func (st *applyState) sourceFeeCharged() uint64 {
	if st.hasExternalFeePayer() {
		return 0
	}
	return st.fee
}

// doApply applies the transaction to the ledger
// For tec results, only fee/sequence changes are applied; transaction effects are discarded.
// applied reports whether a table was committed, which the caller must not
// re-derive from result: an invariant reset can turn any committed outcome into
// tecINVARIANT_FAILED, which is applied even on a retry pass.
// Reference: rippled Transactor.cpp - tec results claim fee but don't apply effects
func (e *Engine) doApply(ctx context.Context, tx txcore.Transaction, baseFee uint64, metadata *txcore.Metadata, txHash [32]byte, snapshot *sourceAccountSnapshot) (result ter.Result, chargedFee uint64, applied bool) {
	defer func() {
		if e.stateError() != nil {
			result = ter.TefEXCEPTION
			chargedFee = 0
			applied = false
		}
	}()
	common := tx.GetCommon()
	accountID, _ := state.DecodeAccountID(common.Account)
	accountKey := keylet.Account(accountID)

	// Read sender account directly from view
	accountData, err := e.view.Read(accountKey)
	if err != nil {
		return ter.TefINTERNAL, 0, false
	}

	account, originalAccountData, err := accountRootForApply(accountData, accountID, snapshot)
	if err != nil {
		return ter.TefINTERNAL, 0, false
	}

	fee, err := e.calculateFee(tx)
	if err != nil {
		return feeErrorResult(err), 0, false
	}
	payer, payerResult := e.getFeePayer(common)
	if payerResult != ter.TesSUCCESS {
		return payerResult, 0, false
	}

	// Create ApplyStateTable for transaction-specific changes
	table := applystate.NewApplyStateTableWithErrorRecorder(e.view, txHash, e.config.LedgerSequence, e.rules(), e.stateErrors.record)

	st := &applyState{
		tx:                  tx,
		common:              common,
		accountID:           accountID,
		accountKey:          accountKey,
		account:             account,
		originalAccountData: originalAccountData,
		fee:                 fee,
		baseFee:             baseFee,
		chargedFee:          fee,
		feePayer:            payer,
		isTicket:            common.TicketSequence != nil,
		txHash:              txHash,
		metadata:            metadata,
		table:               table,
		ctx:                 ctx,
	}

	// payFee + consumeSeqProxy + AccountTxnID threading: apply pre-doApply()
	// account mutations (rippled Transactor::apply()).
	if result := e.applyPreApplyAccountChanges(st); result != ter.TesSUCCESS {
		return result, 0, false
	}

	if result := e.payExternalFeeOnTable(st, table, false); result != ter.TesSUCCESS {
		return result, 0, false
	}

	// Consume ticket BEFORE Apply, matching rippled's Transactor::apply()
	// which calls consumeSeqProxy() before doApply(). This ensures that when
	// doApply() iterates the owner directory (e.g., AccountDelete), the
	// consumed ticket is already gone.
	if st.isTicket {
		if result := e.consumeTicket(st, table); result != ter.TesSUCCESS {
			return result, 0, false
		}
	}

	// Dispatch to the per-tx-type Apply().
	e.observeApplyPhase(ApplyPhaseTransaction)
	result = e.invokeApply(st)
	if cause := e.stateError(); cause != nil {
		return ter.TefEXCEPTION, 0, false
	}

	// If tx.Apply() returned a non-applied result (tem*/tef*/ter*), discard all
	// changes: no fee is charged and no state is modified. These are typically
	// internal faults surfaced mid-apply (e.g. tefINTERNAL on a serialization or
	// read failure) that rippled would have caught earlier; discarding here keeps
	// them fee-free and side-effect-free.
	if !result.IsSuccess() && !result.IsTec() {
		return result, 0, false
	}

	// Check for oversize metadata: if the transaction touched more than 5200
	// entries, override the result to tecOVERSIZE. This prevents excessively
	// large transactions from being committed.
	// Reference: rippled Transactor.cpp lines 1111-1112:
	//   if (ctx_.size() > oversizeMetaDataCap)
	//       result = tecOVERSIZE;
	const oversizeMetaDataCap = 5200
	if table.Size() > oversizeMetaDataCap {
		result = ter.TecOVERSIZE
	}

	// For tec results, only apply fee/sequence changes, not transaction effects.
	// Reference: rippled Transactor.cpp — tec codes claim the fee but discard
	// the apply sandbox, then selectively re-apply specific cleanup operations
	// (offer removal for tecOVERSIZE/tecKILLED, credential deletion for tecEXPIRED).
	//
	// When TapFAIL_HARD is set, a tec result must do NOTHING: the sandbox is
	// discarded, no fee is charged, and no sequence is consumed. Reference:
	// rippled Transactor.cpp lines 1114-1120 —
	//   if (isTecClaim(result) && (view().flags() & tapFAIL_HARD)) {
	//       ctx_.discard(); applied = false; }
	// This takes precedence over the retry handling and the hard-fail commit.
	if result.IsTec() && (e.config.ApplyFlags&txcore.TapFAIL_HARD) != 0 {
		return result, 0, false
	}

	// When TapRETRY is set, a generic tec result is NOT applied (no fee, no
	// sequence consumed) — the tx stays in the retry queue for a later pass.
	// The four "work-on-tec" codes are the exception: rippled reapplies them
	// (fee + cleanup, applied) regardless of TapRETRY. Transactor.cpp:1121-1124
	// lists tecOVERSIZE/tecKILLED/tecINCOMPLETE/tecEXPIRED unconditionally in
	// the reapply branch; only the generic isTecClaimHardFail term is the one
	// gated on !tapRETRY (applySteps.h:49-51). So those four fall through to
	// applyTecRecovery here even under retry.
	if result.IsTec() && (e.config.ApplyFlags&txcore.TapRETRY) != 0 && !isReapplyOnRetryTec(result) {
		// Retry pass: discard all changes, don't commit fee/sequence.
		// The transaction will be retried on the next pass without TapRETRY.
		return result, 0, false
	}
	if result.IsTec() {
		r := e.applyTecRecovery(st, result)
		return r, st.chargedFee, r.IsTec()
	}

	// For success, apply all changes through the table
	// Update the source account through the table (unless erased by e.g. AccountDelete)
	if !table.IsErased(accountKey) {
		updatedData, err := state.SerializeAccountRoot(account)
		if err != nil {
			return ter.TefINTERNAL, 0, false
		}

		if err := table.Update(accountKey, updatedData); err != nil {
			return ter.TefINTERNAL, 0, false
		}
	}
	if r := e.settleExternalFeeDebt(st, table); r != ter.TesSUCCESS {
		return r, 0, false
	}

	// Run invariant checks BEFORE committing — entries are still inspectable in the table.
	// Reference: rippled Transactor::apply() — invariant check runs before ctx_->apply().
	if r, handled := e.runInvariants(st, result); handled {
		if e.stateError() != nil {
			return ter.TefEXCEPTION, 0, false
		}
		return r, st.chargedFee, r.IsTec()
	}
	if e.stateError() != nil {
		return ter.TefEXCEPTION, 0, false
	}

	r := e.finishTable(st, table, result)
	if !r.IsApplied() {
		return r, 0, false
	}
	return r, st.chargedFee, true
}

// Preclaim retains no references, so apply can take ownership after an identical second read.
func accountRootForApply(accountData []byte, accountID [20]byte, snapshot *sourceAccountSnapshot) (*state.AccountRoot, []byte, error) {
	if snapshot != nil && snapshot.account != nil &&
		snapshot.accountID == accountID && bytes.Equal(accountData, snapshot.data) {
		account := snapshot.account
		snapshot.account = nil
		return account, snapshot.data, nil
	}
	account, err := state.ParseAccountRoot(accountData)
	if err != nil {
		return nil, nil, err
	}
	return account, bytes.Clone(accountData), nil
}

// applyPreApplyAccountChanges charges the fee, consumes an account sequence,
// and updates AccountTxnID before running the transaction handler.
func (e *Engine) applyPreApplyAccountChanges(st *applyState) ter.Result {
	// Reference: rippled Transactor::payFee + consumeSeqProxy in Transactor.cpp
	if st.hasExternalFeePayer() {
		// The fee payer is updated separately by payExternalFeeOnTable.
	} else {
		// Normal transactions: fee is charged to the source account.
		st.account.Balance -= st.fee
	}

	if !st.isTicket && st.common.Sequence != nil {
		st.account.Sequence = *st.common.Sequence + 1
	}

	// Update AccountTxnID if the account has tracking enabled (field present).
	// Keyed on presence, not non-zero: a freshly-enabled asfAccountTxnID is
	// present-but-zero until this update, and rippled updates it on the very
	// next transaction.
	// Reference: rippled Transactor::apply() line 568-569:
	//   if (sle->isFieldPresent(sfAccountTxnID))
	//       sle->setFieldH256(sfAccountTxnID, ctx_.tx.getTransactionID());
	if st.account.HasAccountTxnID {
		st.account.AccountTxnID = st.txHash
	}

	// Write the fee-deducted, sequence-incremented account to the table BEFORE Apply().
	// This matches rippled's Transactor::apply() which modifies the account SLE
	// (fee deduction, sequence increment) before calling doApply().
	// Without this, reads during Apply() would see the pre-fee balance.
	preApplyData, preApplyErr := state.SerializeAccountRoot(st.account)
	if preApplyErr != nil {
		return ter.TefINTERNAL
	}
	if err := st.table.Update(st.accountKey, preApplyData); err != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

// consumeTicket removes the ticket SLE from the owner directory and decrements
// OwnerCount/TicketCount. Mirrors rippled's Transactor::ticketDelete +
// consumeSeqProxy logic for ticket-based transactions, run on the supplied
// table (the live tx table on the success path, the recovery table on the
// tec/invariant paths).
// Reference: rippled Transactor::consumeSeqProxy + Transactor::ticketDelete
// in Transactor.cpp.
func (e *Engine) consumeTicket(st *applyState, table *applystate.ApplyStateTable) ter.Result {
	if r := e.eraseTicketEntry(st, table); r != ter.TesSUCCESS {
		return r
	}
	if data, err := table.Read(st.accountKey); err == nil && data != nil {
		if account, parseErr := state.ParseAccountRoot(data); parseErr == nil {
			*st.account = *account
		}
	}
	if st.account.OwnerCount > 0 {
		st.account.OwnerCount--
	}
	if st.account.TicketCount > 0 {
		st.account.TicketCount--
	}
	preApplyData, preApplySerErr := state.SerializeAccountRoot(st.account)
	if preApplySerErr != nil {
		return ter.TefINTERNAL
	}
	if err := table.Update(st.accountKey, preApplyData); err != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

func (e *Engine) invokeApply(st *applyState) ter.Result {
	return e.invokeApplySafely(st.txHash, func() ter.Result {
		return e.invokeApplyInner(st)
	})
}

// invokeApplySafely is the shared panic boundary for normal and pseudo Apply.
// A recovered panic becomes tefEXCEPTION, so tracked changes are not committed.
func (e *Engine) invokeApplySafely(txHash [32]byte, apply func() ter.Result) (result ter.Result) {
	completed := false
	result = ter.TefEXCEPTION
	defer func() {
		recovered := recover()
		if !completed {
			e.logger.Error("transaction Apply() panic recovered, returning tefEXCEPTION",
				"txHash", fmt.Sprintf("%x", txHash), "panic", recovered)
		}
	}()
	result = apply()
	completed = true
	return result
}

func (e *Engine) invokeApplyInner(st *applyState) ter.Result {
	if !e.rules().FixCleanup3_2_0Enabled() {
		if result := checkLegacyMPTExecution(st.tx); result != ter.TesSUCCESS {
			return result
		}
	}
	sigWithMaster := txcore.SignedWithMasterKey(e.config.SkipSignatureVerification, st.common)

	ctx := &txcore.ApplyContext{
		View: st.table,
		PreclaimView: rulesView{
			ReadOnlyLedgerView: txcore.NewReadOnlyLedgerView(e.view),
			rules:              e.rules(),
		},
		Account:          st.account,
		AccountID:        st.accountID,
		Common:           st.common,
		SourceFeeCharged: st.sourceFeeCharged(),
		BaseFee:          st.baseFee,
		Config:           e.config,
		TxHash:           st.txHash,
		Metadata:         st.metadata,
		InnerInvariants:  e,
		SignedWithMaster: sigWithMaster,
		Log:              e.logger,
		Ctx:              st.ctx,
	}

	if appliable, ok := st.tx.(txcore.Appliable); ok {
		return appliable.Apply(ctx)
	}
	return ter.TefINTERNAL
}

// Legacy preflight permits full-width quantities. Keep them out of handlers
// that still use signed arithmetic, while preserving earlier preclaim results.
func checkLegacyMPTExecution(tx txcore.Transaction) ter.Result {
	fields, err := tx.Flatten()
	if err != nil {
		return ter.TefINTERNAL
	}
	if !invariants.HasOverCapMPT(fields) {
		return ter.TesSUCCESS
	}
	fields = maps.Clone(fields)
	switch tx.TxType() {
	case txcore.TypeBatch:
		// Each inner transaction reaches this check in its own apply context.
		delete(fields, "RawTransactions")
	case txcore.TypeVaultWithdraw, txcore.TypeClawback, txcore.TypeEscrowCreate:
		delete(fields, "Amount")
	case txcore.TypeCheckCreate:
		delete(fields, "SendMax")
	case txcore.TypeCheckCash:
		delete(fields, "Amount")
		delete(fields, "DeliverMin")
	case txcore.TypePayment:
		delete(fields, "Amount")
		delete(fields, "DeliverMin")
		delete(fields, "SendMax")
	}
	if invariants.HasOverCapMPT(fields) {
		return ter.TemBAD_AMOUNT
	}
	return ter.TesSUCCESS
}

// isReapplyOnRetryTec reports whether a tec returned from doApply must still be
// reapplied (fee claimed + cleanup, applied=true) even when TapRETRY is set.
// rippled lists these four codes unconditionally in the reapply branch
// (Transactor.cpp:1121-1124); the generic isTecClaimHardFail term — the part
// that suppresses a tec under tapRETRY — never covers them.
func isReapplyOnRetryTec(r ter.Result) bool {
	return r == ter.TecOVERSIZE || r == ter.TecKILLED || r == ter.TecINCOMPLETE || r == ter.TecEXPIRED
}

// applyTecRecovery implements the tec-result recovery path: discard the
// transaction sandbox, charge fee/seq/ticket, and selectively re-apply
// cleanup operations (offer removal, AMM trustline removal, expired offer
// removal, credential deletion).
// Reference: rippled Transactor.cpp lines 1108-1216 — reset() + cleanup
// helpers (removeUnfundedOffers, removeDeletedTrustLines,
// removeExpiredNFTokenOffers).
func (e *Engine) applyTecRecovery(st *applyState, result ter.Result) ter.Result {
	deleted := collectPersistentDeletions(st.table, result)
	st.metadata.DeliveredAmount = nil

	// Discard the transaction table — all doApply() side effects are lost.
	// Reference: rippled Transactor.cpp — reset() discards the sandbox.
	// (We simply don't call table.Apply(), which effectively discards it.)
	//
	// Create a fresh ApplyStateTable to track tec-specific changes
	// (fee, sequence, ticket consumption) for proper metadata generation.
	tecTable := applystate.NewApplyStateTableWithErrorRecorder(e.view, st.txHash, e.config.LedgerSequence, e.rules(), e.stateErrors.record)

	// Consume ticket through tecTable for proper metadata (DeletedNode + directory changes)
	// Reference: rippled Transactor.cpp — tec still consumes the ticket.
	if st.isTicket {
		if r := e.consumeTicketForRecovery(st, tecTable); r != ter.TesSUCCESS {
			return r
		}
	}

	// Restore account to original state, then apply only fee/sequence.
	// This discards any changes the transaction made to OwnerCount,
	// MintedNFTokens, BurnedNFTokens, etc.
	// Reference: rippled Transactor.cpp — restores original SLE on tec.
	recoveredAccount, parseErr := state.ParseAccountRoot(st.originalAccountData)
	if parseErr != nil {
		return ter.TefINTERNAL
	}
	if r := e.writeRecoveryAccount(st, tecTable, recoveredAccount); r != ter.TesSUCCESS {
		return r
	}

	// Reference: rippled Transactor.cpp reset().
	if r := e.payExternalFeeOnTable(st, tecTable, true); r != ter.TesSUCCESS {
		return r
	}

	// tecINCOMPLETE (AMMDelete): re-delete trust lines after reset so cleanup
	// owner-count changes cannot be overwritten by the recovered source account.
	if len(deleted.trustLines) > 0 {
		e.removeDeletedTrustLines(tecTable, deleted.trustLines)
	}

	// tecOVERSIZE/tecKILLED: re-delete offers that were found during processing.
	// These offers were deleted in the (now discarded) sandbox.
	// Reference: rippled Transactor.cpp lines 1198-1201: removeUnfundedOffers()
	if len(deleted.offers) > 0 {
		if r := e.removeUnfundedOffers(tecTable, deleted.offers); r != ter.TesSUCCESS {
			return r
		}
	}

	// tecEXPIRED: re-delete expired NFTokenOffers and credentials.
	// Reference: rippled Transactor.cpp lines 1203-1205: removeExpiredNFTokenOffers()
	if result == ter.TecEXPIRED {
		// Re-delete NFTokenOffers through tecTable
		replayExistingWithLimit(deleted.nftOffers, expiredNFTokenOfferRemoveLimit, func(offerKey [32]byte) bool {
			offerKL := keylet.Keylet{Key: offerKey}
			offerData, err := tecTable.Read(offerKL)
			if err != nil || offerData == nil {
				return false
			}
			deleteNFTokenOfferOnView(tecTable, offerKL)
			return true
		})

		tecCtx := &txcore.ApplyContext{
			View:             tecTable,
			Account:          recoveredAccount,
			AccountID:        st.accountID,
			Common:           st.common,
			SourceFeeCharged: st.sourceFeeCharged(),
			Config:           e.config,
			TxHash:           st.txHash,
			Metadata:         st.metadata,
			InnerInvariants:  e,
			Log:              e.logger,
			Ctx:              st.ctx,
		}
		for _, credentialKey := range deleted.credentials {
			credentialKL := keylet.Keylet{Key: credentialKey}
			credentialData, err := tecTable.Read(credentialKL)
			if err != nil || credentialData == nil {
				continue
			}
			credentialEntry, err := credential.ParseCredentialEntry(credentialData)
			if err != nil {
				continue
			}
			if result := credential.DeleteSLE(tecCtx, credentialKL, credentialEntry); result != ter.TesSUCCESS {
				e.logger.Error("failed to re-delete expired credential", "result", result)
			}
		}
	}
	if e.stateError() != nil {
		return ter.TefEXCEPTION
	}

	// Run invariant checks on the post-recovery delta BEFORE committing.
	// rippled runs checkInvariants for every applied result — tes AND every
	// tec claim — on the post-reset fee+cleanup state, escalating a violation
	// to tecINVARIANT_FAILED (and tefINVARIANT_FAILED on the fee-only retry).
	// The original tec result is passed to the checkers because their finalize
	// branches are result-aware (e.g. AccountRootsNotDeleted only enforces on
	// tesSUCCESS; NFTokenCountTracking / ValidClawback have result != tesSUCCESS
	// arms).
	// Reference: rippled Transactor.cpp:1215-1243 — applied = isTecClaim(result),
	// then checkInvariants(result, fee) with the two-pass reset escalation.
	if r, handled := e.runInvariantsOnTable(st, result, tecTable); handled {
		if e.stateError() != nil {
			return ter.TefEXCEPTION
		}
		return r
	}

	// Apply all tracked changes and generate proper metadata
	if e.stateError() != nil {
		return ter.TefEXCEPTION
	}
	return e.finishTable(st, tecTable, result)
}

const (
	unfundedOfferRemoveLimit       = 1000
	expiredNFTokenOfferRemoveLimit = 256
	maxDeletableAMMTrustLines      = 512
)

type persistentDeletions struct {
	offers      [][32]byte
	trustLines  [][32]byte
	nftOffers   [][32]byte
	credentials [][32]byte
}

func collectPersistentDeletions(table *applystate.ApplyStateTable, result ter.Result) persistentDeletions {
	var deleted persistentDeletions
	switch result {
	case ter.TecOVERSIZE, ter.TecKILLED:
		deleted.offers = collectErasedKeysOfType(table, entry.TypeOffer, isUnfundedOfferDeletion)
	case ter.TecINCOMPLETE:
		deleted.trustLines = collectErasedKeysOfType(table, entry.TypeRippleState, nil)
	case ter.TecEXPIRED:
		deleted.nftOffers = collectErasedKeysOfType(table, entry.TypeNFTokenOffer, nil)
		deleted.credentials = collectErasedKeysOfType(table, entry.TypeCredential, nil)
	}
	return deleted
}

func collectErasedKeysOfType(table *applystate.ApplyStateTable, entryType entry.Type, include func(*applystate.TrackedEntry) bool) [][32]byte {
	var keys [][32]byte
	for key, tracked := range table.GetItems() {
		if tracked.Action != applystate.ActionErase {
			continue
		}
		t, err := state.DecodeType(tracked.Original)
		if err != nil && tracked.Current != nil {
			t, err = state.DecodeType(tracked.Current)
		}
		if err == nil && t == entryType && (include == nil || include(tracked)) {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare(keys[i][:], keys[j][:]) < 0
	})
	return keys
}

func isUnfundedOfferDeletion(tracked *applystate.TrackedEntry) bool {
	before, err := state.ParseLedgerOffer(tracked.Original)
	if err != nil {
		return false
	}
	after, err := state.ParseLedgerOffer(tracked.Current)
	if err != nil {
		return false
	}
	cmp, err := before.TakerPays.CompareChecked(after.TakerPays)
	return err == nil && cmp == 0
}

func replayExistingWithLimit(keys [][32]byte, limit int, replay func([32]byte) bool) {
	replayed := 0
	for _, key := range keys {
		if !replay(key) {
			continue
		}
		replayed++
		if replayed == limit {
			return
		}
	}
}

// consumeTicketForRecovery consumes the ticket through the supplied recovery
// table. Differs from consumeTicket in that it does NOT mutate st.account or
// write the account back — the recovery path rebuilds the account from
// originalAccountData independently.
func (e *Engine) consumeTicketForRecovery(st *applyState, tecTable *applystate.ApplyStateTable) ter.Result {
	return e.eraseTicketEntry(st, tecTable)
}

// eraseTicketEntry removes the ticket SLE from the owner directory and erases
// it through the supplied table. It is the shared prologue for both
// consumeTicket (success path) and consumeTicketForRecovery (tec/invariant
// recovery path); the divergent account-mutation tail lives in the callers.
func (e *Engine) eraseTicketEntry(st *applyState, table *applystate.ApplyStateTable) ter.Result {
	ticketKey := keylet.Ticket(st.accountID, *st.common.TicketSequence)
	ownerDirKey := keylet.OwnerDir(st.accountID)
	// Read the ticket SLE to get its OwnerNode (directory page) for removal.
	ticketData, ticketErr := table.Read(ticketKey)
	if ticketErr != nil || ticketData == nil {
		return ter.TefBAD_LEDGER
	}
	ticketOwnerNode, ticketErr := state.GetOwnerNode(ticketData)
	if ticketErr != nil {
		return ter.TefBAD_LEDGER
	}
	// A ticket that cannot be removed from its owner directory leaves a stale
	// directory entry that later breaks AccountDelete; rippled's ticketDelete
	// treats this as fatal ledger corruption.
	if res, err := state.DirRemove(table, ownerDirKey, ticketOwnerNode, ticketKey.Key, true); err != nil || !res.Success {
		e.logger.Error("unable to delete Ticket from owner directory",
			"ticketKey", fmt.Sprintf("%x", ticketKey.Key), "err", err)
		return ter.TefBAD_LEDGER
	}
	if err := table.Erase(ticketKey); err != nil {
		return ter.TefINTERNAL
	}
	if e.rules().Enabled(amendment.FeatureCosign) {
		proposalKey := keylet.TransactionProposal(st.accountID, *st.common.TicketSequence)
		exists, err := table.Exists(proposalKey)
		if err != nil {
			return ter.TefBAD_LEDGER
		}
		if exists {
			if result := proposal.DeleteProposal(table, proposalKey); result != ter.TesSUCCESS {
				return result
			}
		}
	}
	return ter.TesSUCCESS
}

// removeDeletedTrustLines re-deletes the supplied AMM trust line keys through
// the recovery table.
// Reference: rippled View.cpp deleteAMMTrustLine + Transactor.cpp lines 1207-1209.
func (e *Engine) removeDeletedTrustLines(tecTable *applystate.ApplyStateTable, keys [][32]byte) {
	if len(keys) > maxDeletableAMMTrustLines {
		e.logger.Error("deleted AMM trust lines exceed recovery limit", "count", len(keys))
		return
	}
	for _, lineKey := range keys {
		lineKL := keylet.Keylet{Key: lineKey}
		lineData, readErr := tecTable.Read(lineKL)
		if readErr != nil || lineData == nil {
			continue
		}
		rs, parseErr := state.ParseRippleState(lineData)
		if parseErr != nil {
			continue
		}
		lowID, decodeErr := state.DecodeAccountID(rs.LowLimit.Issuer)
		if decodeErr != nil {
			continue
		}
		highID, decodeErr := state.DecodeAccountID(rs.HighLimit.Issuer)
		if decodeErr != nil {
			continue
		}
		lowAcctData, readErr := tecTable.Read(keylet.Account(lowID))
		if readErr != nil || lowAcctData == nil {
			e.logger.Error("failed to re-delete AMM trust line", "reason", "missing low account")
			continue
		}
		lowAcct, parseErr := state.ParseAccountRoot(lowAcctData)
		if parseErr != nil {
			e.logger.Error("failed to re-delete AMM trust line", "reason", "invalid low account")
			continue
		}
		highAcctData, readErr := tecTable.Read(keylet.Account(highID))
		if readErr != nil || highAcctData == nil {
			e.logger.Error("failed to re-delete AMM trust line", "reason", "missing high account")
			continue
		}
		highAcct, parseErr := state.ParseAccountRoot(highAcctData)
		if parseErr != nil {
			e.logger.Error("failed to re-delete AMM trust line", "reason", "invalid high account")
			continue
		}

		ammLow := lowAcct.HasAMMID()
		ammHigh := highAcct.HasAMMID()
		if ammLow == ammHigh {
			e.logger.Error("failed to re-delete AMM trust line", "reason", "invalid AMM ownership")
			continue
		}

		if result := txcore.TrustDelete(tecTable, lineKL, lowID, highID, rs.LowNode, rs.HighNode); result != ter.TesSUCCESS {
			e.logger.Error("failed to re-delete AMM trust line", "result", result)
			continue
		}

		nonAMMID := lowID
		reserveFlag := state.LsfLowReserve
		sponsor := rs.LowSponsor
		if ammLow {
			nonAMMID = highID
			reserveFlag = state.LsfHighReserve
			sponsor = rs.HighSponsor
		}
		if rs.Flags&reserveFlag == 0 {
			e.logger.Error("failed to re-delete AMM trust line", "reason", "missing reserve flag")
			continue
		}
		if err := txcore.DecreaseOwnerCountOnView(tecTable, nonAMMID, sponsor, 1); err != nil {
			e.logger.Error("failed to re-delete AMM trust line owner count", "err", err)
		}
	}
}

// removeUnfundedOffers re-deletes the supplied offer keys through the recovery
// table.
// Reference: rippled Transactor.cpp lines 1198-1201: removeUnfundedOffers().
func (e *Engine) removeUnfundedOffers(tecTable *applystate.ApplyStateTable, keys [][32]byte) ter.Result {
	result := ter.TesSUCCESS
	replayExistingWithLimit(keys, unfundedOfferRemoveLimit, func(offerKey [32]byte) bool {
		if result != ter.TesSUCCESS {
			return false
		}
		offerKL := keylet.Keylet{Key: offerKey}
		offerData, readErr := e.view.Read(offerKL)
		if readErr != nil {
			result = ter.TefINTERNAL
			return false
		}
		if offerData == nil {
			result = ter.TefBAD_LEDGER
			return false
		}
		offerObj, parseErr := state.ParseLedgerOffer(offerData)
		if parseErr != nil {
			result = ter.TefBAD_LEDGER
			return false
		}
		ownerID, decodeErr := state.DecodeAccountID(offerObj.Account)
		if decodeErr != nil {
			result = ter.TefBAD_LEDGER
			return false
		}
		success, deleteErr := state.DeleteOffer(tecTable, offerKL, offerObj)
		if deleteErr != nil {
			result = ter.TefINTERNAL
			return false
		}
		if !success {
			result = ter.TefBAD_LEDGER
			return false
		}
		if err := txcore.DecreaseOwnerCountOnView(tecTable, ownerID, offerObj.Sponsor, 1); err != nil {
			result = ter.TefINTERNAL
			return false
		}
		return true
	})
	return result
}

// writeRecoveryAccount charges the fee and consumes the sequence or ticket
// on the restored account.
// Reference: rippled Transactor.cpp reset() lines 998-1052.
func (e *Engine) writeRecoveryAccount(st *applyState, tecTable *applystate.ApplyStateTable, recoveredAccount *state.AccountRoot) ter.Result {
	if st.isTicket {
		if data, err := tecTable.Read(st.accountKey); err == nil && data != nil {
			if account, parseErr := state.ParseAccountRoot(data); parseErr == nil {
				recoveredAccount = account
			}
		}
	}
	// An external delegate or sponsor pays instead of the source account.
	// Reference: rippled Transactor.cpp reset().
	if !st.hasExternalFeePayer() {
		// Clamp the fee to the payer's balance. rippled Transactor::reset()
		// (Transactor.cpp:1027) does `if (fee > balance) fee = balance`, so a
		// payer that cannot cover the full fee is charged everything it has and
		// left at zero — never underflowed. tecINSUFF_FEE (non-zero balance below
		// the fee on a closed ledger) reaches here, so the clamp is load-bearing.
		fee := min(st.fee, recoveredAccount.Balance)
		st.chargedFee = fee
		recoveredAccount.Balance -= fee
	}
	if !st.isTicket && st.common.Sequence != nil {
		recoveredAccount.Sequence = *st.common.Sequence + 1
	}
	// Apply ticket consumption OwnerCount and TicketCount decreases.
	if st.isTicket && recoveredAccount.OwnerCount > 0 {
		recoveredAccount.OwnerCount--
	}
	if st.isTicket && recoveredAccount.TicketCount > 0 {
		recoveredAccount.TicketCount--
	}
	// Do NOT update sfAccountTxnID on the tec path. rippled updates it in the
	// apply() preamble (Transactor.cpp:568) BEFORE doApply(); on a tec that
	// whole preamble is rolled back by reset() (Transactor.cpp:1001
	// ctx_.discard()), which then re-applies only sfBalance (fee) and
	// sfSequence — never sfAccountTxnID. So a tec leaves AccountTxnID at its
	// prior value. recoveredAccount is re-parsed from the original account, so
	// simply not touching it preserves that prior value, matching rippled.
	// (Updating it here forked account metadata on tec txs from asfAccountTxnID
	// accounts — transaction_hash diverged while account_hash matched.)

	updatedData, err := state.SerializeAccountRoot(recoveredAccount)
	if err != nil {
		return ter.TefINTERNAL
	}

	// Update account through tecTable for proper metadata diff generation
	if err := tecTable.Update(st.accountKey, updatedData); err != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

// runInvariants checks invariants on the transaction's tracked entries. Returns
// (result, true) when an invariant violation has been handled (recovery path
// taken or escalation to tefINVARIANT_FAILED), and (zero, false) when the
// transaction passes invariants and may continue to the normal commit.
// Reference: rippled Transactor.cpp:1218-1238 — invariant check runs after
// per-tx apply; on violation calls reset(fee) and re-checks invariants on the
// fee-only state.
//
// AMM invariants in particular drive XRPLNumber arithmetic, which panics on
// overflow / NaN. A panic here is treated as an invariant violation: discard
// the sandbox and charge fee via applyInvariantViolation. This matches
// rippled ApplyContext.cpp:97-148 checkInvariantsHelper, which wraps the
// invariant visit/finalize in `try { ... } catch (std::exception const&) {
// return failInvariantCheck(result); }` — failInvariantCheck returns
// tecINVARIANT_FAILED on the first pass (charges fee, retries on fee-only
// state) and tefINVARIANT_FAILED on the second pass (no-op, no fee).
func (e *Engine) runInvariants(st *applyState, result ter.Result) (r ter.Result, handled bool) {
	return e.runInvariantsOnTable(st, result, st.table)
}

// runInvariantsOnTable checks invariants against the supplied table — the tes
// path passes st.table (the apply sandbox), the tec-recovery path passes its
// tecTable (the fee + cleanup delta). result is the transaction's pre-invariant
// result (tesSUCCESS or the original tec); it is forwarded to the checkers,
// whose finalize branches are result-aware. Returns (result, true) when a
// violation has been handled (escalated via applyInvariantViolation) and
// (zero, false) when the entries pass and the caller may commit `table`.
func (e *Engine) runInvariantsOnTable(st *applyState, result ter.Result, table *applystate.ApplyStateTable) (r ter.Result, handled bool) {
	e.observeApplyPhase(ApplyPhaseInvariants)
	defer func() {
		if rec := recover(); rec != nil {
			e.logger.Error("invariant check panic recovered, returning tecINVARIANT_FAILED",
				"txHash", fmt.Sprintf("%x", st.txHash), "panic", rec)
			txDeclaredFee := parseTxDeclaredFee(st.tx, st.fee)
			r = e.resetToFeeClaim(st, ter.TecINVARIANT_FAILED, txDeclaredFee)
			handled = true
		}
	}()
	invEntries := table.CollectEntries()
	txDeclaredFee := parseTxDeclaredFee(st.tx, st.fee)
	// The XRP-conservation checks compare the net balance delta against the fee
	// ACTUALLY charged (st.chargedFee). Rippled passes the fee selected by reset()
	// into checkInvariants (Transactor.cpp:1195, 1222); passing the unclamped
	// declared fee would make XRPNotCreated see a phantom imbalance when recovery
	// caps the authorized allowance.
	violation := invariants.CheckInvariants(wrapTxForInvariantsWithContext(st.tx, invariantsContextForApply(st, e.config.ParentCloseTime)), invariants.Result(result), st.chargedFee, txDeclaredFee, invEntries, invariants.WithParentCloseTime(table, e.config.ParentCloseTime), e.rules(), e.config.NumberContext())
	if violation == nil && st.externalFeeDebt != 0 {
		violation = &invariants.InvariantViolation{
			Name:    "XRPBalanceChecks",
			Message: fmt.Sprintf("external fee payer remains short by %d drops", st.externalFeeDebt),
		}
	}
	if violation == nil && e.invariantViolationHook != nil {
		violation = e.invariantViolationHook(result, table)
	}
	if violation == nil {
		return ter.Result(0), false
	}
	// Invariant violation: discard all doApply() side effects and apply only
	// fee deduction + sequence increment, just like the tec recovery path.
	// Reference: rippled Transactor::apply() lines 1224-1238 — on tecINVARIANT_FAILED,
	// calls reset(fee) which discards the sandbox, then re-applies fee/seq only.
	e.logger.Error("invariant violation, returning tecINVARIANT_FAILED",
		"txHash", fmt.Sprintf("%x", st.txHash),
		"invariant", violation.Name,
		"detail", violation.Message)
	return e.resetToFeeClaim(st, ter.TecINVARIANT_FAILED, txDeclaredFee), true
}

// CheckInnerInvariants runs the invariant pass for a single Batch inner
// transaction against its own delta, mirroring rippled where each inner tx
// flows through full apply() with its own checkInvariants on its perTxBatchView
// (apply.cpp:189-207, Transactor.cpp:1218-1238). It returns the result the inner
// transaction should carry: the supplied result when invariants pass, or an
// invariant-failed code when they do not.
//
// innerTable is the inner tx's isolated delta (the batch's perTxTable), which
// has NOT yet been committed to the batch view. The fee charged on that delta is
// zero for batch inner txs, since the outer Batch pays the whole batch fee. On
// violation the caller discards the inner delta and consumes only
// the inner sequence, so this helper does not mutate state; it reproduces
// rippled's two-pass escalation purely to choose between tec and tef: the first
// pass yields tecINVARIANT_FAILED, and a second pass on the (post-discard,
// fee-only) state yields tefINVARIANT_FAILED if it still violates.
//
// A panic from CheckInvariants (e.g. AMM XRPLNumber overflow) is treated as a
// violation, matching rippled's checkInvariantsHelper catch-all.
func (e *Engine) CheckInnerInvariants(innerTx txcore.Transaction, result ter.Result, innerTable txcore.LedgerView) (r ter.Result) {
	e.observeApplyPhase(ApplyPhaseInvariants)
	defer func() {
		if rec := recover(); rec != nil {
			e.logger.Error("inner invariant check panic recovered, returning tecINVARIANT_FAILED",
				"panic", rec)
			r = ter.TecINVARIANT_FAILED
		}
	}()

	// innerTable is always the batch's *applystate.ApplyStateTable; the param is
	// typed as the LedgerView interface only so the InnerInvariantChecker seam
	// stays free of the applystate package. Recover the concrete table for
	// CollectEntries. The !ok path cannot fire for any in-tree caller — it is
	// defensive tecINTERNAL should that contract ever be violated.
	table, ok := innerTable.(*applystate.ApplyStateTable)
	if !ok {
		return ter.TecINTERNAL
	}

	declaredFee := parseTxDeclaredFee(innerTx, innerFeeNone)
	wrapped := wrapTxForInvariantsWithContext(innerTx, invariantsTxContext{currentCloseTime: e.config.ParentCloseTime, currentCloseTimeKnown: true})
	rules := e.rules()

	if invariants.CheckInvariants(wrapped, invariants.Result(result), innerFeeNone, declaredFee, table.CollectEntries(), invariants.WithParentCloseTime(table, e.config.ParentCloseTime), rules, e.config.NumberContext()) == nil {
		return result
	}

	// First pass violated: rippled resets to a fee-only state and re-checks.
	// The inner tx carries no fee, so the reset state has an empty delta; a
	// second violation there escalates to tefINVARIANT_FAILED.
	feeOnly := applystate.NewApplyStateTableWithErrorRecorder(e.view, [32]byte{}, e.config.LedgerSequence, rules, e.stateErrors.record)
	if invariants.CheckInvariants(wrapped, invariants.Result(ter.TecINVARIANT_FAILED), innerFeeNone, declaredFee, feeOnly.CollectEntries(), invariants.WithParentCloseTime(feeOnly, e.config.ParentCloseTime), rules, e.config.NumberContext()) != nil {
		return ter.TefINVARIANT_FAILED
	}
	return ter.TecINVARIANT_FAILED
}

// innerFeeNone is the fee charged on a Batch inner transaction's delta. Inner
// txs declare and pay no fee — the outer Batch transaction pays the whole batch
// fee — so XRPNotCreated/TransactionFeeCheck see zero on the inner delta.
const innerFeeNone uint64 = 0

// resetToFeeClaim discards the original effects and verifies the fee-only ledger delta.
func (e *Engine) resetToFeeClaim(st *applyState, claim ter.Result, txDeclaredFee uint64) (result ter.Result) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("invariant recovery panic — escalating to tefINVARIANT_FAILED",
				"txHash", fmt.Sprintf("%x", st.txHash), "panic", r)
			result = ter.TefINVARIANT_FAILED
		}
	}()
	st.metadata.DeliveredAmount = nil
	// Don't call table.Apply() — discard all transaction effects.
	// Create a fresh tecTable for fee-only changes.
	feeTable := applystate.NewApplyStateTableWithErrorRecorder(e.view, st.txHash, e.config.LedgerSequence, e.rules(), e.stateErrors.record)

	if st.isTicket {
		if r := e.consumeTicketForRecovery(st, feeTable); r != ter.TesSUCCESS {
			return r
		}
	}

	// Restore account to original state, then apply only fee/sequence.
	account, err := state.ParseAccountRoot(st.originalAccountData)
	if err != nil {
		return ter.TefINTERNAL
	}
	if r := e.writeRecoveryAccount(st, feeTable, account); r != ter.TesSUCCESS {
		return r
	}

	if r := e.payExternalFeeOnTable(st, feeTable, true); r != ter.TesSUCCESS {
		return r
	}
	if e.stateError() != nil {
		return ter.TefEXCEPTION
	}

	// Second invariant check on fee-only state.
	// Reference: rippled Transactor.cpp lines 1234-1238
	// If fee-only state also violates invariants, escalate to tefINVARIANT_FAILED
	// and do NOT apply anything (transaction is completely rejected).
	invEntries2 := feeTable.CollectEntries()
	violation2 := invariants.CheckInvariants(wrapTxForInvariantsWithContext(st.tx, invariantsContextForApply(st, e.config.ParentCloseTime)), invariants.Result(claim), st.chargedFee, txDeclaredFee, invEntries2, invariants.WithParentCloseTime(feeTable, e.config.ParentCloseTime), e.rules(), e.config.NumberContext())
	if violation2 == nil && st.externalFeeDebt != 0 {
		violation2 = &invariants.InvariantViolation{
			Name:    "XRPBalanceChecks",
			Message: fmt.Sprintf("external fee payer remains short by %d drops", st.externalFeeDebt),
		}
	}
	if violation2 == nil && e.invariantViolationHook != nil {
		violation2 = e.invariantViolationHook(claim, feeTable)
	}
	if violation2 != nil {
		// The fee-only recovery itself still violates a protocol invariant, so
		// rippled rejects the transaction without charging the tentative fee.
		st.chargedFee = 0
		return ter.TefINVARIANT_FAILED
	}

	if e.stateError() != nil {
		return ter.TefEXCEPTION
	}
	if claim == ter.TecOVERSIZE {
		if r := e.commitTable(st, feeTable, claim); r != claim {
			st.chargedFee = 0
			return r
		}
		return claim
	}
	return e.finishTable(st, feeTable, claim)
}

func (e *Engine) finishTable(st *applyState, table *applystate.ApplyStateTable, result ter.Result) ter.Result {
	if r := e.commitTable(st, table, result); r != ter.TefTOO_BIG {
		return r
	}
	return e.resetToFeeClaim(st, ter.TecOVERSIZE, parseTxDeclaredFee(st.tx, st.fee))
}

func (e *Engine) commitTable(st *applyState, table *applystate.ApplyStateTable, result ter.Result) ter.Result {
	if !e.config.IsViewOpen() || e.config.ApplyFlags&txcore.TapDRY_RUN != 0 {
		oversize, err := metadataExceedsVLLimit(table, st.metadata, result)
		if err != nil {
			return ter.TefINTERNAL
		}
		if oversize {
			return ter.TefTOO_BIG
		}
	}
	generated, err := e.applyTable(table, st.chargedFee)
	if err != nil {
		return ter.TefINTERNAL
	}
	st.metadata.AffectedNodes = generated.AffectedNodes
	return result
}

// metadataNodeOverheadBound over-approximates what one table item adds to the
// metadata beyond its original and current images (node wrapper, LedgerIndex,
// field groups, threading fields and owner nodes created only to thread it).
const metadataNodeOverheadBound = 1024

// metadataExceedsVLLimit reports whether the metadata this table would commit
// with result serializes longer than txcore.MaxVLLength. A cheap upper bound
// skips the exact preview for all but very large tables.
func metadataExceedsVLLimit(table *applystate.ApplyStateTable, metadata *txcore.Metadata, result ter.Result) (bool, error) {
	bound := int64(metadataNodeOverheadBound)
	for _, item := range table.GetItems() {
		bound += int64(len(item.Original)) + int64(len(item.Current)) + metadataNodeOverheadBound
		if bound > txcore.MaxVLLength {
			break
		}
	}
	if bound <= txcore.MaxVLLength {
		return false, nil
	}
	preview, err := table.Preview()
	if err != nil {
		return false, err
	}
	meta := *metadata
	meta.AffectedNodes = preview.AffectedNodes
	meta.TransactionResult = result
	blob, err := txcore.SerializeMetadata(&meta)
	if err != nil {
		return false, err
	}
	return len(blob) > txcore.MaxVLLength, nil
}

func (e *Engine) applyTable(table *applystate.ApplyStateTable, fee uint64) (*txcore.Metadata, error) {
	if !e.config.IsViewOpen() {
		if err := table.AdjustDropsDestroyed(drops.XRPAmount(fee)); err != nil {
			return nil, err
		}
	}
	if e.config.ApplyFlags&txcore.TapDRY_RUN != 0 {
		return table.Preview()
	}
	if e.config.IsViewOpen() {
		// Keep diagnostic metadata without committing its threading to the open view.
		return table.PreviewAndApplyUnthreaded()
	}
	return table.Apply()
}
