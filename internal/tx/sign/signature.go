package sign

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	txcore "github.com/LeJamon/go-xrpl/internal/tx"

	"github.com/LeJamon/go-xrpl/amendment"
	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/ed25519"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
)

// Bounds on the size of a multi-signer array, mirroring rippled
// STTx::minMultiSigners / STTx::kMaxMultiSigners. It governs both the regular
// Signers array and a Batch signer's nested Signers array.
const (
	MinMultiSigners = 1
	MaxMultiSigners = 32
)

// Signature verification errors
var (
	ErrMissingSignature  = errors.New("transaction is not signed")
	ErrMissingPublicKey  = errors.New("signing public key is missing")
	ErrInvalidSignature  = errors.New("signature is invalid")
	ErrPublicKeyMismatch = errors.New("public key does not match account")
	ErrUnknownKeyType    = errors.New("unknown public key type")
)

// Multi-signature specific errors (matching rippled error codes)
var (
	// ErrNotMultiSigning is returned when the account has no signer list (tefNOT_MULTI_SIGNING)
	ErrNotMultiSigning = ter.Errorf(ter.TefNOT_MULTI_SIGNING, "account is not configured for multi-signing")

	// ErrBadQuorum is returned when signers fail to meet the quorum (tefBAD_QUORUM)
	ErrBadQuorum = ter.Errorf(ter.TefBAD_QUORUM, "signers failed to meet quorum")

	// ErrBadSignature is returned when a multi-sig signature is invalid (tefBAD_SIGNATURE)
	ErrBadSignature = ter.Errorf(ter.TefBAD_SIGNATURE, "invalid signer or signature")

	// ErrMasterDisabled is returned when trying to sign with a disabled master key (tefMASTER_DISABLED)
	ErrMasterDisabled = ter.Errorf(ter.TefMASTER_DISABLED, "master key is disabled for this signer")

	// ErrNoSigners is returned when Signers array is empty
	ErrNoSigners = errors.New("multi-signed transaction has no signers")

	// ErrDuplicateSigner is returned when duplicate signers are found
	ErrDuplicateSigner = errors.New("duplicate signer in transaction")

	// ErrSignersNotSorted is returned when signers are not sorted by account
	ErrSignersNotSorted = errors.New("signers must be sorted by account")
)

// SignerListLookup is the interface for looking up an account's signer list and
// the account state needed to authorize its signers. The engine provides
// engineSignerListLookup (signer_lookup.go) backed by its ledger view; tests
// supply their own stub.
type SignerListLookup interface {
	// GetSignerList returns the signer list for an account
	// Returns nil, nil if the account has no signer list
	// Returns nil, error if there was an error looking up the signer list
	GetSignerList(account string) (*state.SignerListInfo, error)

	// GetAccountInfo returns account information needed for signer validation:
	// the account's flags (to check if the master key is disabled) and regular key.
	// Returns ErrAccountNotFound (errors.Is) when the account is genuinely absent
	// from the ledger. Any other error is a real storage/parse failure and must be
	// treated as an internal error by callers, not as a missing account.
	GetAccountInfo(account string) (flags uint32, regularKey string, err error)
}

// ErrInternalLookup wraps a storage/parse failure encountered during signer
// authorization so that VerifyMultiSignature can map it to tefINTERNAL. It is
// distinct from ErrBadSignature (an unauthorized signer) and from the
// not-found case, which is the legitimate phantom-account branch.
var ErrInternalLookup = ter.Errorf(ter.TefINTERNAL, "internal error during signer lookup")

// IsMultiSigned returns true if the transaction is multi-signed
// A transaction is multi-signed if it has a Signers array and an empty SigningPubKey
func IsMultiSigned(tx txcore.Transaction) bool {
	common := tx.GetCommon()
	return len(common.Signers) > 0 && common.SigningPubKey == ""
}

// CheckSTTxSignature mirrors the signature portion of rippled's checkValidity.
// It returns rippled's failure reason, or an empty string when every signature
// carried by the transaction is valid.
func CheckSTTxSignature(transaction txcore.Transaction, rules *amendment.Rules, checkSigs bool) string {
	common := transaction.GetCommon()
	if common.GetFlags()&txcore.TfInnerBatchTxn != 0 {
		return "Batch inner transactions are never considered validly signed."
	}
	if !checkSigs {
		return ""
	}

	var reason string
	if common.SigningPubKey == "" {
		reason = checkSTTxMultiSign(transaction)
	} else {
		if common.FieldPresent("Signers", len(common.Signers) > 0) {
			return "Cannot both single- and multi-sign."
		}
		if err := VerifySignature(transaction, true); err != nil {
			return "Invalid signature."
		}
	}
	if reason != "" {
		return reason
	}

	if common.CounterpartySignature != nil {
		if reason := checkSTTxCounterpartySignature(transaction, common.CounterpartySignature, rules); reason != "" {
			return reason
		}
	}
	if common.SponsorSignature != nil {
		if reason := checkSTTxSponsorSignature(transaction, common.SponsorSignature, rules); reason != "" {
			return reason
		}
	}
	if verifier, ok := transaction.(txcore.BatchSignatureVerifier); ok {
		if err := verifier.VerifyBatchSignatures(); err != nil {
			return err.Error()
		}
	}
	return ""
}

func checkSTTxCounterpartySignature(transaction txcore.Transaction, cp *txcore.CounterpartySignature, rules *amendment.Rules) string {
	hasSigners := len(cp.Signers) > 0 || cp.HasField("Signers")
	hasTxnSignature := cp.TxnSignature != "" || cp.HasField("TxnSignature")
	if raw := transaction.GetRawBytes(); len(raw) > 0 {
		if fields, err := binarycodec.DecodeBytesAllowOverCap(raw); err == nil {
			if object, ok := fields["CounterpartySignature"].(map[string]any); ok {
				_, hasSigners = object["Signers"]
				_, hasTxnSignature = object["TxnSignature"]
			}
		}
	}

	if cp.SigningPubKey != "" {
		if hasSigners {
			return counterpartyPrefix + "Cannot both single- and multi-sign."
		}
		if err := VerifyCounterpartySignatureWithRules(transaction, cp, true, rules); err != nil {
			return err.Error()
		}
		return ""
	}
	if !hasSigners {
		return counterpartyPrefix + "Empty SigningPubKey."
	}
	if hasTxnSignature {
		return counterpartyPrefix + "Cannot both single- and multi-sign."
	}
	if len(cp.Signers) < MinMultiSigners || len(cp.Signers) > MaxMultiSigners {
		return counterpartyPrefix + "Invalid Signers array size."
	}
	if err := VerifyCounterpartySignatureWithRules(transaction, cp, true, rules); err != nil {
		return err.Error()
	}
	return ""
}

func checkSTTxSponsorSignature(transaction txcore.Transaction, sponsor *txcore.SponsorSignature, rules *amendment.Rules) string {
	hasSigners := len(sponsor.Signers) > 0 || sponsor.HasField("Signers")
	hasTxnSignature := sponsor.TxnSignature != "" || sponsor.HasField("TxnSignature")
	if raw := transaction.GetRawBytes(); len(raw) > 0 {
		if fields, err := binarycodec.DecodeBytesAllowOverCap(raw); err == nil {
			if object, ok := fields["SponsorSignature"].(map[string]any); ok {
				_, hasSigners = object["Signers"]
				_, hasTxnSignature = object["TxnSignature"]
			}
		}
	}

	if sponsor.SigningPubKey != "" {
		if hasSigners {
			return sponsorPrefix + "Cannot both single- and multi-sign."
		}
		if err := VerifySponsorSignatureWithRules(transaction, sponsor, true, rules); err != nil {
			return err.Error()
		}
		return ""
	}
	if !hasSigners {
		return sponsorPrefix + "Empty SigningPubKey."
	}
	if hasTxnSignature {
		return sponsorPrefix + "Cannot both single- and multi-sign."
	}
	if len(sponsor.Signers) < MinMultiSigners || len(sponsor.Signers) > MaxMultiSigners {
		return sponsorPrefix + "Invalid Signers array size."
	}
	if err := VerifySponsorSignatureWithRules(transaction, sponsor, true, rules); err != nil {
		return err.Error()
	}
	return ""
}

func checkSTTxMultiSign(transaction txcore.Transaction) string {
	common := transaction.GetCommon()
	if !common.FieldPresent("Signers", len(common.Signers) > 0) {
		return "Empty SigningPubKey."
	}
	if common.FieldPresent("TxnSignature", common.TxnSignature != "") {
		return "Cannot both single- and multi-sign."
	}
	if len(common.Signers) < MinMultiSigners || len(common.Signers) > MaxMultiSigners {
		return "Invalid Signers array size."
	}

	feePayer := common.Account
	if common.Delegate != "" {
		feePayer = common.Delegate
	}
	feePayerID, err := state.DecodeAccountID(feePayer)
	if err != nil {
		return "Invalid multisigner."
	}
	txMap, err := flattenForSigning(transaction)
	if err != nil {
		return "Internal signature check failure."
	}

	var previous [20]byte
	for _, wrapper := range common.Signers {
		signer := wrapper.Signer
		signerID, err := state.DecodeAccountID(signer.Account)
		if err != nil {
			return "Invalid multisigner."
		}
		if signerID == feePayerID {
			return "Invalid multisigner."
		}
		if signerID == previous {
			return "Duplicate Signers not allowed."
		}
		if bytes.Compare(previous[:], signerID[:]) > 0 {
			return "Unsorted Signers array."
		}
		previous = signerID

		payload, err := encodeSigningFields(transaction, txMap, &signer.Account, binarycodec.TransactionRole, false)
		if err != nil || !verifySignatureForKey(payload, signer.SigningPubKey, signer.TxnSignature, true) {
			return "Invalid signature on account " + signer.Account + "."
		}
	}
	return ""
}

// VerifySignature verifies that a transaction is properly signed.
// Returns nil if the signature is valid, or an error describing the problem.
// For multi-signed transactions, use VerifyMultiSignature instead.
//
// mustBeFullyCanonical requires secp256k1 signatures to be low-S. The caller
// derives it from the RequireFullyCanonicalSig amendment and the per-tx
// tfFullyCanonicalSig flag (rippled apply.cpp:78-84 + STTx::checkSingleSign).
func VerifySignature(tx txcore.Transaction, mustBeFullyCanonical bool) error {
	common := tx.GetCommon()

	// Check if this is a multi-signed transaction
	if IsMultiSigned(tx) {
		// Multi-signed transactions cannot be verified without a signer list lookup
		// Use VerifyMultiSignature with a SignerListLookup instead
		return errors.New("multi-signed transaction: use VerifyMultiSignature with a SignerListLookup")
	}

	// Check that we have a signature
	if common.TxnSignature == "" {
		return ErrMissingSignature
	}

	// Check that we have a public key
	if common.SigningPubKey == "" {
		return ErrMissingPublicKey
	}

	// Note: We do NOT check whether the public key matches the account here.
	// That check (master key vs regular key) is done in preclaim where the
	// ledger state is available. This matches rippled's preflight1 which only
	// verifies the cryptographic signature validity.

	// Get the message that was signed
	signingPayload, err := getSigningPayload(tx)
	if err != nil {
		return fmt.Errorf("failed to get signing payload: %w", err)
	}

	// Verify the signature based on the key type
	valid := verifySignatureForKey(signingPayload, common.SigningPubKey, common.TxnSignature, mustBeFullyCanonical)
	if !valid {
		return ErrInvalidSignature
	}

	return nil
}

// VerifyMultiSignature verifies a multi-signed transaction
// It performs the following checks (matching rippled's checkMultiSign):
//  1. Looks up the account's SignerList
//  2. Verifies each signer is in the SignerList
//  3. Verifies each signature is valid for that signer
//  4. Sums the weights and checks against the quorum
//
// Returns nil if all signatures are valid and the quorum is met.
//
// mustBeFullyCanonical requires each secp256k1 signer signature to be low-S
// (see VerifySignature).
func VerifyMultiSignature(tx txcore.Transaction, lookup SignerListLookup, mustBeFullyCanonical bool) error {
	common := tx.GetCommon()

	// Verify this is actually a multi-signed transaction
	if !IsMultiSigned(tx) {
		if common.TxnSignature != "" {
			// This is a single-signed transaction, use VerifySignature
			return VerifySignature(tx, mustBeFullyCanonical)
		}
		return ErrMissingSignature
	}

	// Check that we have signers
	if len(common.Signers) == 0 {
		return ErrNoSigners
	}

	// Get the signer list for the idAccount.
	// For delegated transactions, use the delegate's signer list.
	// Reference: rippled Transactor::checkSign line 602 + 608-609
	idAccount := common.Account
	if common.Delegate != "" {
		idAccount = common.Delegate
	}
	signerList, err := lookup.GetSignerList(idAccount)
	if err != nil {
		return fmt.Errorf("failed to get signer list: %w", err)
	}
	if signerList == nil {
		return ErrNotMultiSigning
	}

	// Build a map of authorized signers for quick lookup
	authorizedSigners := make(map[string]state.AccountSignerEntry)
	for _, entry := range signerList.SignerEntries {
		authorizedSigners[entry.Account] = entry
	}

	// Sort the authorized signers by binary AccountID for the matching algorithm.
	// Reference: rippled stores signer lists sorted by binary AccountID.
	sortedAuthSigners := make([]state.AccountSignerEntry, len(signerList.SignerEntries))
	copy(sortedAuthSigners, signerList.SignerEntries)
	sort.Slice(sortedAuthSigners, func(i, j int) bool {
		idI, _ := state.DecodeAccountID(sortedAuthSigners[i].Account)
		idJ, _ := state.DecodeAccountID(sortedAuthSigners[j].Account)
		return bytes.Compare(idI[:], idJ[:]) < 0
	})

	// Get the multi-signing payload for this transaction
	// Each signer signs a different message (transaction + their account ID suffix)
	txMap, err := flattenForSigning(tx)
	if err != nil {
		return fmt.Errorf("failed to flatten transaction: %w", err)
	}

	// Verify signers are sorted by binary AccountID (required by XRPL).
	// Reference: rippled STTx.cpp multiSignHelper() lines 468-485
	var lastAccountID [20]byte
	seenAccounts := make(map[string]bool)

	var weightSum uint32
	authIter := 0

	for _, signerWrapper := range common.Signers {
		signer := signerWrapper.Signer
		txSignerAccount := signer.Account

		// Check for duplicate signers
		if seenAccounts[txSignerAccount] {
			return ErrDuplicateSigner
		}
		seenAccounts[txSignerAccount] = true

		// Check signers are sorted by binary AccountID
		signerID, decErr := state.DecodeAccountID(txSignerAccount)
		if decErr != nil {
			return ErrBadSignature
		}
		if bytes.Compare(lastAccountID[:], signerID[:]) > 0 {
			return ErrSignersNotSorted
		}
		if signerID == lastAccountID {
			return ErrDuplicateSigner
		}
		lastAccountID = signerID

		// Match the signer to an authorized signer (both lists are sorted by binary AccountID)
		for authIter < len(sortedAuthSigners) {
			authID, _ := state.DecodeAccountID(sortedAuthSigners[authIter].Account)
			if bytes.Compare(authID[:], signerID[:]) >= 0 {
				break
			}
			authIter++
		}

		if authIter >= len(sortedAuthSigners) || sortedAuthSigners[authIter].Account != txSignerAccount {
			// Signer is not in the authorized signer list
			return ErrBadSignature
		}

		authEntry := sortedAuthSigners[authIter]

		// Verify the signer's public key type is valid
		if signer.SigningPubKey == "" {
			return ErrBadSignature
		}
		pubKeyBytes, err := hex.DecodeString(signer.SigningPubKey)
		if err != nil || len(pubKeyBytes) == 0 {
			return ErrBadSignature
		}

		// Compute the account ID from the signer's public key
		signingAcctIDFromPubKey, err := addresscodec.EncodeClassicAddressFromPublicKeyHex(signer.SigningPubKey)
		if err != nil {
			return ErrBadSignature
		}

		// Resolve the signer account's ledger state, distinguishing a genuinely
		// absent account (phantom) from a real storage/parse failure. The shared
		// authorization decision then renders the phantom/master/regular-key
		// verdict (rippled Transactor::checkMultiSign).
		flags, regularKey, lookupErr := lookup.GetAccountInfo(txSignerAccount)
		var acct SignerAccountState
		switch {
		case lookupErr == nil:
			acct = SignerAccountState{found: true, flags: flags, regularKey: regularKey}
		case errors.Is(lookupErr, ErrAccountNotFound):
			// Account absent — phantom branch (found stays false).
		default:
			// Real storage/parse failure — never silently allow the signer.
			return ErrInternalLookup
		}
		switch AuthorizeMultiSigner(txSignerAccount, signingAcctIDFromPubKey, acct) {
		case ter.TesSUCCESS:
			// Authorized — continue to crypto verification.
		case ter.TefMASTER_DISABLED:
			return ErrMasterDisabled
		default:
			return ErrBadSignature
		}

		// Get the multi-signing payload for this specific signer
		signingPayload, err := encodeSigningFields(tx, txMap, &txSignerAccount, binarycodec.TransactionRole, false)
		if err != nil {
			return fmt.Errorf("failed to encode for multi-signing: %w", err)
		}

		// Verify the signature
		valid := verifySignatureForKey(signingPayload, signer.SigningPubKey, signer.TxnSignature, mustBeFullyCanonical)
		if !valid {
			return ErrBadSignature
		}

		// Add this signer's weight
		weightSum += uint32(authEntry.SignerWeight)
	}

	// Check if quorum is met
	if weightSum < signerList.SignerQuorum {
		return ErrBadQuorum
	}

	return nil
}

// VerifyMultiSignatureCrypto verifies only the per-signer cryptographic
// signatures of a multi-signed transaction. Unlike VerifyMultiSignature it does
// NOT consult the ledger signer list, quorum, or per-signer key authorization —
// those are view-dependent preclaim checks (rippled Transactor::checkMultiSign).
// It mirrors rippled STTx::checkMultiSign, which is reached from preflight2 and
// is crypto-only. The structural rules (bounds, sorted, unique, no self-sign)
// are enforced separately before this runs, so any error here is preflight2's
// Validity::SigBad, which the caller maps to temINVALID.
func VerifyMultiSignatureCrypto(tx txcore.Transaction, mustBeFullyCanonical bool) error {
	common := tx.GetCommon()

	if !IsMultiSigned(tx) {
		if common.TxnSignature != "" {
			return VerifySignature(tx, mustBeFullyCanonical)
		}
		return ErrMissingSignature
	}
	if len(common.Signers) == 0 {
		return ErrNoSigners
	}

	txMap, err := flattenForSigning(tx)
	if err != nil {
		return fmt.Errorf("failed to flatten transaction: %w", err)
	}

	for _, signerWrapper := range common.Signers {
		signer := signerWrapper.Signer
		if signer.SigningPubKey == "" {
			return ErrBadSignature
		}
		pubKeyBytes, decErr := hex.DecodeString(signer.SigningPubKey)
		if decErr != nil || len(pubKeyBytes) == 0 {
			return ErrBadSignature
		}
		signingPayload, encErr := encodeSigningFields(tx, txMap, &signer.Account, binarycodec.TransactionRole, false)
		if encErr != nil {
			return fmt.Errorf("failed to encode for multi-signing: %w", encErr)
		}
		if !verifySignatureForKey(signingPayload, signer.SigningPubKey, signer.TxnSignature, mustBeFullyCanonical) {
			return ErrBadSignature
		}
	}

	return nil
}

// Nested-signature prefixes match the labels surfaced by rippled's
// STTx::checkSign for the two optional signature objects.
const (
	counterpartyPrefix = "Counterparty: "
	sponsorPrefix      = "Sponsor: "
)

// VerifyCounterpartySignature verifies using the pre-cleanup rules.
func VerifyCounterpartySignature(tx txcore.Transaction, cp *txcore.CounterpartySignature, mustBeFullyCanonical bool) error {
	return VerifyCounterpartySignatureWithRules(tx, cp, mustBeFullyCanonical, nil)
}

func VerifyCounterpartySignatureWithRules(tx txcore.Transaction, cp *txcore.CounterpartySignature, mustBeFullyCanonical bool, rules *amendment.Rules) error {
	return verifyNestedSignature(tx, cp.SigningPubKey, cp.TxnSignature, cp.Signers,
		counterpartyPrefix, mustBeFullyCanonical, binarycodec.CounterpartyRole, rules)
}

// VerifySponsorSignature verifies using the pre-cleanup rules.
func VerifySponsorSignature(tx txcore.Transaction, sponsor *txcore.SponsorSignature, mustBeFullyCanonical bool) error {
	return VerifySponsorSignatureWithRules(tx, sponsor, mustBeFullyCanonical, nil)
}

func VerifySponsorSignatureWithRules(tx txcore.Transaction, sponsor *txcore.SponsorSignature, mustBeFullyCanonical bool, rules *amendment.Rules) error {
	return verifyNestedSignature(tx, sponsor.SigningPubKey, sponsor.TxnSignature, sponsor.Signers,
		sponsorPrefix, mustBeFullyCanonical, binarycodec.SponsorRole, rules)
}

func verifyNestedSignature(
	tx txcore.Transaction,
	signingPubKey string,
	txnSignature string,
	signers []txcore.SignerWrapper,
	prefix string,
	mustBeFullyCanonical bool,
	role binarycodec.SigningRole,
	rules *amendment.Rules,
) error {
	if signingPubKey != "" {
		return verifyNestedSingleSign(
			tx,
			signingPubKey,
			txnSignature,
			signers,
			prefix,
			mustBeFullyCanonical,
			role,
			rules,
		)
	}
	return verifyNestedMultiSign(tx, txnSignature, signers, prefix, mustBeFullyCanonical, role, rules)
}

// verifyNestedSingleSign verifies a single-signed nested object. A Signers
// array alongside a SigningPubKey means the object is signed two ways.
// Reference: rippled STTx::singleSignHelper.
func verifyNestedSingleSign(
	tx txcore.Transaction,
	signingPubKey string,
	txnSignature string,
	signers []txcore.SignerWrapper,
	prefix string,
	mustBeFullyCanonical bool,
	role binarycodec.SigningRole,
	rules *amendment.Rules,
) error {
	if len(signers) > 0 {
		return errors.New(prefix + "Cannot both single- and multi-sign.")
	}
	payload, err := getSigningPayloadForRole(tx, role, rules)
	if err != nil {
		return errors.New(prefix + "Invalid signature.")
	}
	if !verifySignatureForKey(payload, signingPubKey, txnSignature, mustBeFullyCanonical) {
		return errors.New(prefix + "Invalid signature.")
	}
	return nil
}

// verifyNestedMultiSign verifies a multi-signed nested object. The transaction
// account is deliberately not supplied to this helper, so a nested signer may
// equal the transaction Account. Reference: rippled multiSignHelper with an
// unseated txnAccountID for CounterpartySignature and SponsorSignature.
func verifyNestedMultiSign(
	tx txcore.Transaction,
	txnSignature string,
	signers []txcore.SignerWrapper,
	prefix string,
	mustBeFullyCanonical bool,
	role binarycodec.SigningRole,
	rules *amendment.Rules,
) error {
	// An empty SigningPubKey with no Signers is neither a single- nor a
	// multi-signature (rippled multiSignHelper's !isFieldPresent(sfSigners) arm).
	if len(signers) == 0 {
		return errors.New(prefix + "Empty SigningPubKey.")
	}
	if txnSignature != "" {
		return errors.New(prefix + "Cannot both single- and multi-sign.")
	}
	if len(signers) > MaxMultiSigners {
		return errors.New(prefix + "Invalid Signers array size.")
	}

	txMap, err := flattenForSigning(tx)
	if err != nil {
		return errors.New(prefix + "Invalid signature.")
	}

	var lastAccountID [20]byte
	for _, sw := range signers {
		signer := sw.Signer
		accountID, decErr := state.DecodeAccountID(signer.Account)
		if decErr != nil {
			return fmt.Errorf("%sInvalid signature on account %s.", prefix, signer.Account)
		}
		if lastAccountID == accountID {
			return errors.New(prefix + "Duplicate Signers not allowed.")
		}
		if bytes.Compare(lastAccountID[:], accountID[:]) > 0 {
			return errors.New(prefix + "Unsorted Signers array.")
		}
		lastAccountID = accountID

		payload, encErr := encodeSigningFields(tx, txMap, &signer.Account, role, cleanupSigningEnabled(rules))
		if encErr != nil {
			return fmt.Errorf("%sInvalid signature on account %s.", prefix, signer.Account)
		}
		if !verifySignatureForKey(payload, signer.SigningPubKey, signer.TxnSignature, mustBeFullyCanonical) {
			return fmt.Errorf("%sInvalid signature on account %s.", prefix, signer.Account)
		}
	}
	return nil
}

// SignCounterparty signs using the pre-cleanup rules.
func SignCounterparty(tx txcore.Transaction, pubKeyHex, privateKeyHex string) (*txcore.CounterpartySignature, error) {
	return SignCounterpartyWithRules(tx, pubKeyHex, privateKeyHex, nil)
}

func SignCounterpartyWithRules(tx txcore.Transaction, pubKeyHex, privateKeyHex string, rules *amendment.Rules) (*txcore.CounterpartySignature, error) {
	sig, err := SignTransactionForRole(tx, privateKeyHex, binarycodec.CounterpartyRole, rules)
	if err != nil {
		return nil, err
	}
	return &txcore.CounterpartySignature{SigningPubKey: pubKeyHex, TxnSignature: sig}, nil
}

// SignSponsor signs using the pre-cleanup rules.
func SignSponsor(tx txcore.Transaction, pubKeyHex, privateKeyHex string) (*txcore.SponsorSignature, error) {
	return SignSponsorWithRules(tx, pubKeyHex, privateKeyHex, nil)
}

func SignSponsorWithRules(tx txcore.Transaction, pubKeyHex, privateKeyHex string, rules *amendment.Rules) (*txcore.SponsorSignature, error) {
	sig, err := SignTransactionForRole(tx, privateKeyHex, binarycodec.SponsorRole, rules)
	if err != nil {
		return nil, err
	}
	return &txcore.SponsorSignature{SigningPubKey: pubKeyHex, TxnSignature: sig}, nil
}

func encodeSigningFields(tx txcore.Transaction, fields map[string]any, signer *string, role binarycodec.SigningRole, cleanupEnabled bool) (string, error) {
	if _, bound := tx.GetCommon().RawFieldsIdentity(); bound {
		return binarycodec.EncodeDecodedSigningFields(fields, signer, role, cleanupEnabled)
	}
	if signer != nil {
		return binarycodec.EncodeForMultisigningRole(fields, *signer, role, cleanupEnabled)
	}
	return binarycodec.EncodeForSigningRole(fields, role, cleanupEnabled)
}

func flattenForSigning(tx txcore.Transaction) (map[string]any, error) {
	if raw := tx.GetRawBytes(); len(raw) > 0 {
		matches, err := txcore.CurrentFieldsMatchRaw(tx)
		if err != nil || !matches {
			return nil, errors.New("transaction fields do not match retained wire transaction")
		}
		txMap, err := binarycodec.DecodeBytesAllowOverCap(raw)
		if err != nil {
			return nil, err
		}
		if tx.TxType() == txcore.TypeClawback {
			if err := txcore.ValidateTemplateFields(tx.TxType(), txMap); err != nil {
				return nil, err
			}
		}
		return txMap, nil
	}
	txMap, err := tx.Flatten()
	if err != nil {
		return nil, err
	}
	txcore.PopulateRequiredWireFields(txMap, tx.GetCommon())
	if tx.TxType() == txcore.TypeClawback {
		if err := txcore.ValidateTemplateFields(tx.TxType(), txMap); err != nil {
			return nil, err
		}
	}
	return txMap, nil
}

// getSigningPayload returns the binary data that should be signed
func getSigningPayload(tx txcore.Transaction) (string, error) {
	return getSigningPayloadForRole(tx, binarycodec.TransactionRole, nil)
}

func getSigningPayloadForRole(tx txcore.Transaction, role binarycodec.SigningRole, rules *amendment.Rules) (string, error) {
	txMap, err := flattenForSigning(tx)
	if err != nil {
		return "", err
	}
	return encodeSigningFields(tx, txMap, nil, role, cleanupSigningEnabled(rules))
}

func cleanupSigningEnabled(rules *amendment.Rules) bool {
	return rules != nil && rules.Enabled(amendment.FeatureFixCleanup3_4_0)
}

// verifySignatureForKey verifies a signature using the appropriate algorithm.
// mustBeFullyCanonical requires a secp256k1 signature to be low-S; ed25519
// signatures are always canonical and ignore the flag. Reference: rippled
// STTx::checkSingleSign / checkMultiSign pass fullyCanonical to verify().
func verifySignatureForKey(messageHex, pubKeyHex, signatureHex string, mustBeFullyCanonical bool) bool {
	// Decode the public key to determine the algorithm
	pubKeyBytes, err := hex.DecodeString(pubKeyHex)
	if err != nil || len(pubKeyBytes) == 0 {
		return false
	}

	// The first byte indicates the key type
	// 0xED = ED25519
	// 0x02 or 0x03 = SECP256K1 (compressed)
	keyType := pubKeyBytes[0]

	// Decode the message hex to bytes for signing
	msgBytes, err := hex.DecodeString(messageHex)
	if err != nil {
		return false
	}

	// Convert message bytes to string for the crypto functions
	// The crypto functions expect the raw message bytes as a string
	msgStr := string(msgBytes)

	switch keyType {
	case 0xED:
		// ED25519
		algo := ed25519.Algorithm{}
		return algo.Validate(msgStr, pubKeyHex, signatureHex)

	case 0x02, 0x03:
		// SECP256K1 (compressed public key)
		algo := secp256k1.Algorithm{}
		return algo.ValidateWithCanonicality(msgStr, pubKeyHex, signatureHex, mustBeFullyCanonical)

	default:
		return false
	}
}

// SignTransaction signs a transaction with the given private key
// Returns the signature as a hex string
func SignTransaction(tx txcore.Transaction, privateKeyHex string) (string, error) {
	return SignTransactionForRole(tx, privateKeyHex, binarycodec.TransactionRole, nil)
}

func SignTransactionForRole(tx txcore.Transaction, privateKeyHex string, role binarycodec.SigningRole, rules *amendment.Rules) (string, error) {
	signingPayload, err := getSigningPayloadForRole(tx, role, rules)
	if err != nil {
		return "", fmt.Errorf("failed to get signing payload: %w", err)
	}
	return signPayload(signingPayload, privateKeyHex)
}

func signPayload(signingPayload, privateKeyHex string) (string, error) {
	// Decode the private key to determine the algorithm
	privKeyBytes, err := hex.DecodeString(privateKeyHex)
	if err != nil || len(privKeyBytes) == 0 {
		return "", errors.New("invalid private key")
	}

	// Decode the message hex to bytes
	msgBytes, err := hex.DecodeString(signingPayload)
	if err != nil {
		return "", errors.New("failed to decode signing payload")
	}

	// Convert message bytes to string for the crypto functions
	msgStr := string(msgBytes)

	// The first byte indicates the key type
	keyType := privKeyBytes[0]

	var signature string

	switch keyType {
	case 0xED:
		// ED25519
		algo := ed25519.Algorithm{}
		signature, err = algo.Sign(msgStr, privateKeyHex)
		if err != nil {
			return "", fmt.Errorf("ED25519 signing failed: %w", err)
		}

	case 0x00:
		// SECP256K1
		algo := secp256k1.Algorithm{}
		signature, err = algo.Sign(msgStr, privateKeyHex)
		if err != nil {
			return "", fmt.Errorf("SECP256K1 signing failed: %w", err)
		}

	default:
		return "", ErrUnknownKeyType
	}

	return strings.ToUpper(signature), nil
}

// CalculateMultiSigFee charges baseFee plus one baseFee per signer.
func CalculateMultiSigFee(baseFee uint64, numSigners int, rules *amendment.Rules) (uint64, error) {
	signerFee, err := MulFeeDrops(uint64(numSigners), baseFee, rules)
	if err != nil {
		return 0, err
	}
	return AddFeeDrops(baseFee, signerFee, rules)
}

// CalculateDefaultBaseFee returns the ordinary transaction fee without any
// transaction-specific override.
func CalculateDefaultBaseFee(transaction txcore.Transaction, config txcore.EngineConfig) (uint64, error) {
	common := transaction.GetCommon()
	return CalculateMultiSigFee(
		config.BaseFee,
		len(common.Signers)+SponsorSignerCount(transaction),
		config.Rules,
	)
}

// CalculateBaseFees returns the base fee and, only when that fee is zero, the
// default fee that normalizes the free transaction's fee level, as rippled's
// TxQ computes it.
func CalculateBaseFees(transaction txcore.Transaction, view txcore.ReadOnlyLedgerView, config txcore.EngineConfig) (fee, defaultFee uint64, err error) {
	fee, err = CalculateBaseFee(transaction, view, config)
	if err != nil || fee != 0 {
		return fee, 0, err
	}
	defaultFee, err = CalculateDefaultBaseFee(transaction, config)
	if err != nil {
		return 0, 0, err
	}
	return 0, defaultFee, nil
}

func calculateConfidentialBaseFee(transaction txcore.Transaction, config txcore.EngineConfig) (uint64, error) {
	fee, err := CalculateDefaultBaseFee(transaction, config)
	if err != nil {
		return 0, err
	}
	extra, err := MulFeeDrops(config.BaseFee, protocol.ConfidentialMPTFeeMultiplier, config.Rules)
	if err != nil {
		return 0, err
	}
	return AddFeeDrops(fee, extra, config.Rules)
}

// SponsorSignerCount returns the number of signatures in a sponsor's nested
// multisignature. A direct sponsor signature adds no extra fee unit; each
// nested Signer adds one base-fee unit.
func SponsorSignerCount(transaction txcore.Transaction) int {
	if transaction == nil || transaction.GetCommon() == nil {
		return 0
	}
	sponsor := transaction.GetCommon().SponsorSignature
	if sponsor == nil {
		return 0
	}
	return len(sponsor.Signers)
}

// CalculateBaseFee dispatches transaction-specific fees before falling back to
// the standard single-sign or multisign fee. Calculator panics are converted to
// a typed tefEXCEPTION error so callers can reject the transaction without
// treating a zero fee as a valid result.
func CalculateBaseFee(transaction txcore.Transaction, view txcore.ReadOnlyLedgerView, config txcore.EngineConfig) (fee uint64, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fee = 0
			err = ter.Errorf(ter.TefEXCEPTION, "base fee calculation panicked: %v", recovered)
		}
	}()
	view = txcore.NewReadOnlyLedgerView(view)

	if transaction.TxType() == txcore.TypeRegularKeySet && view != nil &&
		txcore.SignedWithMasterKey(config.SkipSignatureVerification, transaction.GetCommon()) {
		accountID, err := state.DecodeAccountID(transaction.GetCommon().Account)
		if err == nil {
			account, readErr := txcore.ReadAccountRoot(view, accountID)
			if readErr != nil {
				return 0, ter.Errorf(ter.TefEXCEPTION, "base fee account read failed: %v", readErr)
			}
			if txcore.SetRegularKeyFeeWaived(config.SkipSignatureVerification, transaction.GetCommon(), account) {
				return 0, nil
			}
		}
	}
	if calculator, ok := transaction.(txcore.BatchFeeCalculator); ok {
		// The batch total starts from its own ordinary fee, whose overflow
		// fails before the bounded batch sums run.
		if _, err := CalculateDefaultBaseFee(transaction, config); err != nil {
			return 0, err
		}
		return calculator.CalculateMinimumFee(view, config), nil
	}
	switch transaction.TxType() {
	case txcore.TypeConfidentialMPTConvert,
		txcore.TypeConfidentialMPTMergeInbox,
		txcore.TypeConfidentialMPTConvertBack,
		txcore.TypeConfidentialMPTSend,
		txcore.TypeConfidentialMPTClawback,
		txcore.TypeConfidentialMPTMirrorUpdate,
		txcore.TypeConfidentialMPTHolderKeyUpdate:
		return calculateConfidentialBaseFee(transaction, config)
	}
	if calculator, ok := transaction.(txcore.CustomBaseFeeCalculator); ok {
		return calculator.CalculateBaseFee(view, config)
	}
	return CalculateDefaultBaseFee(transaction, config)
}

// SignTransactionForMultiSign signs a transaction for multi-signing
// Each signer signs a message that includes their account ID as a suffix
// Returns the signature as a hex string
func SignTransactionForMultiSign(tx txcore.Transaction, signerAccount string, privateKeyHex string) (string, error) {
	return SignTransactionForMultiSignRole(tx, signerAccount, privateKeyHex, binarycodec.TransactionRole, nil)
}

// SignTransactionForMultiSignTarget signs for a nested signature object while
// retaining the transaction's outer SigningPubKey in the payload.
func SignTransactionForMultiSignTarget(tx txcore.Transaction, signerAccount string, privateKeyHex string) (string, error) {
	return SignTransactionForMultiSignRole(tx, signerAccount, privateKeyHex, binarycodec.CounterpartyRole, nil)
}

func SignTransactionForMultiSignRole(tx txcore.Transaction, signerAccount, privateKeyHex string, role binarycodec.SigningRole, rules *amendment.Rules) (string, error) {
	txMap, err := flattenForSigning(tx)
	if err != nil {
		return "", fmt.Errorf("failed to flatten transaction: %w", err)
	}
	payload, err := encodeSigningFields(tx, txMap, &signerAccount, role, cleanupSigningEnabled(rules))
	if err != nil {
		return "", fmt.Errorf("failed to encode for multi-signing: %w", err)
	}
	return signPayload(payload, privateKeyHex)
}

// AddMultiSigner adds a signer to a transaction's Signers array
// The signer should have already signed the transaction using SignTransactionForMultiSign
// Signers are maintained in sorted order by binary AccountID, matching rippled.
func AddMultiSigner(tx txcore.Transaction, account, publicKey, signature string) error {
	common := tx.GetCommon()

	// Clear single-signature fields if this is the first multi-signer
	if len(common.Signers) == 0 {
		common.SigningPubKey = ""
		common.TxnSignature = ""
	}

	// Decode the new signer's AccountID for binary comparison
	newID, err := state.DecodeAccountID(account)
	if err != nil {
		return fmt.Errorf("invalid signer account: %w", err)
	}

	// Create the new signer entry
	newSigner := txcore.SignerWrapper{
		Signer: txcore.Signer{
			Account:       account,
			SigningPubKey: publicKey,
			TxnSignature:  signature,
		},
	}

	// Find the correct position to insert (maintain sorted order by binary AccountID).
	// Reference: rippled STTx.cpp multiSignHelper — signers sorted by AccountID.
	insertPos := len(common.Signers)
	for i, sw := range common.Signers {
		if sw.Signer.Account == account {
			return ErrDuplicateSigner
		}
		existingID, decErr := state.DecodeAccountID(sw.Signer.Account)
		if decErr != nil {
			continue
		}
		if bytes.Compare(existingID[:], newID[:]) > 0 {
			insertPos = i
			break
		}
	}

	// Insert at the correct position
	common.Signers = append(common.Signers, txcore.SignerWrapper{})
	copy(common.Signers[insertPos+1:], common.Signers[insertPos:])
	common.Signers[insertPos] = newSigner

	return nil
}
