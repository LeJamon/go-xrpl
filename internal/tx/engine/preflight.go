package engine

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/invariants"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/sigcache"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// preflight performs initial validation on the transaction.
// Mirrors rippled Transactor::preflight() which composes preflight0/preflight1/preflight2
// and the per-tx-type preflight. The blocks below are extracted helpers so this
// top-level function reads as a high-level pipeline.
func (e *Engine) preflight(tx txcore.Transaction) (result ter.Result) {
	return e.preflightWithFlags(tx, e.config.ApplyFlags)
}

func (e *Engine) preflightWithFlags(tx txcore.Transaction, flags txcore.ApplyFlags) (result ter.Result) {
	// Any panic reachable from crafted transaction fields — most commonly an
	// IOUAmount / XRPLNumber arithmetic overflow on adversarial data — is
	// recovered and surfaced as tefEXCEPTION so it can never terminate the node.
	// A tef* result is never included in a ledger, so there is no consensus
	// impact. Mirrors rippled applySteps.cpp preflight() wrapping
	// invoke_preflight in try{...}catch(std::exception){ {tefEXCEPTION} }.
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("transaction preflight panic recovered, returning tefEXCEPTION",
				"txType", tx.TxType().String(), "panic", r)
			result = ter.TefEXCEPTION
		}
	}()

	common := tx.GetCommon()
	rules := e.rules()
	currentTxID, currentTxIDErr := txcore.ComputeCurrentTransactionHash(tx)
	_, flagsAware := tx.(txcore.FlagsAwarePreflighter)
	_, flagsSigAware := tx.(txcore.FlagsAwareSigValidatedPreflighter)
	cacheable := currentTxIDErr == nil && (!flagsAware && !flagsSigAware || flags == txcore.TapNONE)

	// The cached verdict has no apply flags in its key. A flags-aware
	// transactor can reuse it only under the default flags.
	if !cacheable || !common.PreflightVerified(rules, currentTxID) {
		if result := e.preflightStructureWithFlags(tx, common, flags); result != ter.TesSUCCESS {
			return result
		}
		if cacheable {
			common.MarkPreflightVerified(rules, currentTxID)
		}
	}
	if flags&txcore.TapDRY_RUN != 0 {
		if err := txcore.CheckSimulateKeys(&common.SigningPubKey, common.TxnSignature, common.Signers, common.HasField("Signers")); err != nil {
			return parseValidationError(err)
		}
	}

	// preflight2 — cryptographic signature verification runs LAST, after the
	// type-specific checks, mirroring rippled where preflight2()'s checkValidity
	// is the final step of every tx's preflight(). A transaction that is both
	// malformed and mis-signed therefore surfaces its type-specific tem* code,
	// not the signature code.
	if result := e.verifySignaturesWithFlags(tx, flags); result != ter.TesSUCCESS {
		return result
	}

	// preflightSigValidated — a per-type stage rippled runs AFTER preflight2's
	// signature verification (Transactor::invokePreflight). A check placed here
	// (EscrowFinish's CredentialIDs shape check) is therefore trumped by a
	// bad-signature temINVALID, not the reverse. Reached only once verifySignatures
	// succeeds, exactly as rippled reaches it only once preflight2 passes.
	if svp, ok := tx.(txcore.FlagsAwareSigValidatedPreflighter); ok {
		if err := svp.PreflightSigValidatedWithFlags(rules, flags); err != nil {
			return parseValidationError(err)
		}
	} else if svp, ok := tx.(txcore.SigValidatedPreflighter); ok {
		if err := svp.PreflightSigValidated(rules); err != nil {
			return parseValidationError(err)
		}
	}

	return ter.TesSUCCESS
}

// preflightStructure runs the ledger-state-independent preflight checks in
// rippled's invokePreflight order: the amendment gate and T::checkExtraFeatures,
// then preflight1 (which invokes preflight0), then the per-type preflight body.
// Reference: rippled Transactor.h Transactor::invokePreflight<T>.
func (e *Engine) preflightStructure(tx txcore.Transaction, common *txcore.Common) ter.Result {
	return e.preflightStructureWithFlags(tx, common, e.config.ApplyFlags)
}

func (e *Engine) preflightStructureWithFlags(tx txcore.Transaction, common *txcore.Common, flags txcore.ApplyFlags) ter.Result {
	rules := e.rules()
	if tx.TxType() == txcore.TypeClawback {
		if err := txcore.ValidateTransactionTemplateAllowlist(tx); err != nil {
			return ter.TemMALFORMED
		}
	}

	// The transactions.macro amendment gate (rippled Permission::getTxFeature →
	// temDISABLED) is the FIRST check, before checkExtraFeatures and preflight1,
	// so a disabled tx type is rejected before any NetworkID/account/fee TER.
	for _, featureID := range tx.RequiredAmendments() {
		if !rules.Enabled(featureID) {
			return ter.TemDISABLED
		}
	}

	// T::checkExtraFeatures runs before preflight1's common checks (see
	// ExtraFeaturesChecker).
	if result := checkExtraFeatures(tx, rules); result != ter.TesSUCCESS {
		return result
	}

	// preflight1 (which itself runs preflight0).
	if result := e.preflight1(tx, common, rules, false); result != ter.TesSUCCESS {
		return result
	}

	// preflightUniversal — after preflight1 and before T::preflight, reject a
	// transaction carrying a non-canonical native or MPT amount in any field
	// (rippled Transactor::preflightUniversal, gated on fixCleanup3_2_0).
	if hasInvalidAmount(tx, rules) {
		return ter.TemBAD_AMOUNT
	}

	// T::preflight — the tx-type-specific body.
	if result := e.runTypePreflight(tx, rules, flags); result != ter.TesSUCCESS {
		return result
	}
	if outer, ok := tx.(txcore.BatchInnerPreflightRunner); ok {
		if err := outer.PreflightInnerTransactions(rules, func(inner txcore.Transaction) ter.Result {
			return e.preflightInnerWithFlags(inner, flags)
		}); err != nil {
			return parseValidationError(err)
		}
	}

	return ter.TesSUCCESS
}

// preflight1 runs rippled Transactor::preflight1 (which invokes preflight0) in
// its exact order: delegate → preflight0 (NetworkID, flags mask) → account →
// fee → signing-key shape → ticket+AccountTxnID → inner-batch flag validation
// → Sponsor field validation.
// Reference: rippled Transactor.cpp preflight1/preflight0.
func (e *Engine) preflight1(tx txcore.Transaction, common *txcore.Common, rules *amendment.Rules, hasParentBatch bool) ter.Result {
	// The delegate check precedes preflight0 (and thus the NetworkID checks).
	if result := checkDelegate(tx, common, rules); result != ter.TesSUCCESS {
		return result
	}
	// preflight0: NetworkID canonicality then the flags mask.
	if result := e.preflight0(tx, common, rules); result != ter.TesSUCCESS {
		return result
	}
	// Zero/empty source account.
	if result := checkAccountPresent(common); result != ter.TesSUCCESS {
		return result
	}
	// Malformed fee — before the signing-key shape check.
	if result := e.validateFee(common); result != ter.TesSUCCESS {
		return result
	}
	// A non-empty SigningPubKey of an invalid key type.
	if err := txcore.CheckSigningKeys(common.SigningPubKey, common.Signers, false, rules); err != nil {
		return parseValidationError(err)
	}
	// Sequence presence (go-xrpl defensive) and the ticket+AccountTxnID rule.
	if result := e.preflightSequence(common, hasParentBatch); result != ter.TesSUCCESS {
		return result
	}
	if result := preflightInnerBatchFlag(common, rules, hasParentBatch); result != ter.TesSUCCESS {
		return result
	}
	if result := checkSponsorFields(tx, common, rules); result != ter.TesSUCCESS {
		return result
	}
	if rules.Enabled(amendment.FeatureFixCleanup3_5_0) && !txcore.ArrayElementsValid(tx) {
		return ter.TemMALFORMED
	}
	return ter.TesSUCCESS
}

// preflight0 mirrors rippled preflight0 for the regular (non-pseudo) path: the
// NetworkID canonicality check followed by the flags mask. The pseudo path, the
// pseudo/tfInnerBatchTxn guard, and the zero-txID guard live elsewhere
// (pseudoPreflight and ApplyWithContext respectively).
// Reference: rippled Transactor.cpp preflight0.
func (e *Engine) preflight0(tx txcore.Transaction, common *txcore.Common, rules *amendment.Rules) ter.Result {
	if result := e.validateNetworkID(common); result != ter.TesSUCCESS {
		return result
	}
	return checkFlagsMask(tx, common, rules)
}

// checkFlagsMask rejects a transaction whose flags intersect its type's
// invalid-flags mask with temINVALID_FLAG, mirroring rippled preflight0's
// `tx.getFlags() & T::getFlagsMask(ctx)`. A type opts in via FlagsMasker; a type
// that does not implement it gets no engine-level flag rejection (the universal
// mask would reject every valid type-specific flag). Reused by preflight0 and
// preflightInner so inner batch transactions get the same mask rippled applies
// via the per-inner invokePreflight.
func checkFlagsMask(tx txcore.Transaction, common *txcore.Common, rules *amendment.Rules) ter.Result {
	if fm, ok := tx.(txcore.FlagsMasker); ok {
		if common.GetFlags()&fm.GetFlagsMask(rules) != 0 {
			return ter.TemINVALID_FLAG
		}
	}
	return ter.TesSUCCESS
}

// checkExtraFeatures runs a type's ExtraFeaturesChecker (rippled
// T::checkExtraFeatures), which gates amendment-dependent tem*/temDISABLED
// rejections ahead of preflight1's common checks. Reused by the outer structure
// preflight and preflightInner.
func checkExtraFeatures(tx txcore.Transaction, rules *amendment.Rules) ter.Result {
	if efc, ok := tx.(txcore.ExtraFeaturesChecker); ok {
		if err := efc.CheckExtraFeatures(rules); err != nil {
			return parseValidationError(err)
		}
	}
	return ter.TesSUCCESS
}

// checkPreflightRules runs a type's RulesPreflighter (the amendment-gated tem*
// checks of rippled's T::preflight body) after Validate(). Reused by the outer
// structure preflight and preflightInner.
func checkPreflightRules(tx txcore.Transaction, rules *amendment.Rules) ter.Result {
	if rp, ok := tx.(txcore.RulesPreflighter); ok {
		if err := rp.PreflightRules(rules); err != nil {
			return parseValidationError(err)
		}
	}
	return ter.TesSUCCESS
}

func (e *Engine) runTypePreflight(tx txcore.Transaction, rules *amendment.Rules, flags txcore.ApplyFlags) ter.Result {
	if batch, ok := tx.(txcore.BatchInnerPreflightRunner); ok {
		if err := batch.ValidateBatchOuter(); err != nil {
			return parseValidationError(err)
		}
		return checkPreflightRules(tx, rules)
	}
	if fp, ok := tx.(txcore.FlagsAwarePreflighter); ok {
		if err := fp.PreflightWithFlags(rules, flags); err != nil {
			return parseValidationError(err)
		}
		return ter.TesSUCCESS
	}
	if rp, ok := tx.(txcore.RulesAwarePreflighter); ok {
		if err := rp.PreflightWithRules(rules); err != nil {
			return parseValidationError(err)
		}
		return ter.TesSUCCESS
	}
	if err := tx.Validate(); err != nil {
		return parseValidationError(err)
	}
	if proposalCreate, ok := tx.(*proposal.TransactionProposalCreate); ok {
		if err := proposalCreate.PreflightWith(rules, proposal.PreflightFunc(func(inner txcore.Transaction) ter.Result {
			return e.preflightWithFlags(inner, txcore.TapDRY_RUN|txcore.TapProposal)
		})); err != nil {
			return parseValidationError(err)
		}
		return ter.TesSUCCESS
	}
	return checkPreflightRules(tx, rules)
}

// Batch checks that each inner fee is zero and verifies the outer signatures.
func (e *Engine) preflightInner(innerTx txcore.Transaction) ter.Result {
	return e.preflightInnerWithFlags(innerTx, txcore.TapNONE)
}

func (e *Engine) preflightInnerWithFlags(innerTx txcore.Transaction, flags txcore.ApplyFlags) ter.Result {
	common := innerTx.GetCommon()
	rules := e.rules()
	for _, featureID := range innerTx.RequiredAmendments() {
		if !rules.Enabled(featureID) {
			return ter.TemDISABLED
		}
	}
	if result := checkExtraFeatures(innerTx, rules); result != ter.TesSUCCESS {
		return result
	}
	if result := e.preflight1(innerTx, common, rules, true); result != ter.TesSUCCESS {
		return result
	}
	if hasInvalidAmount(innerTx, rules) {
		return ter.TemBAD_AMOUNT
	}
	if result := e.runTypePreflight(innerTx, rules, flags); result != ter.TesSUCCESS {
		return result
	}
	if flags&txcore.TapDRY_RUN != 0 {
		if err := txcore.CheckSimulateKeys(&common.SigningPubKey, common.TxnSignature, common.Signers, common.HasField("Signers")); err != nil {
			return parseValidationError(err)
		}
	}
	if svp, ok := innerTx.(txcore.FlagsAwareSigValidatedPreflighter); ok {
		if err := svp.PreflightSigValidatedWithFlags(rules, flags); err != nil {
			return parseValidationError(err)
		}
	} else if svp, ok := innerTx.(txcore.SigValidatedPreflighter); ok {
		if err := svp.PreflightSigValidated(rules); err != nil {
			return parseValidationError(err)
		}
	}
	return ter.TesSUCCESS
}

// preflightInnerBatchFlag validates tfInnerBatchTxn against the amendment and
// the caller's parent-batch context. The amendment check precedes the
// flag/parent consistency check, matching rippled preflight1.
func preflightInnerBatchFlag(common *txcore.Common, rules *amendment.Rules, hasParentBatch bool) ter.Result {
	hasInnerFlag := common.GetFlags()&txcore.TfInnerBatchTxn != 0
	if hasInnerFlag && !rules.Enabled(amendment.FeatureBatchV1_1) {
		return ter.TemINVALID_FLAG
	}
	if hasInnerFlag != hasParentBatch {
		return ter.TemINVALID_INNER_BATCH
	}
	return ter.TesSUCCESS
}

// checkDelegate validates the sfDelegate field.
// Reference: rippled Transactor.cpp preflight1 (delegate block, before preflight0).
func checkDelegate(transaction txcore.Transaction, common *txcore.Common, rules *amendment.Rules) ter.Result {
	if common.Delegate == "" {
		return ter.TesSUCCESS
	}
	if !rules.Enabled(amendment.FeaturePermissionDelegationV1_1) {
		return ter.TemDISABLED
	}
	if common.Delegate == common.Account {
		return ter.TemBAD_SIGNER
	}
	if !txcore.IsTransactionDelegable(transaction.TxType()) &&
		!txcore.HasGranularPermissions(transaction.TxType()) {
		return ter.TemINVALID
	}
	return ter.TesSUCCESS
}

func checkSponsorFields(transaction txcore.Transaction, common *txcore.Common, rules *amendment.Rules) ter.Result {
	hasSponsor := common.Sponsor != "" || common.HasField("Sponsor")
	hasSponsorFlags := common.SponsorFlags != nil || common.HasField("SponsorFlags")
	hasSponsorSignature := common.SponsorSignature != nil || common.HasField("SponsorSignature")
	if !hasSponsor && !hasSponsorFlags && !hasSponsorSignature {
		return ter.TesSUCCESS
	}
	if !rules.Enabled(amendment.FeatureSponsor) {
		return ter.TemDISABLED
	}
	if hasSponsor != hasSponsorFlags {
		return ter.TemINVALID_FLAG
	}
	if hasSponsorSignature && (!hasSponsor || !hasSponsorFlags) {
		return ter.TemMALFORMED
	}
	if hasSponsorSignature && common.SponsorSignature == nil {
		return ter.TemMALFORMED
	}
	if hasSponsorFlags {
		if common.SponsorFlags == nil {
			return ter.TemINVALID_FLAG
		}
		flags := *common.SponsorFlags
		if flags == 0 || flags&txcore.SpfSponsorFlagMask != 0 {
			return ter.TemINVALID_FLAG
		}
		if flags&txcore.SpfSponsorReserve != 0 && !reserveSponsorAllowed(transaction.TxType()) {
			return ter.TemINVALID_FLAG
		}
	}
	if hasSponsor && common.Sponsor == common.Account {
		return ter.TemMALFORMED
	}
	if sig := common.SponsorSignature; sig != nil {
		innerEmpty := common.GetFlags()&txcore.TfInnerBatchTxn == 0 && sig.HasField("SigningPubKey") &&
			(sig.HasField("Signers") || sig.Signers != nil)
		if err := txcore.CheckSigningKeys(sig.SigningPubKey, sig.Signers, innerEmpty, rules); err != nil {
			return parseValidationError(err)
		}
	}
	return ter.TesSUCCESS
}

func reserveSponsorAllowed(txType txcore.Type) bool {
	d, _ := txcore.Lookup(txType)
	return d.ReserveSponsorable
}

// checkAccountPresent rejects a zero/empty source account.
// Reference: rippled Transactor.cpp preflight1 (id == beast::zero → temBAD_SRC_ACCOUNT).
func checkAccountPresent(common *txcore.Common) ter.Result {
	if common.Account == "" {
		return ter.TemBAD_SRC_ACCOUNT
	}
	if accountID, err := state.DecodeAccountID(common.Account); err == nil && accountID == ([20]byte{}) {
		return ter.TemBAD_SRC_ACCOUNT
	}
	if common.TransactionType == "" {
		return ter.TemINVALID
	}
	return ter.TesSUCCESS
}

// preflightSequence enforces the ticket+AccountTxnID rule from rippled
// Transactor::preflight1, plus a go-xrpl-only defensive check that Sequence or
// TicketSequence is present (rippled relies on the soeREQUIRED sfSequence
// template field, which cannot be absent from a canonically-serialized tx).
func (e *Engine) preflightSequence(common *txcore.Common, hasParentBatch bool) ter.Result {
	// Batch checks for a missing inner sequence after the per-type preflight.
	if !hasParentBatch && common.Sequence == nil && common.TicketSequence == nil {
		return ter.TemBAD_SEQUENCE
	}

	if common.AccountTxnID != "" {
		accountTxnID, err := hex.DecodeString(common.AccountTxnID)
		if err != nil || len(accountTxnID) != 32 {
			return ter.TemINVALID
		}
	}

	// An AccountTxnID constrains transaction ordering more than Sequence, while
	// Tickets relax it, so the combination is unsupported — but only when the
	// transaction actually uses a ticket. rippled gates this on
	// getSeqProxy().isTicket(), which is true iff the Sequence field is zero (or
	// absent) AND a TicketSequence is present; a tx with a non-zero Sequence
	// ignores its TicketSequence entirely, so AccountTxnID is fine.
	// Reference: rippled Transactor.cpp preflight1() + STTx::getSeqProxy.
	usesTicket := (common.Sequence == nil || *common.Sequence == 0) && common.TicketSequence != nil
	if usesTicket && common.AccountTxnID != "" {
		return ter.TemINVALID
	}

	return ter.TesSUCCESS
}

// verifySignatures performs cryptographic signature verification (single or multi)
// when SkipSignatureVerification is false. Authorization checks (master/regular
// key) live in preclaim.
func (e *Engine) verifySignatures(tx txcore.Transaction) ter.Result {
	return e.verifySignaturesWithFlags(tx, e.config.ApplyFlags)
}

func (e *Engine) verifySignaturesWithFlags(tx txcore.Transaction, flags txcore.ApplyFlags) ter.Result {
	common := tx.GetCommon()
	if e.config.SkipSignatureVerification || flags&txcore.TapDRY_RUN != 0 {
		return ter.TesSUCCESS
	}
	if common.GetFlags()&txcore.TfInnerBatchTxn != 0 {
		return ter.TemINVALID
	}
	rules := e.rules()
	legacyRole := common.SignatureCacheLegacyRole(rules)
	txID, matches, idErr := txcore.CurrentFieldsIdentity(tx)
	if !matches {
		return ter.TemINVALID
	}
	if idErr == nil && common.SignatureVerifiedWithRules(txID, rules) {
		return ter.TesSUCCESS
	}
	if idErr == nil && sigcache.VerifiedWithRules(txID, legacyRole) {
		return ter.TesSUCCESS
	}
	if sign.CheckSTTxSignature(tx, rules, true) != "" {
		return ter.TemINVALID
	}
	if idErr == nil {
		common.MarkSignatureVerifiedWithRules(txID, rules)
		sigcache.MarkVerifiedWithRules(txID, legacyRole)
	}
	return ter.TesSUCCESS
}

// PrewarmSignature cryptographically verifies all signatures ahead of the
// open-ledger apply strand and caches a positive verdict on the transaction, so
// the in-strand signature check skips the repeat verification.
// This moves the dominant per-tx cost — ECDSA/EdDSA verification — off the
// apply mutex onto the ingress workers, where it runs concurrently, mirroring
// rippled caching SF_SIGGOOD in checkValidity before the apply strand (#1105).
//
// It returns a signature error to ingress callers and never caches a negative
// verdict. Authorization against ledger signer lists remains in preclaim.
var ErrInvalidSignature = errors.New("invalid transaction signature")

// PrewarmSignature retains the legacy pre-cleanup rules behavior for callers
// that do not have a ledger rules snapshot.
func PrewarmSignature(txn txcore.Transaction) error {
	return PrewarmSignatureWithRules(txn, nil)
}

// PrewarmSignatureWithRules is PrewarmSignature with the amendment rules that
// determine the signature namespace and nested role-signature payload.
func PrewarmSignatureWithRules(txn txcore.Transaction, rules *amendment.Rules) error {
	if txn == nil {
		return nil
	}
	common := txn.GetCommon()
	if common == nil {
		return nil
	}
	if common.GetFlags()&txcore.TfInnerBatchTxn != 0 {
		if reason := sign.CheckSTTxSignature(txn, rules, true); reason != "" {
			return fmt.Errorf("%w: %s", ErrInvalidSignature, reason)
		}
	}
	txID, idErr := txcore.ComputeCurrentTransactionHash(txn)
	if idErr == nil && common.SignatureVerifiedWithRules(txID, rules) {
		return nil
	}
	if reason := sign.CheckSTTxSignature(txn, rules, true); reason != "" {
		return fmt.Errorf("%w: %s", ErrInvalidSignature, reason)
	}
	if idErr != nil {
		return nil
	}
	legacyRole := common.SignatureCacheLegacyRole(rules)
	common.MarkSignatureVerifiedWithRules(txID, rules)
	// Publish to the tx-ID cache so the consensus build path (fresh object,
	// cold flag) skips the redundant whole-transaction signature verify.
	sigcache.MarkVerifiedWithRules(txID, legacyRole)
	return nil
}

func hasInvalidAmount(tx txcore.Transaction, rules *amendment.Rules) bool {
	fields, err := tx.Flatten()
	if err != nil {
		return false
	}
	if rules.FixCleanup3_2_0Enabled() {
		return invariants.HasInvalidAmount(fields)
	}
	// Legacy rules allow other non-canonical amounts, but the engine cannot
	// execute an MPT magnitude wider than its signed representation.
	return invariants.HasOverCapMPT(fields)
}

// parseValidationError maps a Validate() error to a TER result code.
// Validators that need a specific code return *ResultError via tx.Errorf;
// anything unstructured falls through to TemINVALID.
func parseValidationError(err error) ter.Result {
	var re *ter.ResultError
	if errors.As(err, &re) {
		return re.Code
	}
	return ter.TemINVALID
}

// validateNetworkID validates the NetworkID field according to rippled rules
// - Legacy networks (ID <= 1024) cannot have NetworkID in transactions
// - New networks (ID > 1024) require NetworkID and it must match
func (e *Engine) validateNetworkID(common *txcore.Common) ter.Result {
	nodeNetworkID := e.config.NetworkID
	txNetworkID := common.NetworkID

	if nodeNetworkID <= txcore.LegacyNetworkIDThreshold {
		// Legacy networks cannot specify NetworkID in transactions
		if txNetworkID != nil {
			return ter.TelNETWORK_ID_MAKES_TX_NON_CANONICAL
		}
	} else {
		// New networks require NetworkID to be present and match
		if txNetworkID == nil {
			return ter.TelREQUIRES_NETWORK_ID
		}
		if *txNetworkID != nodeNetworkID {
			return ter.TelWRONG_NETWORK
		}
	}

	return ter.TesSUCCESS
}

// validateFee validates the Fee field
func (e *Engine) validateFee(common *txcore.Common) ter.Result {
	// sfFee is a required field on every transaction (rippled TxFormats.cpp:
	// {sfFee, soeREQUIRED}); an STTx missing it fails template validation before
	// preflight ever runs. The engine must not invent a fee the signer never
	// authorized, so an absent Fee is rejected here rather than defaulted.
	if common.Fee == "" {
		return ter.TemBAD_FEE
	}

	// Parse fee as signed int first to detect negative values
	feeInt, err := strconv.ParseInt(common.Fee, 10, 64)
	if err != nil {
		return ter.TemBAD_FEE
	}

	// Fee cannot be negative
	if feeInt < 0 {
		return ter.TemBAD_FEE
	}

	fee := uint64(feeInt)

	// Fee=0 is allowed in preflight — rippled permits it here and checks the
	// minimum fee in preclaim (checkFee). SetRegularKey uses fee=0 for the
	// one-time free "password change". Other tx types that declare fee=0 will
	// be caught later by telINSUF_FEE_P in preclaim.

	// Fee cannot exceed maximum allowed fee
	maxFee := e.config.MaxFee
	if maxFee == 0 {
		maxFee = txcore.DefaultMaxFee
	}
	if fee > maxFee {
		return ter.TemBAD_FEE
	}

	return ter.TesSUCCESS
}
