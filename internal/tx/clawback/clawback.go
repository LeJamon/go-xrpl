package clawback

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

// Clawback errors
var (
	ErrClawbackAmountNotPos    = ter.Errorf(ter.TemBAD_AMOUNT, "Amount must be positive")
	ErrClawbackHolderWithToken = ter.Errorf(ter.TemMALFORMED, "Holder field cannot be present for token clawback")
	ErrClawbackHolderRequired  = ter.Errorf(ter.TemMALFORMED, "Holder is required for MPToken clawback")
	ErrClawbackHolderIsSelf    = ter.Errorf(ter.TemMALFORMED, "Holder cannot be the same as issuer")
)

// Clawback claws back tokens from a trust line or MPToken.
// Reference: rippled Clawback.cpp
type Clawback struct {
	tx.BaseTx

	// Amount is the amount to claw back (required)
	// For IOU clawback, the issuer field specifies the holder
	Amount state.Amount `json:"Amount" xrpl:"Amount,amount"`

	// Holder is the MPToken holder (optional, for MPToken clawback only)
	Holder string `json:"Holder,omitempty" xrpl:"Holder,omitempty"`
}

// NewClawback creates a new Clawback transaction for IOU tokens
func NewClawback(account string, amount state.Amount) *Clawback {
	return &Clawback{
		BaseTx: *tx.NewBaseTx(tx.TypeClawback, account),
		Amount: amount,
	}
}

// NewMPTokenClawback creates a new Clawback transaction for MPTokens
func NewMPTokenClawback(account, holder string, amount state.Amount) *Clawback {
	return &Clawback{
		BaseTx: *tx.NewBaseTx(tx.TypeClawback, account),
		Amount: amount,
		Holder: holder,
	}
}

func (c *Clawback) TxType() tx.Type {
	return tx.TypeClawback
}

// GetFlagsMask adopts the engine FlagsMasker seam. Clawback defines no
// type-specific flags, so it uses the base universal mask, checked at preflight0.
func (c *Clawback) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

// Validate holds Clawback's rules-independent preflight: the base fields only.
// The flags mask is enforced by the engine at preflight0 (GetFlagsMask). The
// amount/holder body is amendment-dependent (the MPT arm gates on
// featureMPTokensV1) and lives in PreflightRules so its per-arm order matches
// rippled.
// Reference: rippled Clawback.cpp getFlagsMask + preflight().
func (c *Clawback) Validate() error {
	return c.BaseTx.Validate()
}

// PreflightRules is Clawback's preflight body, which rippled dispatches by the
// Amount's asset type (std::visit). A native-XRP Amount dispatches to the Issue
// arm, so — matching rippled — the holder-shape check is evaluated before the
// amount's XRP/zero/negative rejection. The MPT arm leads with the
// featureMPTokensV1 temDISABLED gate (rippled makes it the first line of
// preflightHelper<MPTIssue>, i.e. a per-type preflight check, not a macro gate),
// then the holder-shape temMALFORMED checks, then the amount temBAD_AMOUNT check.
// Reference: rippled Clawback.cpp preflightHelper<Issue>/<MPTIssue>.
func (c *Clawback) PreflightRules(rules *amendment.Rules) error {
	hasHolder := c.FieldPresent("Holder", c.Holder != "")
	if c.Amount.IsMPT() {
		if !rules.Enabled(amendment.FeatureMPTokensV1) {
			return ter.Errorf(ter.TemDISABLED, "MPToken clawback requires MPTokensV1")
		}
		if !hasHolder {
			return ErrClawbackHolderRequired
		}
		if c.Account == c.Holder {
			return ErrClawbackHolderIsSelf
		}
		if c.Amount.Signum() <= 0 {
			return ErrClawbackAmountNotPos
		}
		return nil
	}
	// Issue arm — IOU, and native XRP, which std::visit routes here too.
	if hasHolder {
		return ErrClawbackHolderWithToken
	}
	// rippled: issuer == holder || isXRP(amount) || amount <= 0 -> temBAD_AMOUNT.
	// The holder is the Amount's issuer field; the issuer is the tx Account.
	if c.Amount.Issuer == c.Account || c.Amount.IsNative() || c.Amount.Signum() <= 0 {
		return ErrClawbackAmountNotPos
	}
	return nil
}

func (c *Clawback) holderID() ([20]byte, ter.Result) {
	if c.Amount.IsMPT() {
		id, err := tx.DecodeAccountIDField(c.Holder, c.FieldPresent("Holder", c.Holder != ""))
		if err != nil {
			return id, ter.TecNO_DST
		}
		return id, ter.TesSUCCESS
	}
	id, err := state.DecodeAccountID(c.Amount.Issuer)
	if err != nil {
		return id, ter.TecNO_TARGET
	}
	return id, ter.TesSUCCESS
}

func (c *Clawback) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	issuerID, err := state.DecodeAccountID(c.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	holderID, result := c.holderID()
	if result != ter.TesSUCCESS {
		return result
	}

	// A missing account is retryable even when the issuer lacks permission.
	issuer, err := tx.ReadAccountRoot(view, issuerID)
	if err != nil {
		return ter.TefINTERNAL
	}
	holder, err := tx.ReadAccountRoot(view, holderID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if issuer == nil || holder == nil {
		return ter.TerNO_ACCOUNT
	}
	if config.RequireRules().Enabled(amendment.FeatureSingleAssetVault) && holder.IsPseudoAccount() {
		return ter.TecPSEUDO_ACCOUNT
	}
	if holder.HasAMMID() {
		return ter.TecAMM_ACCOUNT
	}

	if c.Amount.IsMPT() {
		return c.preclaimMPT(view, issuerID, holderID)
	}
	if issuer.Flags&state.LsfAllowTrustLineClawback == 0 || issuer.Flags&state.LsfNoFreeze != 0 {
		return ter.TecNO_PERMISSION
	}
	_, _, result = c.iouHolding(view, issuerID, holderID)
	return result
}

func (c *Clawback) preclaimMPT(view tx.ReadOnlyLedgerView, issuerID, holderID [20]byte) ter.Result {
	id, err := mptutil.DecodeID(c.Amount.MPTIssuanceID())
	if err != nil {
		return ter.TecOBJECT_NOT_FOUND
	}
	issuance, _, result := mptutil.ReadIssuance(view, id)
	if result != ter.TesSUCCESS {
		return result
	}
	if issuance.Flags&entry.LsfMPTCanClawback == 0 || issuance.Issuer != issuerID {
		return ter.TecNO_PERMISSION
	}
	balance, result := mptutil.Funds(view, id, holderID, false)
	if result == ter.TecNO_AUTH {
		return ter.TecOBJECT_NOT_FOUND
	}
	if result != ter.TesSUCCESS {
		return result
	}
	if balance <= 0 {
		return ter.TecINSUFFICIENT_FUNDS
	}
	return ter.TesSUCCESS
}

func (c *Clawback) iouHolding(view tx.ReadOnlyLedgerView, issuerID, holderID [20]byte) (state.Amount, string, ter.Result) {
	line, err := tx.ReadRippleState(view, holderID, issuerID, c.Amount.Currency)
	if err != nil {
		return state.Amount{}, "", ter.TefINTERNAL
	}
	if line == nil {
		return state.Amount{}, "", ter.TecNO_LINE
	}

	// The ledger stores the balance from the low account's perspective.
	balance, sponsor := line.Balance, line.LowSponsor
	if state.CompareAccountIDs(holderID, issuerID) > 0 {
		balance, sponsor = balance.Negate(), line.HighSponsor
	}
	if balance.Signum() < 0 {
		return state.Amount{}, "", ter.TecNO_PERMISSION
	}
	if balance.IsZero() {
		return state.Amount{}, "", ter.TecINSUFFICIENT_FUNDS
	}
	return balance, sponsor, ter.TesSUCCESS
}

func (c *Clawback) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("clawback apply",
		"account", c.Account,
		"amount", c.Amount,
		"holder", c.Holder,
	)

	holderID, result := c.holderID()
	if result != ter.TesSUCCESS {
		return result
	}
	if c.Amount.IsMPT() {
		return c.applyMPT(ctx, holderID)
	}
	return c.applyIOU(ctx, holderID)
}

func (c *Clawback) applyMPT(ctx *tx.ApplyContext, holderID [20]byte) ter.Result {
	id, err := mptutil.DecodeID(c.Amount.MPTIssuanceID())
	if err != nil {
		return ter.TecOBJECT_NOT_FOUND
	}
	issuance, issuanceKey, result := mptutil.ReadIssuance(ctx.View, id)
	if result != ter.TesSUCCESS {
		return result
	}
	token, tokenKey, result := mptutil.ReadHolding(ctx.View, id, holderID)
	if result != ter.TesSUCCESS {
		return result
	}

	requested, ok := c.Amount.MPTUint64()
	if !ok || requested == 0 {
		return ter.TecINSUFFICIENT_FUNDS
	}

	// Compute actual clawback amount = min(balance, requested)
	actual := min(requested, token.MPTAmount)
	if issuance.OutstandingAmount < actual {
		return ter.TecINTERNAL
	}

	token.MPTAmount -= actual
	issuance.OutstandingAmount -= actual

	updatedToken, err := state.SerializeMPToken(token)
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Update(tokenKey, updatedToken); err != nil {
		return ter.TefINTERNAL
	}

	updatedIssuance, err := state.SerializeMPTokenIssuance(issuance)
	if err != nil {
		return ter.TefINTERNAL
	}
	if err := ctx.View.Update(issuanceKey, updatedIssuance); err != nil {
		return ter.TefINTERNAL
	}

	return ter.TesSUCCESS
}

func (c *Clawback) applyIOU(ctx *tx.ApplyContext, holderID [20]byte) ter.Result {
	balance, sponsor, result := c.iouHolding(ctx.View, ctx.AccountID, holderID)
	if result != ter.TesSUCCESS {
		return result
	}
	actual := c.Amount
	actual.Issuer = ctx.Account.Account
	if balance.Compare(actual) < 0 {
		actual = balance
	}
	if result := tx.RippleCreditWithNumberContext(
		ctx.View, holderID, ctx.AccountID, actual, ctx.NumberContext(),
	); result != ter.TesSUCCESS {
		return result
	}
	ctx.SyncSenderSponsorCounts(sponsor)
	return ter.TesSUCCESS
}

// ClawbackAmount returns the Amount field for use by the ValidClawback invariant checker.
// Implements tx.clawbackAmountProvider.
func (c *Clawback) ClawbackAmount() tx.Amount {
	return c.Amount
}

func (c *Clawback) ClawbackHolder() string {
	return c.Holder
}

func (c *Clawback) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(c)
}

// RequiredAmendments leaves Clawback unconditional. MPTokensV1 remains a
// preflight-arm gate for MPT clawbacks.
func (c *Clawback) RequiredAmendments() [][32]byte {
	return nil
}
