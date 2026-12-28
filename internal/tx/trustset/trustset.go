package trustset

import (
	"encoding/json"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// TrustSet creates or modifies a trust line between two accounts.
type TrustSet struct {
	tx.BaseTx

	LimitAmount *tx.Amount `json:"LimitAmount,omitempty" xrpl:"LimitAmount,omitempty,amount"`

	// QualityIn is the quality in (1e9 = 1:1) - optional
	QualityIn *uint32 `json:"QualityIn,omitempty" xrpl:"QualityIn,omitempty"`

	// QualityOut is the quality out (1e9 = 1:1) - optional
	QualityOut *uint32 `json:"QualityOut,omitempty" xrpl:"QualityOut,omitempty"`
}

// TrustSet transaction flags
// Reference: rippled SetTrust.cpp
const (
	// tfSetfAuth authorizes the other party to hold currency
	TrustSetFlagSetfAuth uint32 = 0x00010000
	// tfSetNoRipple blocks rippling on this trust line
	TrustSetFlagSetNoRipple uint32 = 0x00020000
	// tfClearNoRipple clears the no ripple flag
	TrustSetFlagClearNoRipple uint32 = 0x00040000
	// tfSetFreeze freezes the trust line
	TrustSetFlagSetFreeze uint32 = 0x00100000
	// tfClearFreeze clears the freeze flag
	TrustSetFlagClearFreeze uint32 = 0x00200000
	// tfSetDeepFreeze deep freezes the trust line (requires featureDeepFreeze)
	TrustSetFlagSetDeepFreeze uint32 = 0x00400000
	// tfClearDeepFreeze clears the deep freeze flag
	TrustSetFlagClearDeepFreeze uint32 = 0x00800000

	// tfTrustSetMask is the mask for valid TrustSet transaction flags.
	// Reference: rippled TxFlags.h tfTrustSetMask — carves out tfUniversal
	// (tfFullyCanonicalSig | tfInnerBatchTxn) so inner Batch txs aren't rejected.
	TrustSetFlagMask uint32 = ^(TrustSetFlagSetfAuth |
		TrustSetFlagSetNoRipple |
		TrustSetFlagClearNoRipple |
		TrustSetFlagSetFreeze |
		TrustSetFlagClearFreeze |
		TrustSetFlagSetDeepFreeze |
		TrustSetFlagClearDeepFreeze |
		tx.TfUniversal)
)

// NewTrustSet creates a new TrustSet transaction
func NewTrustSet(account string, limitAmount tx.Amount) *TrustSet {
	return &TrustSet{
		BaseTx:      *tx.NewBaseTx(tx.TypeTrustSet, account),
		LimitAmount: &limitAmount,
	}
}

// UnmarshalJSON keeps an omitted limit distinct from an invalid explicit null.
func (t *TrustSet) UnmarshalJSON(data []byte) error {
	type alias TrustSet
	decoded := struct {
		LimitAmount json.RawMessage `json:"LimitAmount"`
		*alias
	}{alias: (*alias)(t)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.LimitAmount != nil {
		limit, err := state.AmountFromJSON(decoded.LimitAmount)
		if err != nil {
			return err
		}
		t.LimitAmount = &limit
	}
	return nil
}

// GetLimitAmount reads an omitted limit as zero XRP without adding it to the signed fields.
func (t *TrustSet) GetLimitAmount() tx.Amount {
	if t.LimitAmount == nil {
		return tx.NewXRPAmount(0)
	}
	return *t.LimitAmount
}

func (t *TrustSet) TxType() tx.Type {
	return tx.TypeTrustSet
}

// cMaxNativeN is the largest legal native (XRP) mantissa: the total XRP supply
// in drops. A native LimitAmount whose magnitude exceeds it is temBAD_AMOUNT.
// Reference: rippled STAmount::cMaxNativeN / isLegalNet.
const cMaxNativeN int64 = 100_000_000_000_000_000

func (t *TrustSet) Validate() error {
	return t.validate(nil)
}

func (t *TrustSet) PreflightWithRules(rules *amendment.Rules) error {
	return t.validate(rules)
}

func (t *TrustSet) validate(rules *amendment.Rules) error {
	if err := t.BaseTx.Validate(); err != nil {
		return err
	}
	if rules != nil && !rules.DeepFreezeEnabled() &&
		t.GetFlags()&(TrustSetFlagSetDeepFreeze|TrustSetFlagClearDeepFreeze) != 0 {
		return ter.Errorf(ter.TemINVALID_FLAG, "deep freeze flags require the DeepFreeze amendment")
	}

	// isLegalNet: a native limit whose magnitude exceeds the total XRP supply is
	// temBAD_AMOUNT, checked before the native -> temBAD_LIMIT rejection.
	limit := t.GetLimitAmount()
	if limit.IsNative() {
		mag := limit.Drops()
		if mag < 0 {
			mag = -mag
		}
		if mag > cMaxNativeN {
			return ter.Errorf(ter.TemBAD_AMOUNT, "limit amount exceeds maximum")
		}
		return ter.Errorf(ter.TemBAD_LIMIT, "cannot create trust line for XRP")
	}

	if limit.Currency == "" {
		return ter.Errorf(ter.TemBAD_CURRENCY, "currency is required")
	}

	// Check for XRP currency code
	if limit.Currency == "XRP" {
		return ter.Errorf(ter.TemBAD_CURRENCY, "cannot use XRP as IOU currency")
	}
	if keylet.CurrencyBytes(limit.Currency) == keylet.BadCurrency() {
		return ter.Errorf(ter.TemBAD_CURRENCY, "invalid currency")
	}

	// Negative limit is not allowed
	if limit.IsNegative() {
		return ter.Errorf(ter.TemBAD_LIMIT, "negative credit limit")
	}

	// Check if destination makes sense
	// In rippled, preflight checks: if (!issuer || issuer == noAccount())
	// noAccount() is ACCOUNT_ONE = rrrrrrrrrrrrrrrrrrrrBZbvji
	if limit.Issuer == "" || limit.Issuer == "rrrrrrrrrrrrrrrrrrrrBZbvji" {
		return ter.Errorf(ter.TemDST_NEEDED, "issuer is required")
	}

	return nil
}

func (t *TrustSet) GetFlagsMask(rules *amendment.Rules) uint32 {
	return TrustSetFlagMask
}

func (t *TrustSet) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(t)
}

// SetNoRipple sets the no ripple flag on this trust line
func (t *TrustSet) SetNoRipple() {
	flags := t.GetFlags() | TrustSetFlagSetNoRipple
	t.SetFlags(flags)
}

// ClearNoRipple clears the no ripple flag on this trust line
func (t *TrustSet) ClearNoRipple() {
	flags := t.GetFlags() | TrustSetFlagClearNoRipple
	t.SetFlags(flags)
}

// SetFreeze freezes this trust line
func (t *TrustSet) SetFreeze() {
	flags := t.GetFlags() | TrustSetFlagSetFreeze
	t.SetFlags(flags)
}

// computeFreezeFlags computes the resulting trust line flags after applying
// freeze/deep-freeze flag changes. Matches rippled's computeFreezeFlags() exactly.
// Reference: rippled SetTrust.cpp lines 34-64
func computeFreezeFlags(
	uFlags uint32,
	bHigh bool,
	bNoFreeze bool,
	bSetFreeze bool,
	bClearFreeze bool,
	bSetDeepFreeze bool,
	bClearDeepFreeze bool,
) uint32 {
	if bSetFreeze && !bClearFreeze && !bNoFreeze {
		if bHigh {
			uFlags |= state.LsfHighFreeze
		} else {
			uFlags |= state.LsfLowFreeze
		}
	} else if bClearFreeze && !bSetFreeze {
		if bHigh {
			uFlags &^= state.LsfHighFreeze
		} else {
			uFlags &^= state.LsfLowFreeze
		}
	}
	if bSetDeepFreeze && !bClearDeepFreeze && !bNoFreeze {
		if bHigh {
			uFlags |= state.LsfHighDeepFreeze
		} else {
			uFlags |= state.LsfLowDeepFreeze
		}
	} else if bClearDeepFreeze && !bSetDeepFreeze {
		if bHigh {
			uFlags &^= state.LsfHighDeepFreeze
		} else {
			uFlags &^= state.LsfLowDeepFreeze
		}
	}
	return uFlags
}

func (t *TrustSet) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(t.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	account, err := tx.ReadAccountRoot(view, accountID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if account == nil {
		return ter.TerNO_ACCOUNT
	}

	flags := t.GetFlags()
	if flags&TrustSetFlagSetfAuth != 0 && account.Flags&state.LsfRequireAuth == 0 {
		return ter.TefNO_AUTH_REQUIRED
	}

	limit := t.GetLimitAmount()
	issuerID, err := state.DecodeAccountID(limit.Issuer)
	if err != nil {
		return ter.TemBAD_ISSUER
	}
	if accountID == issuerID {
		return ter.TemDST_IS_SRC
	}

	issuer, err := tx.ReadAccountRoot(view, issuerID)
	if err != nil {
		return ter.TefINTERNAL
	}
	rules := config.RequireRules()
	if issuer == nil && (rules.Enabled(amendment.FeatureAMM) || rules.Enabled(amendment.FeatureSingleAssetVault)) {
		return ter.TecNO_DST
	}
	if issuer != nil && (issuer.Flags&state.LsfDisallowIncomingTrustline != 0 || issuer.IsPseudoAccount()) {
		exists, err := view.Exists(keylet.Line(accountID, issuerID, limit.Currency))
		if err != nil {
			return ter.TefINTERNAL
		}
		if !exists && issuer.Flags&state.LsfDisallowIncomingTrustline != 0 {
			return ter.TecNO_PERMISSION
		}
		if issuer.IsPseudoAccount() {
			if result := checkPseudoIssuer(view, issuer, limit.Currency, exists); result != ter.TesSUCCESS {
				return result
			}
		}
	}

	if !rules.DeepFreezeEnabled() {
		return ter.TesSUCCESS
	}
	noFreeze := account.Flags&state.LsfNoFreeze != 0
	setFreeze := flags&TrustSetFlagSetFreeze != 0
	clearFreeze := flags&TrustSetFlagClearFreeze != 0
	setDeepFreeze := flags&TrustSetFlagSetDeepFreeze != 0
	clearDeepFreeze := flags&TrustSetFlagClearDeepFreeze != 0
	if (setFreeze || setDeepFreeze) && (noFreeze || clearFreeze || clearDeepFreeze) {
		return ter.TecNO_PERMISSION
	}

	line, err := tx.ReadRippleState(view, accountID, issuerID, limit.Currency)
	if err != nil {
		return ter.TefINTERNAL
	}
	var currentFlags uint32
	if line != nil {
		currentFlags = line.Flags
	}
	high := state.CompareAccountIDs(accountID, issuerID) > 0
	resultFlags := computeFreezeFlags(currentFlags, high, noFreeze, setFreeze, clearFreeze, setDeepFreeze, clearDeepFreeze)
	freeze, deep := state.LsfLowFreeze, state.LsfLowDeepFreeze
	if high {
		freeze, deep = state.LsfHighFreeze, state.LsfHighDeepFreeze
	}
	if resultFlags&deep != 0 && resultFlags&freeze == 0 {
		return ter.TecNO_PERMISSION
	}
	return ter.TesSUCCESS
}

func checkPseudoIssuer(view tx.ReadOnlyLedgerView, issuer *state.AccountRoot, currency string, exists bool) ter.Result {
	switch {
	case issuer.HasAMMID():
		if exists {
			return ter.TesSUCCESS
		}
		data, err := view.Read(keylet.AMMByID(issuer.AMMID))
		if err != nil || data == nil {
			return ter.TecINTERNAL
		}
		pool, err := amm.ParseAMMData(data)
		if err != nil {
			return ter.TecINTERNAL
		}
		if amm.IsAMMEmpty(pool) {
			return ter.TecAMM_EMPTY
		}
		if keylet.CurrencyBytes(pool.LPTokenBalance.Currency) != keylet.CurrencyBytes(currency) {
			return ter.TecNO_PERMISSION
		}
	case issuer.HasVaultID() || issuer.HasLoanBrokerID():
		if !exists {
			return ter.TecNO_PERMISSION
		}
	default:
		return ter.TecPSEUDO_ACCOUNT
	}
	return ter.TesSUCCESS
}

// Apply applies a TrustSet transaction to the ledger state.
// Reference: rippled SetTrust.cpp doApply
func (t *TrustSet) Apply(ctx *tx.ApplyContext) ter.Result {
	limitAmount := t.GetLimitAmount()
	ctx.Log.Trace("trust set apply",
		"account", t.Account,
		"currency", limitAmount.Currency,
		"issuer", limitAmount.Issuer,
		"value", limitAmount.Value(),
		"qualityIn", t.QualityIn,
		"qualityOut", t.QualityOut,
		"flags", t.GetFlags(),
	)

	accountID, err := state.DecodeAccountID(ctx.Account.Account)
	if err != nil {
		return ter.TefINTERNAL
	}
	issuerAccountID, err := state.DecodeAccountID(limitAmount.Issuer)
	if err != nil {
		return ter.TemBAD_ISSUER
	}
	issuerKey := keylet.Account(issuerAccountID)

	txFlags := t.GetFlags()
	bSetAuth := (txFlags & TrustSetFlagSetfAuth) != 0
	bSetNoRipple := (txFlags & TrustSetFlagSetNoRipple) != 0
	bClearNoRipple := (txFlags & TrustSetFlagClearNoRipple) != 0
	bSetFreeze := (txFlags & TrustSetFlagSetFreeze) != 0
	bClearFreeze := (txFlags & TrustSetFlagClearFreeze) != 0
	bSetDeepFreeze := (txFlags & TrustSetFlagSetDeepFreeze) != 0
	bClearDeepFreeze := (txFlags & TrustSetFlagClearDeepFreeze) != 0

	usesReserveSponsor, result := ctx.UsesReserveSponsorFor(ctx.AccountID, ctx.Account)
	if result != ter.TesSUCCESS {
		return result
	}
	effectiveOwners, ok := tx.EffectiveOwnerCount(ctx.Account, 0)
	if !ok {
		return ter.TefINTERNAL
	}
	requiresReserve := usesReserveSponsor || effectiveOwners >= 2
	// mPriorBalance is the balance BEFORE fee deduction, matching rippled's
	// Transactor::mPriorBalance (set before doApply is called).
	mPriorBalance := ctx.PriorBalance()

	// Determine low/high accounts (for consistent trust line ordering)
	bHigh := state.CompareAccountIDs(accountID, issuerAccountID) > 0
	bNoFreeze := (ctx.Account.Flags & state.LsfNoFreeze) != 0

	issuerAccount, err := tx.ReadAccountRoot(ctx.View, issuerAccountID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if issuerAccount == nil {
		return ter.TecNO_DST
	}
	trustLineKey := keylet.Line(accountID, issuerAccountID, limitAmount.Currency)
	trustLineExists, err := ctx.View.Exists(trustLineKey)
	if err != nil {
		return ter.TefINTERNAL
	}

	// Parse quality values from transaction
	var uQualityIn, uQualityOut uint32
	bQualityIn := t.QualityIn != nil
	bQualityOut := t.QualityOut != nil

	if bQualityIn {
		uQualityIn = *t.QualityIn
	}
	if bQualityOut {
		uQualityOut = *t.QualityOut
		if uQualityOut == protocol.QualityOne {
			uQualityOut = 0
		}
	}

	if !trustLineExists {
		// Setting a non-existent line to defaults is redundant.
		// Reference: rippled SetTrust.cpp lines 698-708
		if limitAmount.IsZero() && !bSetAuth && (!bQualityIn || uQualityIn == 0) && (!bQualityOut || uQualityOut == 0) {
			return ter.TecNO_LINE_REDUNDANT
		}

		// Check account has reserve for new trust line
		// Reference: rippled SetTrust.cpp line 710: mPriorBalance < reserveCreate
		if requiresReserve {
			result = ctx.CheckReserveFor(ctx.AccountID, ctx.Account, mPriorBalance, 1, 0, ter.TecNO_LINE_INSUF_RESERVE)
		}
		if result != ter.TesSUCCESS {
			ctx.Log.Warn("trust set: insufficient reserve for new trust line",
				"balance", mPriorBalance,
			)
			return result
		}
		sponsorAddress, result := tx.IncreaseOwnerCount(ctx, ctx.AccountID, ctx.Account, 1)
		if result != ter.TesSUCCESS {
			return result
		}

		// Create the trust line through the shared canonical creator. The sender
		// is rippled's "account being set" (it owns the limit), so LimitIssuer ==
		// Src; tx.TrustCreate derives low/high ordering, reserve/flag placement,
		// the peer-DefaultRipple noRipple rule, both owner-dir inserts, and the
		// LowNode/HighNode deletion hints. OwnerCount stays a caller concern and
		// PreviousTxnID/PreviousTxnLgrSeq are stamped by the apply threading pass.
		accountStr, err := state.EncodeAccountID(accountID)
		if err != nil {
			return ter.TefINTERNAL
		}
		result = tx.TrustCreate(ctx.View, tx.TrustCreateParams{
			SrcHigh:     bHigh,
			Src:         accountID,
			Dst:         issuerAccountID,
			LineKey:     trustLineKey,
			LimitIssuer: accountID,
			Auth:        bSetAuth,
			NoRipple:    bSetNoRipple && !bClearNoRipple,
			Freeze:      bSetFreeze && !bClearFreeze,
			DeepFreeze:  bSetDeepFreeze,
			Balance:     tx.NewIssuedAmount(0, -100, limitAmount.Currency, state.AccountOneAddress),
			Limit:       tx.NewIssuedAmount(limitAmount.IOU().Mantissa(), limitAmount.IOU().Exponent(), limitAmount.Currency, accountStr),
			QualityIn:   uQualityIn,
			QualityOut:  uQualityOut,
			Sponsor:     sponsorAddress,
		})
		if result != ter.TesSUCCESS {
			return result
		}
	} else {
		// Modify existing trust line
		trustLineData, err := ctx.View.Read(trustLineKey)
		if err != nil {
			return ter.TefINTERNAL
		}

		rs, err := state.ParseRippleState(trustLineData)
		if err != nil {
			return ter.TefINTERNAL
		}

		// Per rippled: saLimitAllow = saLimitAmount; saLimitAllow.setIssuer(account_);
		// The limit's issuer must be set to the sender's account, not the counterparty.
		// In a RippleState, LowLimit.Issuer = lowAccount, HighLimit.Issuer = highAccount.
		saLimitAllow := tx.NewIssuedAmount(limitAmount.IOU().Mantissa(), limitAmount.IOU().Exponent(), limitAmount.Currency, ctx.Account.Account)
		if !bHigh {
			rs.LowLimit = saLimitAllow
		} else {
			rs.HighLimit = saLimitAllow
		}

		// Handle Auth flag (can only be set, not cleared per rippled)
		if bSetAuth {
			if bHigh {
				rs.Flags |= state.LsfHighAuth
			} else {
				rs.Flags |= state.LsfLowAuth
			}
		}

		// Handle NoRipple flag
		if bSetNoRipple && !bClearNoRipple {
			var balanceFromPerspective bool
			if bHigh {
				balanceFromPerspective = rs.Balance.Signum() <= 0
			} else {
				balanceFromPerspective = rs.Balance.Signum() >= 0
			}
			if balanceFromPerspective {
				if bHigh {
					rs.Flags |= state.LsfHighNoRipple
				} else {
					rs.Flags |= state.LsfLowNoRipple
				}
			} else {
				// Cannot set noRipple on a negative balance.
				return ter.TecNO_PERMISSION
			}
		} else if bClearNoRipple && !bSetNoRipple {
			if bHigh {
				rs.Flags &^= state.LsfHighNoRipple
			} else {
				rs.Flags &^= state.LsfLowNoRipple
			}
		}

		// Handle Freeze flag
		if bSetFreeze && !bClearFreeze && !bNoFreeze {
			if bHigh {
				rs.Flags |= state.LsfHighFreeze
			} else {
				rs.Flags |= state.LsfLowFreeze
			}
		} else if bClearFreeze && !bSetFreeze {
			if bHigh {
				rs.Flags &^= state.LsfHighFreeze
			} else {
				rs.Flags &^= state.LsfLowFreeze
			}
		}

		// Handle DeepFreeze flag
		if bSetDeepFreeze && !bClearDeepFreeze && !bNoFreeze {
			if bHigh {
				rs.Flags |= state.LsfHighDeepFreeze
			} else {
				rs.Flags |= state.LsfLowDeepFreeze
			}
		} else if bClearDeepFreeze && !bSetDeepFreeze {
			if bHigh {
				rs.Flags &^= state.LsfHighDeepFreeze
			} else {
				rs.Flags &^= state.LsfLowDeepFreeze
			}
		}

		// Handle QualityIn
		if bQualityIn {
			if bHigh {
				rs.HighQualityIn = uQualityIn
				rs.HasHighQualityIn = uQualityIn != 0
			} else {
				rs.LowQualityIn = uQualityIn
				rs.HasLowQualityIn = uQualityIn != 0
			}
		}

		// Handle QualityOut
		if bQualityOut {
			if bHigh {
				rs.HighQualityOut = uQualityOut
				rs.HasHighQualityOut = uQualityOut != 0
			} else {
				rs.LowQualityOut = uQualityOut
				rs.HasLowQualityOut = uQualityOut != 0
			}
		}

		lowQualityIn := rs.LowQualityIn
		if lowQualityIn == protocol.QualityOne {
			lowQualityIn = 0
		}
		lowQualityOut := rs.LowQualityOut
		if lowQualityOut == protocol.QualityOne {
			lowQualityOut = 0
		}
		highQualityIn := rs.HighQualityIn
		if highQualityIn == protocol.QualityOne {
			highQualityIn = 0
		}
		highQualityOut := rs.HighQualityOut
		if highQualityOut == protocol.QualityOne {
			highQualityOut = 0
		}

		// Check if trust line should be deleted
		var bLowDefRipple, bHighDefRipple bool
		if bHigh {
			bLowDefRipple = (issuerAccount.Flags & state.LsfDefaultRipple) != 0
			bHighDefRipple = (ctx.Account.Flags & state.LsfDefaultRipple) != 0
		} else {
			bLowDefRipple = (ctx.Account.Flags & state.LsfDefaultRipple) != 0
			bHighDefRipple = (issuerAccount.Flags & state.LsfDefaultRipple) != 0
		}

		bLowReserveSet := lowQualityIn != 0 || lowQualityOut != 0 ||
			((rs.Flags&state.LsfLowNoRipple) == 0) != bLowDefRipple ||
			(rs.Flags&state.LsfLowFreeze) != 0 || !rs.LowLimit.IsZero() ||
			rs.Balance.Signum() > 0

		bHighReserveSet := highQualityIn != 0 || highQualityOut != 0 ||
			((rs.Flags&state.LsfHighNoRipple) == 0) != bHighDefRipple ||
			(rs.Flags&state.LsfHighFreeze) != 0 || !rs.HighLimit.IsZero() ||
			rs.Balance.Signum() < 0

		// Record previous reserve state before modifying
		// Reference: rippled SetTrust.cpp lines 636-668
		bLowReserved := (rs.Flags & state.LsfLowReserve) != 0
		bHighReserved := (rs.Flags & state.LsfHighReserve) != 0

		bDefault := !bLowReserveSet && !bHighReserveSet
		badCurrency := keylet.CurrencyBytes(limitAmount.Currency) == keylet.BadCurrency()

		if bLowReserveSet && !bLowReserved {
			if !bHigh && requiresReserve {
				if result := ctx.CheckReserveFor(ctx.AccountID, ctx.Account, mPriorBalance, 1, 0, ter.TecINSUF_RESERVE_LINE); result != ter.TesSUCCESS {
					return result
				}
			}
			rs.Flags |= state.LsfLowReserve
			if !bHigh {
				sponsorAddress, result := tx.IncreaseOwnerCount(ctx, ctx.AccountID, ctx.Account, 1)
				if result != ter.TesSUCCESS {
					return result
				}
				rs.LowSponsor = sponsorAddress
			} else {
				issuerAccount.OwnerCount = tx.ConfineOwnerCount(issuerAccount.OwnerCount, 1)
			}
		} else if !bLowReserveSet && bLowReserved {
			rs.Flags &^= state.LsfLowReserve
			if !bHigh {
				if err := tx.DecreaseOwnerCount(ctx.View, ctx.Account, rs.LowSponsor, 1); err != nil {
					return ctx.Internal("TrustSet.LowOwnerCount", err)
				}
			} else {
				if err := tx.DecreaseOwnerCount(ctx.View, issuerAccount, rs.LowSponsor, 1); err != nil {
					return ctx.Internal("TrustSet.LowOwnerCount", err)
				}
				ctx.SyncSenderSponsorCounts(rs.LowSponsor)
			}
			rs.LowSponsor = ""
		}

		if bHighReserveSet && !bHighReserved {
			if bHigh && requiresReserve {
				if result := ctx.CheckReserveFor(ctx.AccountID, ctx.Account, mPriorBalance, 1, 0, ter.TecINSUF_RESERVE_LINE); result != ter.TesSUCCESS {
					return result
				}
			}
			rs.Flags |= state.LsfHighReserve
			if bHigh {
				sponsorAddress, result := tx.IncreaseOwnerCount(ctx, ctx.AccountID, ctx.Account, 1)
				if result != ter.TesSUCCESS {
					return result
				}
				rs.HighSponsor = sponsorAddress
			} else {
				issuerAccount.OwnerCount = tx.ConfineOwnerCount(issuerAccount.OwnerCount, 1)
			}
		} else if !bHighReserveSet && bHighReserved {
			rs.Flags &^= state.LsfHighReserve
			if bHigh {
				if err := tx.DecreaseOwnerCount(ctx.View, ctx.Account, rs.HighSponsor, 1); err != nil {
					return ctx.Internal("TrustSet.HighOwnerCount", err)
				}
			} else {
				if err := tx.DecreaseOwnerCount(ctx.View, issuerAccount, rs.HighSponsor, 1); err != nil {
					return ctx.Internal("TrustSet.HighOwnerCount", err)
				}
				ctx.SyncSenderSponsorCounts(rs.HighSponsor)
			}
			rs.HighSponsor = ""
		}

		issuerChanged := (bLowReserveSet && !bLowReserved && bHigh) ||
			(!bLowReserveSet && bLowReserved && bHigh) ||
			(bHighReserveSet && !bHighReserved && !bHigh) ||
			(!bHighReserveSet && bHighReserved && !bHigh)

		if bDefault || badCurrency {
			// Remove from both owner directories before erasing
			// Reference: rippled trustDelete() in View.cpp
			var lowAccountID, highAccountID [20]byte
			if !bHigh {
				lowAccountID = accountID
				highAccountID = issuerAccountID
			} else {
				lowAccountID = issuerAccountID
				highAccountID = accountID
			}
			lowDirKey := keylet.OwnerDir(lowAccountID)
			if res, err := state.DirRemove(ctx.View, lowDirKey, rs.LowNode, trustLineKey.Key, false); err != nil || !res.Success {
				return ter.TefBAD_LEDGER
			}
			highDirKey := keylet.OwnerDir(highAccountID)
			if res, err := state.DirRemove(ctx.View, highDirKey, rs.HighNode, trustLineKey.Key, false); err != nil || !res.Success {
				return ter.TefBAD_LEDGER
			}

			// Persist the trust line's field changes (limit/flags/quality) before
			// erasing it, so the DeletedNode metadata carries them (FinalFields and
			// PreviousFields). Matches rippled SetTrust, which sets the fields on the
			// SLE before trustDelete().
			modifiedData, serErr := state.SerializeRippleState(rs)
			if serErr != nil {
				return ter.TefINTERNAL
			}
			if err := ctx.View.Update(trustLineKey, modifiedData); err != nil {
				return ter.TefINTERNAL
			}

			if err := ctx.View.Erase(trustLineKey); err != nil {
				return ter.TefINTERNAL
			}

			if issuerChanged {
				if latest, readErr := tx.ReadAccountRoot(ctx.View, issuerAccountID); readErr != nil || latest == nil {
					return ter.TefINTERNAL
				} else {
					issuerAccount.SponsoringOwnerCount = latest.SponsoringOwnerCount
				}
				issuerUpdatedData, serErr := state.SerializeAccountRoot(issuerAccount)
				if serErr != nil {
					return ter.TefINTERNAL
				}
				if err := ctx.View.Update(issuerKey, issuerUpdatedData); err != nil {
					return ter.TefINTERNAL
				}
			}
		} else {
			// Write issuer account back if its OwnerCount changed
			if issuerChanged {
				if latest, readErr := tx.ReadAccountRoot(ctx.View, issuerAccountID); readErr != nil || latest == nil {
					return ter.TefINTERNAL
				} else {
					issuerAccount.SponsoringOwnerCount = latest.SponsoringOwnerCount
				}
				issuerUpdatedData, serErr := state.SerializeAccountRoot(issuerAccount)
				if serErr != nil {
					return ter.TefINTERNAL
				}
				if err := ctx.View.Update(issuerKey, issuerUpdatedData); err != nil {
					return ter.TefINTERNAL
				}
			}

			updatedData, err := state.SerializeRippleState(rs)
			if err != nil {
				return ter.TefINTERNAL
			}

			if err := ctx.View.Update(trustLineKey, updatedData); err != nil {
				return ter.TefINTERNAL
			}
		}
	}

	return ter.TesSUCCESS
}
