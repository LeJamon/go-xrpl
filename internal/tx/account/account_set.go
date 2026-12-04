package account

import (
	"encoding/hex"
	"strings"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

const (
	qualityOne     uint32 = 1000000000
	zeroHash128Hex        = "00000000000000000000000000000000"
)

func isZeroHash256(s string) bool {
	return strings.Trim(s, "0") == ""
}

func parseHash128(s string) ([16]byte, bool) {
	var value [16]byte
	decoded, err := hex.DecodeString(s)
	if err != nil || len(decoded) != len(value) {
		return value, false
	}
	copy(value[:], decoded)
	return value, true
}

// AccountSet modifies the properties of an account in the XRP Ledger.
type AccountSet struct {
	tx.BaseTx

	// ClearFlag is a flag to disable for this account
	ClearFlag *uint32 `json:"ClearFlag,omitempty" xrpl:"ClearFlag,omitempty"`

	// Domain is the domain associated with this account (hex-encoded)
	// Pointer to distinguish nil (not present) from "" (present but empty, for clearing)
	Domain *string `json:"Domain,omitempty" xrpl:"Domain,omitempty"`

	// EmailHash is MD5 hash of email for Gravatar (deprecated)
	EmailHash string `json:"EmailHash,omitempty" xrpl:"EmailHash,omitempty"`

	// MessageKey is a public key for sending encrypted messages
	// Pointer to distinguish nil (not present) from "" (present but empty, for clearing)
	MessageKey *string `json:"MessageKey,omitempty" xrpl:"MessageKey,omitempty"`

	// NFTokenMinter is the account allowed to mint NFTokens for this account
	NFTokenMinter string `json:"NFTokenMinter,omitempty" xrpl:"NFTokenMinter,omitempty"`

	// SetFlag is a flag to enable for this account
	SetFlag *uint32 `json:"SetFlag,omitempty" xrpl:"SetFlag,omitempty"`

	// TransferRate is the fee for transferring issued currencies (1e9 = 100%)
	TransferRate *uint32 `json:"TransferRate,omitempty" xrpl:"TransferRate,omitempty"`

	// TickSize is the tick size for offers involving this account's currencies
	TickSize *uint8 `json:"TickSize,omitempty" xrpl:"TickSize,omitempty"`

	// WalletLocator is arbitrary hex data (deprecated)
	WalletLocator string `json:"WalletLocator,omitempty" xrpl:"WalletLocator,omitempty"`

	// WalletSize is arbitrary data (deprecated)
	WalletSize *uint32 `json:"WalletSize,omitempty" xrpl:"WalletSize,omitempty"`
}

// Common transaction flags
const (
	// TxFlagFullyCanonicalSig indicates the signature is fully canonical
	TxFlagFullyCanonicalSig uint32 = 0x80000000
)

// AccountSet transaction flags (legacy)
// Reference: rippled SetAccount.cpp
const (
	// tfRequireDestTag requires destination tag
	AccountSetTxFlagRequireDestTag uint32 = 0x00010000
	// tfOptionalDestTag makes destination tag optional
	AccountSetTxFlagOptionalDestTag uint32 = 0x00020000
	// tfRequireAuth requires authorization
	AccountSetTxFlagRequireAuth uint32 = 0x00040000
	// tfOptionalAuth makes authorization optional
	AccountSetTxFlagOptionalAuth uint32 = 0x00080000
	// tfDisallowXRP disallows XRP payments
	AccountSetTxFlagDisallowXRP uint32 = 0x00100000
	// tfAllowXRP allows XRP payments
	AccountSetTxFlagAllowXRP uint32 = 0x00200000

	// tfAccountSetMask is the mask for valid AccountSet transaction flags.
	// Reference: rippled TxFlags.h tfAccountSetMask — carves out tfUniversal
	// (tfFullyCanonicalSig | tfInnerBatchTxn) as well as the AccountSet-specific flags.
	AccountSetTxFlagMask uint32 = ^(AccountSetTxFlagRequireDestTag |
		AccountSetTxFlagOptionalDestTag |
		AccountSetTxFlagRequireAuth |
		AccountSetTxFlagOptionalAuth |
		AccountSetTxFlagDisallowXRP |
		AccountSetTxFlagAllowXRP |
		tx.TfUniversal)
)

// Domain length limits
const (
	// MaxDomainLength is the maximum length of a domain in bytes
	MaxDomainLength = 256
)

// AccountSet account flags (for SetFlag/ClearFlag)
const (
	// asfRequireDest requires a destination tag
	AccountSetFlagRequireDest uint32 = 1
	// asfRequireAuth requires authorization for trust lines
	AccountSetFlagRequireAuth uint32 = 2
	// asfDisallowXRP disallows XRP payments to this account
	AccountSetFlagDisallowXRP uint32 = 3
	// asfDisableMaster disables the master key
	AccountSetFlagDisableMaster uint32 = 4
	// asfAccountTxnID enables AccountTxnID tracking
	AccountSetFlagAccountTxnID uint32 = 5
	// asfNoFreeze prevents freezing trust lines
	AccountSetFlagNoFreeze uint32 = 6
	// asfGlobalFreeze freezes all trust lines
	AccountSetFlagGlobalFreeze uint32 = 7
	// asfDefaultRipple enables rippling by default
	AccountSetFlagDefaultRipple uint32 = 8
	// asfDepositAuth requires deposit authorization
	AccountSetFlagDepositAuth uint32 = 9
	// asfAuthorizedNFTokenMinter enables NFToken minting
	AccountSetFlagAuthorizedNFTokenMinter uint32 = 10
	// asfDisallowIncomingNFTokenOffer disallows incoming NFT offers
	AccountSetFlagDisallowIncomingNFTokenOffer uint32 = 12
	// asfDisallowIncomingCheck disallows incoming checks
	AccountSetFlagDisallowIncomingCheck uint32 = 13
	// asfDisallowIncomingPayChan disallows incoming payment channels
	AccountSetFlagDisallowIncomingPayChan uint32 = 14
	// asfDisallowIncomingTrustline disallows incoming trust lines
	AccountSetFlagDisallowIncomingTrustline uint32 = 15
	// asfAllowTrustLineClawback enables clawback on trust lines
	AccountSetFlagAllowTrustLineClawback uint32 = 16
	// asfAllowTrustLineLocking enables trust-line locking for token escrow
	AccountSetFlagAllowTrustLineLocking uint32 = 17
)

// NewAccountSet creates a new AccountSet transaction
func NewAccountSet(account string) *AccountSet {
	return &AccountSet{
		BaseTx: *tx.NewBaseTx(tx.TypeAccountSet, account),
	}
}

func (a *AccountSet) TxType() tx.Type {
	return tx.TypeAccountSet
}

// Consequences marks the transaction a blocker when it changes authorization
// requirements or the master key, which can invalidate later queued
// transactions from the account.
func (a *AccountSet) Consequences() tx.Consequences {
	if a.GetFlags()&(AccountSetTxFlagRequireAuth|AccountSetTxFlagOptionalAuth) != 0 {
		return tx.Consequences{Blocker: true}
	}
	for _, flag := range []*uint32{a.SetFlag, a.ClearFlag} {
		if flag == nil {
			continue
		}
		switch *flag {
		case AccountSetFlagRequireAuth, AccountSetFlagDisableMaster, AccountSetFlagAccountTxnID:
			return tx.Consequences{Blocker: true}
		}
	}
	return tx.Consequences{}
}

// Reference: rippled SetAccount.cpp preflight()
func (a *AccountSet) Validate() error {
	return a.validate(nil)
}

func (a *AccountSet) PreflightWithRules(rules *amendment.Rules) error {
	if err := a.validate(rules); err != nil {
		return err
	}
	return a.PreflightRules(rules)
}

func (a *AccountSet) validate(rules *amendment.Rules) error {
	if err := a.BaseTx.Validate(); err != nil {
		return err
	}

	txFlags := a.GetFlags()

	// Cannot set and clear the same non-zero flag. SetFlag/ClearFlag of 0
	// (or both absent, which reads as 0) is a valid no-op.
	// Reference: rippled SetAccount.cpp:80-84
	var uSetFlag, uClearFlag uint32
	if a.SetFlag != nil {
		uSetFlag = *a.SetFlag
	}
	if a.ClearFlag != nil {
		uClearFlag = *a.ClearFlag
	}
	if uSetFlag != 0 && uSetFlag == uClearFlag {
		return ter.Errorf(ter.TemINVALID_FLAG, "cannot set and clear the same flag")
	}

	// Check for contradictory RequireAuth flags
	// Reference: rippled SetAccount.cpp:89-98
	setRequireAuth := (txFlags&AccountSetTxFlagRequireAuth != 0) ||
		(a.SetFlag != nil && *a.SetFlag == AccountSetFlagRequireAuth)
	clearRequireAuth := (txFlags&AccountSetTxFlagOptionalAuth != 0) ||
		(a.ClearFlag != nil && *a.ClearFlag == AccountSetFlagRequireAuth)
	if setRequireAuth && clearRequireAuth {
		return ter.Errorf(ter.TemINVALID_FLAG, "contradictory RequireAuth flags")
	}

	// Check for contradictory RequireDest flags
	// Reference: rippled SetAccount.cpp:103-112
	setRequireDest := (txFlags&AccountSetTxFlagRequireDestTag != 0) ||
		(a.SetFlag != nil && *a.SetFlag == AccountSetFlagRequireDest)
	clearRequireDest := (txFlags&AccountSetTxFlagOptionalDestTag != 0) ||
		(a.ClearFlag != nil && *a.ClearFlag == AccountSetFlagRequireDest)
	if setRequireDest && clearRequireDest {
		return ter.Errorf(ter.TemINVALID_FLAG, "contradictory RequireDest flags")
	}

	// Check for contradictory DisallowXRP flags
	// Reference: rippled SetAccount.cpp:117-126
	setDisallowXRP := (txFlags&AccountSetTxFlagDisallowXRP != 0) ||
		(a.SetFlag != nil && *a.SetFlag == AccountSetFlagDisallowXRP)
	clearDisallowXRP := (txFlags&AccountSetTxFlagAllowXRP != 0) ||
		(a.ClearFlag != nil && *a.ClearFlag == AccountSetFlagDisallowXRP)
	if setDisallowXRP && clearDisallowXRP {
		return ter.Errorf(ter.TemINVALID_FLAG, "contradictory DisallowXRP flags")
	}

	// TransferRate validation
	// Reference: rippled SetAccount.cpp:129-146
	if a.TransferRate != nil {
		tr := *a.TransferRate
		if tr != 0 && tr < protocol.TransferRateMin {
			return ter.Errorf(ter.TemBAD_TRANSFER_RATE, "transfer rate too small")
		}
		if tr > protocol.TransferRateMax {
			return ter.Errorf(ter.TemBAD_TRANSFER_RATE, "transfer rate too large")
		}
	}

	// TickSize validation
	// Reference: rippled SetAccount.cpp:149-159
	if a.TickSize != nil {
		ts := *a.TickSize
		if ts != 0 && (ts < protocol.TickSizeMin || ts > protocol.TickSizeMax) {
			return ter.Errorf(ter.TemBAD_TICK_SIZE, "tick size must be 0 or 3-16")
		}
	}

	// MessageKey validation
	// Reference: rippled SetAccount.cpp lines 161-168
	// If present and non-empty, must be a valid public key (ed25519 or secp256k1).
	if a.MessageKey != nil && *a.MessageKey != "" {
		mkBytes, err := hex.DecodeString(*a.MessageKey)
		if err != nil || !tx.IsValidPublicKey(mkBytes) {
			return ter.Errorf(ter.TelBAD_PUBLIC_KEY, "invalid message key specified")
		}
		if !tx.ValidPublicKeyForRules(mkBytes, rules) {
			return ter.Errorf(ter.TemMALFORMED, "weak Ed25519 message key")
		}
	}

	// Domain length validation
	// Reference: rippled SetAccount.cpp:170-175
	if a.Domain != nil {
		domain, err := hex.DecodeString(*a.Domain)
		if err != nil {
			return ter.Errorf(ter.TelBAD_DOMAIN, "invalid domain encoding")
		}
		if len(domain) > MaxDomainLength {
			return ter.Errorf(ter.TelBAD_DOMAIN, "domain too long")
		}
	}

	if a.EmailHash != "" {
		if _, ok := parseHash128(a.EmailHash); !ok {
			return ter.Errorf(ter.TemMALFORMED, "invalid email hash")
		}
	}

	return nil
}

// GetFlagsMask adopts the engine FlagsMasker seam with the AccountSet-specific
// invalid-flags mask, checked at preflight0 (rippled SetAccount::getFlagsMask =
// tfAccountSetMask).
func (a *AccountSet) GetFlagsMask(rules *amendment.Rules) uint32 {
	return AccountSetTxFlagMask
}

// PreflightRules runs the NFTokenMinter field-pairing check as part of the
// preflight body, before any ledger-state check.
func (a *AccountSet) PreflightRules(rules *amendment.Rules) error {
	if r := a.validateNFTokenMinter(); r != ter.TesSUCCESS {
		return ter.Errorf(r, "invalid NFTokenMinter field pairing")
	}
	return nil
}

func (a *AccountSet) validateNFTokenMinter() ter.Result {
	hasMinter := a.FieldPresent("NFTokenMinter", a.NFTokenMinter != "")
	if a.SetFlag != nil && *a.SetFlag == AccountSetFlagAuthorizedNFTokenMinter && !hasMinter {
		return ter.TemMALFORMED
	}
	if a.ClearFlag != nil && *a.ClearFlag == AccountSetFlagAuthorizedNFTokenMinter && hasMinter {
		return ter.TemMALFORMED
	}
	return ter.TesSUCCESS
}

func (a *AccountSet) Flatten() (map[string]any, error) {
	fields, err := tx.ReflectFlatten(a)
	if err != nil {
		return nil, err
	}
	if a.EmailHash == "" && a.HasField("EmailHash") {
		fields["EmailHash"] = zeroHash128Hex
	}
	return fields, nil
}

// EnableRequireDest enables the require destination tag flag
func (a *AccountSet) EnableRequireDest() {
	flag := AccountSetFlagRequireDest
	a.SetFlag = &flag
}

// EnableDepositAuth enables deposit authorization
func (a *AccountSet) EnableDepositAuth() {
	flag := AccountSetFlagDepositAuth
	a.SetFlag = &flag
}

// EnableDefaultRipple enables default rippling
func (a *AccountSet) EnableDefaultRipple() {
	flag := AccountSetFlagDefaultRipple
	a.SetFlag = &flag
}

// Preclaim runs AccountSet's ledger-aware gates in rippled AccountSet::preclaim
// order: the RequireAuth owner-directory gate before the Clawback/NoFreeze
// mutual-exclusion gates. go-xrpl previously folded both into Apply with Clawback
// first; that mis-ordered the TER for an account that both enables auth (a legacy
// tfRequireAuth) and sets AllowTrustLineClawback while already carrying NoFreeze
// with a non-empty owner directory — rippled returns tecOWNERS from the
// RequireAuth gate, not tecNO_PERMISSION from the Clawback gate. The flag
// mutations stay in Apply (rippled doApply).
func (a *AccountSet) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(a.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	sle, err := tx.ReadAccountRoot(view, accountID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if sle == nil {
		return ter.TerNO_ACCOUNT
	}

	var uSetFlag uint32
	if a.SetFlag != nil {
		uSetFlag = *a.SetFlag
	}
	uTxFlags := a.GetFlags()
	bSetRequireAuth := (uTxFlags&AccountSetTxFlagRequireAuth != 0) || uSetFlag == AccountSetFlagRequireAuth

	// RequireAuth: enabling auth requires an empty owner directory. Under an
	// open-ledger retry this is terOWNERS (retry when the directory may drain
	// later); otherwise tecOWNERS.
	if bSetRequireAuth && (sle.Flags&state.LsfRequireAuth) == 0 {
		if !ownerDirIsEmpty(view, accountID) {
			if (config.ApplyFlags & tx.TapRETRY) != 0 {
				return ter.TerOWNERS
			}
			return ter.TecOWNERS
		}
	}

	if uSetFlag == AccountSetFlagAllowTrustLineClawback {
		if sle.Flags&state.LsfNoFreeze != 0 {
			return ter.TecNO_PERMISSION
		}
		if !ownerDirIsEmpty(view, accountID) {
			return ter.TecOWNERS
		}
	} else if uSetFlag == AccountSetFlagNoFreeze && sle.Flags&state.LsfAllowTrustLineClawback != 0 {
		return ter.TecNO_PERMISSION
	}
	return ter.TesSUCCESS
}

func (a *AccountSet) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("account set apply",
		"account", a.Account,
		"setFlag", a.SetFlag,
		"clearFlag", a.ClearFlag,
	)

	account := ctx.Account
	uFlagsIn := account.Flags
	uFlagsOut := uFlagsIn

	var uSetFlag, uClearFlag uint32
	if a.SetFlag != nil {
		uSetFlag = *a.SetFlag
	}
	if a.ClearFlag != nil {
		uClearFlag = *a.ClearFlag
	}

	// Legacy AccountSet flags: RequireAuth, RequireDestTag and DisallowXRP can be
	// driven by either the asf SetFlag/ClearFlag field or the legacy tx Flags bits.
	// Reference: rippled SetAccount.cpp doApply() lines 326-339
	uTxFlags := a.GetFlags()
	bSetRequireDest := (uTxFlags&AccountSetTxFlagRequireDestTag != 0) || uSetFlag == AccountSetFlagRequireDest
	bClearRequireDest := (uTxFlags&AccountSetTxFlagOptionalDestTag != 0) || uClearFlag == AccountSetFlagRequireDest
	bSetRequireAuth := (uTxFlags&AccountSetTxFlagRequireAuth != 0) || uSetFlag == AccountSetFlagRequireAuth
	bClearRequireAuth := (uTxFlags&AccountSetTxFlagOptionalAuth != 0) || uClearFlag == AccountSetFlagRequireAuth
	bSetDisallowXRP := (uTxFlags&AccountSetTxFlagDisallowXRP != 0) || uSetFlag == AccountSetFlagDisallowXRP
	bClearDisallowXRP := (uTxFlags&AccountSetTxFlagAllowXRP != 0) || uClearFlag == AccountSetFlagDisallowXRP

	// RequireAuth flag mutation. The owner-directory gate and the Clawback /
	// NoFreeze mutual-exclusion gates run in Preclaim (rippled AccountSet::preclaim).
	if bSetRequireAuth && (uFlagsIn&state.LsfRequireAuth) == 0 {
		uFlagsOut |= state.LsfRequireAuth
	}
	if bClearRequireAuth && (uFlagsIn&state.LsfRequireAuth) != 0 {
		uFlagsOut &^= state.LsfRequireAuth
	}

	// RequireDestTag
	if bSetRequireDest && (uFlagsIn&state.LsfRequireDestTag) == 0 {
		uFlagsOut |= state.LsfRequireDestTag
	}
	if bClearRequireDest && (uFlagsIn&state.LsfRequireDestTag) != 0 {
		uFlagsOut &^= state.LsfRequireDestTag
	}

	// DisallowXRP
	if bSetDisallowXRP && (uFlagsIn&state.LsfDisallowXRP) == 0 {
		uFlagsOut |= state.LsfDisallowXRP
	}
	if bClearDisallowXRP && (uFlagsIn&state.LsfDisallowXRP) != 0 {
		uFlagsOut &^= state.LsfDisallowXRP
	}

	// DisableMaster
	// Reference: rippled SetAccount.cpp:402-418
	if uSetFlag == AccountSetFlagDisableMaster && (uFlagsIn&state.LsfDisableMaster) == 0 {
		// Must use master key to disable master key.
		// Reference: rippled SetAccount.cpp:404-408
		if !ctx.SignedWithMaster {
			return ter.TecNEED_MASTER_KEY
		}
		// Account has no regular key or multi-signer signer list.
		// Reference: rippled SetAccount.cpp:410-415
		hasRegularKey := account.RegularKey != ""
		hasSignerList, _ := ctx.View.Exists(keylet.SignerList(ctx.AccountID))
		if !hasRegularKey && !hasSignerList {
			return ter.TecNO_ALTERNATIVE_KEY
		}
		uFlagsOut |= state.LsfDisableMaster
	}
	if uClearFlag == AccountSetFlagDisableMaster && (uFlagsIn&state.LsfDisableMaster) != 0 {
		uFlagsOut &^= state.LsfDisableMaster
	}

	// DefaultRipple
	if uSetFlag == AccountSetFlagDefaultRipple {
		uFlagsOut |= state.LsfDefaultRipple
	} else if uClearFlag == AccountSetFlagDefaultRipple {
		uFlagsOut &^= state.LsfDefaultRipple
	}

	// NoFreeze (cannot be cleared once set)
	// Reference: rippled SetAccount.cpp lines 444-454
	// Must be signed with master key (unless master is already disabled)
	if uSetFlag == AccountSetFlagNoFreeze {
		if !ctx.SignedWithMaster && (uFlagsIn&state.LsfDisableMaster) == 0 {
			return ter.TecNEED_MASTER_KEY
		}
		uFlagsOut |= state.LsfNoFreeze
	}

	// GlobalFreeze
	if uSetFlag == AccountSetFlagGlobalFreeze {
		uFlagsOut |= state.LsfGlobalFreeze
	}
	if uSetFlag != AccountSetFlagGlobalFreeze && uClearFlag == AccountSetFlagGlobalFreeze {
		if (uFlagsOut & state.LsfNoFreeze) == 0 {
			uFlagsOut &^= state.LsfGlobalFreeze
		}
	}

	// AccountTxnID: enabling makes the field present (initial value zero),
	// mirroring rippled SetAccount.cpp makeFieldPresent(sfAccountTxnID); the
	// account's next transaction updates it to that tx's ID. Clearing removes
	// the field. Presence is tracked separately so a present-zero value (after
	// enable, before the next tx) round-trips instead of being treated as absent.
	if uSetFlag == AccountSetFlagAccountTxnID && !account.HasAccountTxnID {
		account.HasAccountTxnID = true
		account.AccountTxnID = [32]byte{}
	}
	if uClearFlag == AccountSetFlagAccountTxnID {
		account.HasAccountTxnID = false
		account.AccountTxnID = [32]byte{}
	}

	// DepositAuth
	if uSetFlag == AccountSetFlagDepositAuth {
		uFlagsOut |= state.LsfDepositAuth
	} else if uClearFlag == AccountSetFlagDepositAuth {
		uFlagsOut &^= state.LsfDepositAuth
	}

	// AuthorizedNFTokenMinter
	if uSetFlag == AccountSetFlagAuthorizedNFTokenMinter {
		account.NFTokenMinter = a.NFTokenMinter
		if account.NFTokenMinter == "" {
			// A zero-length NFTokenMinter is present and sets the default account.
			account.NFTokenMinter = protocol.ZeroAccount
		}
	}
	if uClearFlag == AccountSetFlagAuthorizedNFTokenMinter {
		account.NFTokenMinter = ""
	}

	// Disallow Incoming flags
	if uSetFlag == AccountSetFlagDisallowIncomingNFTokenOffer {
		uFlagsOut |= state.LsfDisallowIncomingNFTokenOffer
	} else if uClearFlag == AccountSetFlagDisallowIncomingNFTokenOffer {
		uFlagsOut &^= state.LsfDisallowIncomingNFTokenOffer
	}

	if uSetFlag == AccountSetFlagDisallowIncomingCheck {
		uFlagsOut |= state.LsfDisallowIncomingCheck
	} else if uClearFlag == AccountSetFlagDisallowIncomingCheck {
		uFlagsOut &^= state.LsfDisallowIncomingCheck
	}

	if uSetFlag == AccountSetFlagDisallowIncomingPayChan {
		uFlagsOut |= state.LsfDisallowIncomingPayChan
	} else if uClearFlag == AccountSetFlagDisallowIncomingPayChan {
		uFlagsOut &^= state.LsfDisallowIncomingPayChan
	}

	if uSetFlag == AccountSetFlagDisallowIncomingTrustline {
		uFlagsOut |= state.LsfDisallowIncomingTrustline
	} else if uClearFlag == AccountSetFlagDisallowIncomingTrustline {
		uFlagsOut &^= state.LsfDisallowIncomingTrustline
	}

	// AllowTrustLineClawback cannot be cleared once set.
	// Reference: rippled SetAccount.cpp doApply() lines 663-668
	if uSetFlag == AccountSetFlagAllowTrustLineClawback {
		uFlagsOut |= state.LsfAllowTrustLineClawback
	}

	// AllowTrustLineLocking (gated by featureTokenEscrow)
	if ctx.Rules().Enabled(amendment.FeatureTokenEscrow) {
		if uSetFlag == AccountSetFlagAllowTrustLineLocking && (uFlagsIn&state.LsfAllowTrustLineLocking) == 0 {
			uFlagsOut |= state.LsfAllowTrustLineLocking
		}
		if uClearFlag == AccountSetFlagAllowTrustLineLocking && (uFlagsIn&state.LsfAllowTrustLineLocking) != 0 {
			uFlagsOut &^= state.LsfAllowTrustLineLocking
		}
	}

	// Domain
	// Reference: rippled SetAccount.cpp lines 565-579 — isFieldPresent(sfDomain)
	// If field present and empty → makeFieldAbsent; else → setFieldVL
	if a.Domain != nil {
		if *a.Domain == "" {
			account.Domain = ""
		} else {
			decoded, err := hex.DecodeString(*a.Domain)
			if err != nil || len(decoded) > MaxDomainLength {
				return ter.TelBAD_DOMAIN
			}
			account.Domain = string(decoded)
		}
	}

	// EmailHash
	// Reference: rippled SetAccount.cpp lines 508-522 — zero hash → makeFieldAbsent
	if a.EmailHash != "" || a.HasField("EmailHash") {
		var emailHash [16]byte
		if a.EmailHash != "" {
			var ok bool
			emailHash, ok = parseHash128(a.EmailHash)
			if !ok {
				return ter.TemMALFORMED
			}
		}
		if emailHash == ([16]byte{}) {
			account.EmailHash = ""
		} else {
			account.EmailHash = a.EmailHash
		}
	}

	// MessageKey
	// Reference: rippled SetAccount.cpp lines 546-560 — empty blob → makeFieldAbsent
	if a.MessageKey != nil {
		if *a.MessageKey == "" {
			account.MessageKey = ""
		} else {
			account.MessageKey = *a.MessageKey
		}
	}

	// WalletLocator
	// Reference: rippled SetAccount.cpp lines 527-541 — zero hash → makeFieldAbsent
	if a.WalletLocator != "" {
		if isZeroHash256(a.WalletLocator) {
			account.WalletLocator = ""
		} else {
			account.WalletLocator = a.WalletLocator
		}
	}

	// TransferRate
	// Range is validated in preflight; doApply only chooses unset vs set.
	// Reference: rippled SetAccount.cpp:582-597
	if a.TransferRate != nil {
		rate := *a.TransferRate
		if rate == 0 || rate == qualityOne {
			account.TransferRate = 0
		} else {
			account.TransferRate = rate
		}
	}

	// TickSize
	if a.TickSize != nil {
		tickSize := *a.TickSize
		if tickSize == 0 || tickSize == protocol.TickSizeMax {
			account.TickSize = 0
		} else {
			account.TickSize = tickSize
		}
	}

	// Update flags if changed
	if uFlagsIn != uFlagsOut {
		account.Flags = uFlagsOut
	}

	return ter.TesSUCCESS
}

// ownerDirIsEmpty reports whether the account's owner directory has no
// entries. Missing, unreadable, or unparseable directories are treated as
// empty — matching rippled's dirIsEmpty semantics.
//
// An anchor (root) page may be empty of indexes while subsequent pages
// still hold entries; in that case IndexNext is non-zero and the directory
// is not empty.
//
// Reference: rippled View.cpp dirIsEmpty (lines 905-911).
func ownerDirIsEmpty(view tx.ReadOnlyLedgerView, accountID [20]byte) bool {
	key := keylet.OwnerDir(accountID)
	exists, err := view.Exists(key)
	if err != nil || !exists {
		return true
	}
	data, err := view.Read(key)
	if err != nil {
		return true
	}
	dirNode, err := state.ParseDirectoryNode(data)
	if err != nil {
		return true
	}
	if len(dirNode.Indexes) > 0 {
		return false
	}
	return dirNode.IndexNext == 0
}
