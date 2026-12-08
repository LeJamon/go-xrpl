package tx

import (
	"bytes"
	"errors"

	"github.com/LeJamon/go-xrpl/amendment"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
)

// Validation constants matching rippled
const (
	// LegacyNetworkIDThreshold is the threshold for legacy network IDs
	// Networks with ID <= this value are legacy networks
	LegacyNetworkIDThreshold = 1024

	// DefaultMaxFee is the maximum legal fee amount matching rippled's INITIAL_XRP.
	// Reference: rippled SystemParameters.h isLegalAmount() — fee <= INITIAL_XRP
	DefaultMaxFee = 100_000_000_000_000_000 // 100 billion XRP in drops

	// QualityOne is the identity transfer rate (1e9). Alias for protocol.QualityOne.
	QualityOne = protocol.QualityOne
)

// ApplyFlags controls transaction application behavior during consensus.
// Reference: rippled ApplyView.h ApplyFlags enum
type ApplyFlags uint32

const (
	TapNONE      ApplyFlags = 0x00
	TapFAIL_HARD ApplyFlags = 0x10   // Local tx with fail_hard flag
	TapRETRY     ApplyFlags = 0x20   // Not the tx's last pass — tec from preclaim is not applied
	TapUNLIMITED ApplyFlags = 0x400  // Privileged source
	TapDRY_RUN   ApplyFlags = 0x1000 // Simulation; bypasses signature validity in preflight2
	// TapProposal marks the preflight of a transaction stored by
	// TransactionProposalCreate. Auxiliary signatures are collected after the
	// proposal is created, so their presence checks are deferred to submission.
	TapProposal ApplyFlags = 0x2000
)

// EngineConfig holds configuration for the transaction engine
type EngineConfig struct {
	// BaseFee is the current base fee in drops
	BaseFee uint64

	// ReserveBase is the base reserve in drops
	ReserveBase uint64

	// ReserveIncrement is the owner reserve increment in drops
	ReserveIncrement uint64

	// SmartEscrow is the parent ledger's extension fee schedule. It is captured
	// when an engine is created and remains fixed while that ledger is applied;
	// a SetFee pseudo-transaction in the same ledger must not change it.
	SmartEscrow    drops.SmartEscrowFees
	SmartEscrowSet bool

	// LedgerSequence is the current ledger sequence
	LedgerSequence uint32

	// SkipSignatureVerification skips signature checks (for testing/standalone)
	SkipSignatureVerification bool

	// Standalone indicates if running in standalone mode (relaxes some validation)
	Standalone bool

	// ReplayPreFixPayChanRecipientOwnerDir reproduces PaymentChannelCreate before
	// fixPayChanRecipientOwnerDir was enabled. Only historical replay tools should
	// set it; the zero value preserves rippled v3.2.0 behavior.
	ReplayPreFixPayChanRecipientOwnerDir bool

	// NetworkID is the network identifier for this node
	// Networks with ID > 1024 require NetworkID in transactions
	// Networks with ID <= 1024 are legacy networks and cannot have NetworkID in transactions
	NetworkID uint32

	// MaxFee is the maximum allowed fee in drops. When zero, preflight falls
	// back to DefaultMaxFee (100 billion XRP in drops, matching rippled's
	// INITIAL_XRP). Transactions with fees exceeding this are rejected in
	// preflight with temBAD_FEE.
	MaxFee uint64

	// ParentCloseTime is the close time of the parent ledger (in Ripple epoch seconds)
	// This is used for checking offer/escrow expiration
	ParentCloseTime uint32

	// ApplicationCloseTime is the successor header close time visible while
	// transactions are applied. It differs from ParentCloseTime during a closed
	// ledger build and from the accepted close time until the build is finalized.
	ApplicationCloseTime uint32
	// ApplicationCloseTimeSet distinguishes an explicitly supplied zero after
	// NetClock wraparound from an unset application close time.
	ApplicationCloseTimeSet bool

	// ParentHash is the hash of the parent ledger.
	// Used by pseudoAccountAddress for deterministic AMM account derivation.
	// Reference: rippled View.cpp pseudoAccountAddress uses view.info().parentHash
	ParentHash [32]byte

	// Rules contains the amendment rules for this ledger.
	// If nil, defaults to all amendments enabled (for backwards compatibility).
	Rules *amendment.Rules

	// NumberContextOverride reproduces test and historical contexts that selected
	// Number scale and universal arithmetic independently of ledger amendment
	// rules. Amendment-specific arithmetic remains derived from Rules.
	NumberContextOverride *state.NumberContext

	// OpenLedger identifies an open-ledger apply with fee adequacy checks.
	OpenLedger bool

	// ViewOpen identifies an open view on submit and held-transaction replay paths.
	ViewOpen bool

	// ApplyFlags controls transaction application behavior.
	// TapRETRY means this is not the tx's last pass: tec results from
	// preclaim are not applied (likelyToClaimFee = false), allowing the
	// tx to be retried on the next pass. TapDRY_RUN marks simulation and
	// bypasses preflight2 signature validity while retaining authorization.
	// TapProposal defers auxiliary signature-presence checks while a proposed
	// transaction is stored unsigned.
	// Reference: rippled Transactor.cpp / BuildLedger.cpp
	ApplyFlags ApplyFlags

	// ParentBatchID is set while applying an inner Batch transaction.
	ParentBatchID *[32]byte

	// Logger is the logger to use for this engine instance.
	// If nil, xrpllog.Discard() is used — safe for tests and zero-value construction.
	Logger xrpllog.Logger

	// FeeTrack scales the transaction-specific minimum fee on open views.
	// A nil tracker leaves the base fee unchanged.
	FeeTrack *feetrack.LoadFeeTrack

	// EnforceLoadFee identifies open-view queue application and admission paths.
	EnforceLoadFee bool

	// OffersConsidered accumulates walked offer steps for optional diagnostics.
	OffersConsidered *uint32
}

// Fees returns the signed amounts carried by the ledger.
func (c EngineConfig) Fees() drops.Fees {
	return drops.Fees{
		SmartEscrow:    c.SmartEscrow,
		SmartEscrowSet: c.SmartEscrowSet || c.SmartEscrow != (drops.SmartEscrowFees{}),
		Base:           drops.XRPAmount(c.BaseFee),
		Reserve:        drops.XRPAmount(c.ReserveBase),
		Increment:      drops.XRPAmount(c.ReserveIncrement),
	}
}

// CurrentCloseTime returns the application-view close time. The parent-time
// fallback preserves open-view behavior for callers that do not build a closed
// successor.
func (c EngineConfig) CurrentCloseTime() uint32 {
	if c.ApplicationCloseTimeSet {
		return c.ApplicationCloseTime
	}
	return c.ParentCloseTime
}

// RequireRules returns the amendment rules for this apply. Rules must be plumbed
// from the parent ledger's Amendments SLE; a nil Rules panics for the same
// reason Engine.rules() does — a silent AllSupportedRules fallback treats every
// amendment as enabled regardless of on-chain state, desyncing the engine from
// the ledger (the #401/#418 wedge). This is the single Rules fallback policy:
// Engine.rules() and ApplyContext.Rules() route through the same no-fallback
// rule. Tests must set Rules explicitly (amendment.AllSupportedRules() or
// EmptyRules()).
func (c EngineConfig) RequireRules() *amendment.Rules {
	if c.Rules == nil {
		panic("tx.EngineConfig: Rules is nil — every apply path must plumb " +
			"amendment.Rules from the parent ledger's Amendments SLE. Tests " +
			"should set Rules: amendment.AllSupportedRules() or EmptyRules() " +
			"explicitly.")
	}
	return c.Rules
}

// NumberContextForRules selects the Number scale rippled installs for rules.
// A nil Rules pointer represents work outside a ledger transaction and uses the
// corrected large scale and the MPTokensV2 and fixCleanup3_5_0 arithmetic.
func NumberContextForRules(rules *amendment.Rules) state.NumberContext {
	if rules == nil {
		return state.NewNumberContext(
			state.MantissaScaleForRulesWithFixes(false, false, false, false),
			true,
		).WithMPTokensV2(true).WithFixCleanup3_5_0(true)
	}
	return state.NewNumberContext(state.MantissaScaleForRulesWithFixes(
		true,
		rules.Enabled(amendment.FeatureSingleAssetVault) || rules.Enabled(amendment.FeatureLendingProtocol) || rules.MPTokensV2Enabled(),
		rules.FixCleanup3_2_0Enabled(),
		rules.FixCleanup3_3_0Enabled(),
	), true).WithMPTokensV2(rules.MPTokensV2Enabled()).
		WithFixCleanup3_5_0(rules.Enabled(amendment.FeatureFixCleanup3_5_0))
}

// NumberContext returns the immutable Number context for this transaction.
func (c EngineConfig) NumberContext() state.NumberContext {
	if c.NumberContextOverride != nil {
		mptokensV2 := c.Rules != nil && c.Rules.MPTokensV2Enabled()
		fixCleanup350 := c.Rules != nil && c.Rules.Enabled(amendment.FeatureFixCleanup3_5_0)
		return c.NumberContextOverride.WithMPTokensV2(mptokensV2).WithFixCleanup3_5_0(fixCleanup350)
	}
	return NumberContextForRules(c.RequireRules())
}

// IsViewOpen reports whether this apply targets the open ledger, mirroring
// rippled's view.open(). It is true on the direct open-ledger submission path
// (OpenLedger), on the TxQ apply/accept paths that run with OpenLedger=false
// yet are marked by EnforceLoadFee, and on the per-tx Submit / held-tx replay
// applies marked by ViewOpen. It is false only on the closed-view consensus
// build path. Internal-failure TER guards consult it to pick the
// telFAILED_PROCESSING (open) vs tecFAILED_PROCESSING (closed) variant.
func (c EngineConfig) IsViewOpen() bool {
	return c.OpenLedger || c.EnforceLoadFee || c.ViewOpen
}

type ReadOnlyLedgerView interface {
	state.ReadOnlyLedgerView

	// ForEach iterates over all state entries
	// If fn returns false, iteration stops early
	ForEach(fn func(key [32]byte, data []byte) bool) error

	// Succ returns the first entry with key > the given key.
	// Returns (key, data, true, nil) if found, or ([32]byte{}, nil, false, nil) if not.
	// Reference: rippled ReadView::succ() used for efficient ordered traversal.
	Succ(key [32]byte) ([32]byte, []byte, bool, error)

	// TxExists returns true if a transaction with the given hash has already been
	// applied to the current open ledger. Used by invariant checkers and duplicate
	// transaction detection.
	// Reference: rippled ReadView::txExists()
	TxExists(txID [32]byte) (bool, error)

	// LedgerSeq returns the building ledger's sequence number.
	// Reference: rippled ReadView::seq().
	LedgerSeq() uint32
}

type LedgerView interface {
	ReadOnlyLedgerView

	// Insert adds a new entry
	Insert(k keylet.Keylet, data []byte) error

	// Update modifies an existing entry
	Update(k keylet.Keylet, data []byte) error

	// Erase removes an entry
	Erase(k keylet.Keylet) error

	// AdjustDropsDestroyed records destroyed XRP
	AdjustDropsDestroyed(drops drops.XRPAmount) error
}

// ComputeTransactionHash computes the hash of a transaction.
// The hash is SHA512Half of the "TXN\x00" prefix + serialized transaction.
func ComputeTransactionHash(tx Transaction) ([32]byte, error) {
	return computeTransactionHash(tx)
}

// ComputeTransactionHashWithFlags selects the transaction identity used by an
// apply path. Normal application hashes the retained canonical wire bytes;
// simulation hashes the transaction's current fields so a prepared object can
// be changed before it is applied to the dry-run view.
func ComputeTransactionHashWithFlags(tx Transaction, flags ApplyFlags) ([32]byte, error) {
	if flags&TapDRY_RUN != 0 {
		return ComputeCurrentTransactionHash(tx)
	}
	return ComputeTransactionHash(tx)
}

// SerializeTransaction returns the canonical binary serialization used for a
// transaction ID and transaction-map leaf.
func SerializeTransaction(tx Transaction) ([]byte, error) {
	if rawBytes := tx.GetRawBytes(); len(rawBytes) > 0 {
		if tx.TxType() == TypeClawback {
			decoded, err := binarycodec.DecodeBytesAllowOverCap(rawBytes)
			if err != nil {
				return nil, err
			}
			if err := ValidateTemplateFields(tx.TxType(), decoded); err != nil {
				return nil, err
			}
		}
		return append([]byte(nil), rawBytes...), nil
	}
	return serializeCurrentTransaction(tx)
}

// ComputeCurrentTransactionHash computes the transaction ID from the current
// parsed fields, ignoring any original wire bytes retained on the object.
func ComputeCurrentTransactionHash(tx Transaction) ([32]byte, error) {
	txBytes, err := serializeCurrentTransaction(tx)
	if err != nil {
		return [32]byte{}, err
	}
	return hashWithTxnPrefix(txBytes), nil
}

// CurrentFieldsMatchRaw reports whether the transaction's current parsed fields
// still describe the retained wire transaction.
func CurrentFieldsMatchRaw(tx Transaction) (bool, error) {
	if len(tx.GetRawBytes()) == 0 {
		return true, nil
	}
	_, matches, err := currentFieldsIdentityWithRaw(tx)
	return matches, err
}

// CurrentFieldsIdentity computes the current transaction ID and checks its raw
// binding. Without raw bytes, matchesRaw is true even if hashing fails; callers
// may still verify signatures, but must not cache a verdict when err is non-nil.
func CurrentFieldsIdentity(tx Transaction) (id [32]byte, matchesRaw bool, err error) {
	if len(tx.GetRawBytes()) == 0 {
		id, err = ComputeCurrentTransactionHash(tx)
		return id, true, err
	}
	return currentFieldsIdentityWithRaw(tx)
}

func currentFieldsIdentityWithRaw(tx Transaction) ([32]byte, bool, error) {
	originalID, ok := tx.GetCommon().RawFieldsIdentity()
	if !ok {
		return [32]byte{}, false, nil
	}
	currentID, err := ComputeCurrentTransactionHash(tx)
	if err != nil {
		return [32]byte{}, false, err
	}
	return currentID, currentID == originalID, nil
}

// BindRawBytes associates wire bytes with the transaction's current parsed
// fields so later signature verification can detect object mutation.
func BindRawBytes(tx Transaction, raw []byte) error {
	if len(raw) == 0 {
		tx.SetRawBytes(nil)
		return nil
	}
	rawFields, err := binarycodec.DecodeBytesAllowOverCap(raw)
	if err != nil {
		return err
	}
	canonical, err := binarycodec.EncodeDecodedFields(rawFields)
	if err != nil {
		return err
	}
	return bindCanonicalRawBytes(tx, canonical)
}

func bindCanonicalRawBytes(tx Transaction, canonical []byte) error {
	_, alreadyBound := tx.GetCommon().RawFieldsIdentity()
	sameRaw := bytes.Equal(tx.GetRawBytes(), canonical)
	if alreadyBound && sameRaw {
		tx.SetRawBytes(canonical)
		return nil
	}
	currentFields, err := CurrentTransactionFields(tx)
	if err != nil {
		return err
	}
	currentBytes, err := binarycodec.EncodeDecodedFields(currentFields)
	if err != nil {
		return err
	}
	currentProjectionID := hashWithTxnPrefix(currentBytes)
	rawProjectionID := hashWithTxnPrefix(canonical)
	if currentProjectionID != rawProjectionID {
		return errors.New("raw transaction fields do not match transaction")
	}
	if tx.TxType() == TypeClawback {
		if err := ValidateTemplateFields(tx.TxType(), currentFields); err != nil {
			return err
		}
	}
	tx.SetRawBytes(canonical)
	tx.GetCommon().MarkRawFieldsIdentity(currentProjectionID)
	return nil
}

func serializeCurrentTransaction(tx Transaction) ([]byte, error) {
	txMap, err := CurrentTransactionFields(tx)
	if err != nil {
		return nil, err
	}
	if tx.TxType() == TypeClawback {
		if err := ValidateTemplateFields(tx.TxType(), txMap); err != nil {
			return nil, err
		}
	}
	return encodeCurrentTransactionFields(tx, txMap)
}

func encodeCurrentTransactionFields(tx Transaction, fields map[string]any) ([]byte, error) {
	if _, bound := tx.GetCommon().RawFieldsIdentity(); bound {
		return binarycodec.EncodeDecodedFields(fields)
	}
	return binarycodec.EncodeBytes(fields)
}

// CurrentTransactionFields returns the wire fields for the current transaction values.
func CurrentTransactionFields(tx Transaction) (map[string]any, error) {
	txMap, err := tx.Flatten()
	if err != nil {
		return nil, err
	}
	if txMap == nil {
		txMap = make(map[string]any)
	}
	tx.GetCommon().restoreArrayFields(txMap)
	PopulateRequiredWireFields(txMap, tx.GetCommon())
	return txMap, nil
}

// PopulateRequiredWireFields supplies required fields whose valid zero values
// are otherwise indistinguishable from absence in programmatic transactions.
func PopulateRequiredWireFields(txMap map[string]any, common *Common) {
	if _, ok := txMap["SigningPubKey"]; !ok {
		txMap["SigningPubKey"] = ""
	}
	if common.TicketSequence != nil {
		if _, ok := txMap["Sequence"]; !ok {
			txMap["Sequence"] = uint32(0)
		}
	}
}

// computeTransactionHash computes the hash of a transaction
// The hash is SHA512Half of the "TXN\x00" prefix + serialized transaction
func computeTransactionHash(tx Transaction) ([32]byte, error) {
	c := tx.GetCommon()

	// Fast path: id is memoised from the raw signed bytes (see cachedTxID).
	if rawBytes := tx.GetRawBytes(); len(rawBytes) > 0 {
		if c != nil && c.txIDCached {
			return c.cachedTxID, nil
		}
		if tx.TxType() == TypeClawback {
			fields, err := binarycodec.DecodeBytesAllowOverCap(rawBytes)
			if err != nil {
				return [32]byte{}, err
			}
			if err := ValidateTemplateFields(TypeClawback, fields); err != nil {
				return [32]byte{}, err
			}
		}
		hash := hashWithTxnPrefix(rawBytes)
		if c != nil {
			c.cachedTxID = hash
			c.txIDCached = true
		}
		return hash, nil
	}

	// No raw bytes: rebuilt from current field state each call, so not memoised.
	txBytes, err := SerializeTransaction(tx)
	if err != nil {
		return [32]byte{}, err
	}
	return hashWithTxnPrefix(txBytes), nil
}

// hashWithTxnPrefix returns SHA512Half of the "TXN\x00" prefix + txBytes.
func hashWithTxnPrefix(txBytes []byte) [32]byte {
	prefix := []byte{0x54, 0x58, 0x4E, 0x00} //nolint:prealloc // static 4-byte composite literal followed by a single append
	return sha512half.Sum(append(prefix, txBytes...))
}
