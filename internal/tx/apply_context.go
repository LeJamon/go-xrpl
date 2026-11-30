package tx

import (
	"context"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	xrpllog "github.com/LeJamon/go-xrpl/log"
)

// ApplyContext provides all the state and helpers needed to apply a transaction.
// It is passed to Appliable.Apply() instead of individual parameters.
type ApplyContext struct {
	// View provides read/write access to ledger state (the ApplyStateTable)
	View LedgerView

	// PreclaimView observes the ledger before fee, sequence, and ticket changes.
	PreclaimView ReadOnlyLedgerView

	// Account is the source account (mutable, will be written back by the engine)
	Account *state.AccountRoot

	// AccountID is the decoded source account ID
	AccountID [20]byte

	// Common is the common field set of the transaction being applied.
	Common *Common

	// SourceFeeCharged is the fee (in drops) actually deducted from Account for
	// this transaction: the transaction fee for a normal tx, or 0 when a
	// delegate/sponsor pays and leaves the source untouched. Added to
	// Account.Balance it yields the prior balance used by reserve checks —
	// rippled's mPriorBalance.
	SourceFeeCharged uint64

	// BaseFee is the transaction's computed base fee in drops, before load
	// scaling: zero for a waived SetRegularKey or when the reference fee is zero.
	BaseFee uint64

	// Config holds engine configuration (reserves, ledger sequence, etc.)
	Config EngineConfig

	// TxHash is the hash of the current transaction
	TxHash [32]byte

	// TransactionIndex is the outer transaction's index in the building ledger.
	// Batch inner transactions start at the following index.
	TransactionIndex uint32

	// Metadata allows transactions to set DeliveredAmount (used by Payment)
	Metadata *Metadata

	// InnerInvariants runs the per-inner-transaction invariant pass that Batch
	// needs for each isolated inner delta. It is a narrow interface — satisfied
	// by the engine — so the contract layer never holds the concrete orchestrator.
	InnerInvariants InnerInvariantChecker

	InnerTransactionEngine InnerTransactionEngine

	// SignedWithMaster is true when the transaction was signed with the account's master key.
	// Reference: rippled SetAccount.cpp sigWithMaster — derived from SigningPubKey.
	SignedWithMaster bool

	// Log is the logger scoped to the Tx partition for this transaction.
	// Transaction handlers (Apply methods) use this for Trace/Debug logging.
	// Always non-nil — falls back to xrpllog.Discard() when not set by the engine.
	Log xrpllog.Logger

	// Ctx is the request-scoped context for this transaction. Long-running
	// operations should respect its Done channel. Set by the engine at every
	// construction site; callers that build an ApplyContext directly must
	// pass a non-nil context.
	Ctx context.Context

	// Cause is set by nested transaction application when a typed execution
	// failure must be returned through a batch-level TER result.
	Cause error
}

// InnerInvariantChecker runs the invariant pass for a single Batch inner
// transaction against its own isolated delta. Batch reaches the engine through
// this narrow interface so the contract layer (ApplyContext) does not depend on
// the engine package. innerTable is the inner tx's isolated state delta — an
// *ApplyStateTable in practice, accepted here as a LedgerView so the interface
// stays free of the apply-state package.
type InnerInvariantChecker interface {
	CheckInnerInvariants(innerTx Transaction, result ter.Result, innerTable LedgerView) ter.Result
}

type InnerTransactionEngine interface {
	ApplyInnerTransaction(
		ctx context.Context,
		view LedgerView,
		innerTx Transaction,
		parentBatchID [32]byte,
		transactionIndex uint32,
	) ApplyResult
}

// AccountReserve calculates the total reserve required for an account with the given owner count.
// Reserve = ReserveBase + (ownerCount * ReserveIncrement)
func (ctx *ApplyContext) AccountReserve(ownerCount uint32) uint64 {
	return ctx.AccountReserveFor(ctx.Account, ownerCount)
}

// AccountReserveAmount returns the signed reserve required for the source
// account at ownerCount. Reserve fields in modern fee schedules are signed.
func (ctx *ApplyContext) AccountReserveAmount(ownerCount uint32) (drops.XRPAmount, bool) {
	return ctx.AccountReserveAmountFor(ctx.Account, ownerCount)
}

// AccountReserveFor returns the reserve carried by account at the supplied raw
// OwnerCount. Under Sponsor, sponsored objects are removed and sponsored
// obligations are added to the reserve-bearing count.
func (ctx *ApplyContext) AccountReserveFor(account *state.AccountRoot, ownerCount uint32) uint64 {
	return reserveFloor(ctx.AccountReserveAmountFor(account, ownerCount))
}

// AccountReserveAmountFor returns the signed reserve carried by account at the
// supplied raw owner count.
func (ctx *ApplyContext) AccountReserveAmountFor(account *state.AccountRoot, ownerCount uint32) (drops.XRPAmount, bool) {
	return AccountReserveAmountForView(ctx.View, ctx.Config, account, ownerCount)
}

// ReserveForNewObject calculates the reserve required for creating a new ledger object.
// The first 2 objects don't require extra reserve.
func (ctx *ApplyContext) ReserveForNewObject(currentOwnerCount uint32) uint64 {
	return ctx.Config.ReserveForNewObject(currentOwnerCount)
}

// CanCreateNewObject checks if an account has enough balance to create a new ledger object.
func (ctx *ApplyContext) CanCreateNewObject(priorBalance uint64, currentOwnerCount uint32) bool {
	return ctx.Config.CanCreateNewObject(priorBalance, currentOwnerCount)
}

// CheckReserveIncrease validates that an account can afford the reserve increase
// for creating a new ledger object. Returns TecINSUFFICIENT_RESERVE if not enough funds.
func (ctx *ApplyContext) CheckReserveIncrease(priorBalance uint64, currentOwnerCount uint32) ter.Result {
	return ctx.Config.CheckReserveIncrease(priorBalance, currentOwnerCount)
}

// Rules returns the amendment rules for this apply. It routes through
// EngineConfig.GetRules so there is a single Rules fallback policy (no silent
// fallback — a nil Rules panics; see EngineConfig.GetRules).
func (ctx *ApplyContext) Rules() *amendment.Rules {
	return ctx.Config.RequireRules()
}

// NumberContext returns the immutable Number context for this apply.
func (ctx *ApplyContext) NumberContext() state.NumberContext {
	return ctx.Config.NumberContext()
}

// LookupAccount loads and parses an AccountRoot by account address string.
// Returns the parsed AccountRoot, decoded account ID, and TesSUCCESS on success.
// On failure returns nil, zero ID, and the appropriate TER code:
//   - TemINVALID if the address cannot be decoded
//   - TecNO_DST if the account does not exist
//   - TefINTERNAL if the account data cannot be read or parsed
func (ctx *ApplyContext) LookupAccount(account string) (*state.AccountRoot, [20]byte, ter.Result) {
	var zeroID [20]byte
	accountID, err := state.DecodeAccountID(account)
	if err != nil {
		return nil, zeroID, ter.TemINVALID
	}

	accountRoot, err := ReadAccountRoot(ctx.View, accountID)
	if err != nil {
		// A real storage or parse failure is an internal fault.
		return nil, zeroID, ter.TefINTERNAL
	}
	if accountRoot == nil {
		return nil, zeroID, ter.TecNO_DST
	}

	return accountRoot, accountID, ter.TesSUCCESS
}

// LookupDestination loads and parses a destination account.
// In addition to LookupAccount checks, it also rejects pseudo-accounts
// (AMM / Vault), matching rippled's isPseudoAccount test (View.cpp:1138).
func (ctx *ApplyContext) LookupDestination(account string) (*state.AccountRoot, [20]byte, ter.Result) {
	dest, destID, result := ctx.LookupAccount(account)
	if result != ter.TesSUCCESS {
		return nil, destID, result
	}

	if dest.IsPseudoAccount() {
		return nil, destID, ter.TecNO_PERMISSION
	}

	return dest, destID, ter.TesSUCCESS
}

// PriorBalance returns the source account's balance before its own fee was
// deducted — rippled's mPriorBalance. When a delegate or sponsor pays,
// SourceFeeCharged is 0 and the prior balance is the untouched source balance.
func (ctx *ApplyContext) PriorBalance() uint64 {
	return ctx.Account.Balance + ctx.SourceFeeCharged
}

// SourcePaysFee reports whether the source account is the fee payer. Fee-payer
// identity is determined from the transaction's delegate and sponsor fields,
// rather than from the amount charged: a source-paid transaction may have a
// zero fee.
func (ctx *ApplyContext) SourcePaysFee() bool {
	if ctx == nil {
		return false
	}
	if ctx.Common == nil {
		return true
	}
	if ctx.Common.Sponsor != "" && ctx.Common.SponsorFlags != nil && *ctx.Common.SponsorFlags&SpfSponsorFee != 0 {
		return ctx.Common.Sponsor == ctx.Common.Account
	}
	return ctx.Common.Delegate == "" || ctx.Common.Delegate == ctx.Common.Account
}

// PreclaimLedger returns the ledger as preclaim sees it, before fee, sequence,
// and ticket changes. Direct callers without PreclaimView get View.
func (ctx *ApplyContext) PreclaimLedger() ReadOnlyLedgerView {
	if ctx.PreclaimView == nil {
		return ctx.View
	}
	return ctx.PreclaimView
}

// PreclaimAccount returns the source account before transaction application.
// Direct callers without PreclaimView must supply the original ownership state
// in Account; only the source fee is restored in that case.
func (ctx *ApplyContext) PreclaimAccount() (*state.AccountRoot, ter.Result) {
	if ctx.PreclaimView == nil {
		if ctx.Account == nil {
			return nil, ter.TefINTERNAL
		}
		account := *ctx.Account
		account.Balance = ctx.PriorBalance()
		return &account, ter.TesSUCCESS
	}
	account, err := ReadAccountRoot(ctx.PreclaimView, ctx.AccountID)
	if err != nil || account == nil {
		return nil, ter.TefINTERNAL
	}
	return account, ter.TesSUCCESS
}

// CheckReserveWithFee validates that the source can afford the reserve for the
// given owner count using its prior balance (before its fee was deducted),
// allowing it to dip into the reserve to pay the fee. Returns
// TecINSUFFICIENT_RESERVE if the prior balance is below the reserve.
func (ctx *ApplyContext) CheckReserveWithFee(ownerCountAfter uint32) ter.Result {
	reserve, ok := ctx.AccountReserveAmount(ownerCountAfter)
	if !ok || !BalanceAtLeast(ctx.PriorBalance(), reserve) {
		return ter.TecINSUFFICIENT_RESERVE
	}
	return ter.TesSUCCESS
}

// Internal logs the root cause of a can't-happen internal failure against the
// transaction's logger and returns tefINTERNAL. tefINTERNAL is the "impossible
// state" code; a bare `return ter.TefINTERNAL` discards the underlying error, so
// a production or replay investigation gets the code with no clue which call site
// produced it. op names the operation (e.g. "SerializeAccountRoot"). Use this at
// sites that would otherwise drop a real error on the floor.
func (ctx *ApplyContext) Internal(op string, err error) ter.Result {
	if ctx.Log != nil {
		ctx.Log.Error("tefINTERNAL", "op", op, "err", err)
	}
	return ter.TefINTERNAL
}

// UpdateAccountRoot serializes an AccountRoot and writes it back to the ledger view.
// Encapsulates the serialize + view.Update pattern repeated across Apply() methods.
// Returns TefINTERNAL on serialization or update failure, TesSUCCESS otherwise.
func (ctx *ApplyContext) UpdateAccountRoot(accountID [20]byte, account *state.AccountRoot) ter.Result {
	data, err := state.SerializeAccountRoot(account)
	if err != nil {
		return ter.TefINTERNAL
	}
	accountKey := keylet.Account(accountID)
	if err := ctx.View.Update(accountKey, data); err != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

// SyncSenderOwnerCount refreshes ctx.Account.OwnerCount from the view. Use it
// after a helper has adjusted the sender's owner count through the view so the
// engine's end-of-apply writeback of ctx.Account does not clobber it.
func (ctx *ApplyContext) SyncSenderOwnerCount() {
	data, err := ctx.View.Read(keylet.Account(ctx.AccountID))
	if err != nil || data == nil {
		return
	}
	account, err := state.ParseAccountRoot(data)
	if err != nil {
		return
	}
	ctx.Account.OwnerCount = account.OwnerCount
	ctx.Account.SponsoredOwnerCount = account.SponsoredOwnerCount
	ctx.Account.SponsoringOwnerCount = account.SponsoringOwnerCount
	ctx.Account.SponsoringAccountCount = account.SponsoringAccountCount
}

// SyncSenderSponsorCounts refreshes the source's counters when it was the
// persisted sponsor of an object owned by another account.
func (ctx *ApplyContext) SyncSenderSponsorCounts(sponsorAddress string) {
	if sponsorAddress == "" {
		return
	}
	sponsorID, err := state.DecodeAccountID(sponsorAddress)
	if err == nil && sponsorID == ctx.AccountID {
		ctx.SyncSenderSponsoringOwnerCount()
	}
}

// SyncSenderSponsoringOwnerCount merges a view-based change made while the
// transaction source acted as another object's persisted reserve sponsor.
func (ctx *ApplyContext) SyncSenderSponsoringOwnerCount() {
	data, err := ctx.View.Read(keylet.Account(ctx.AccountID))
	if err != nil || data == nil {
		return
	}
	account, err := state.ParseAccountRoot(data)
	if err == nil {
		ctx.Account.SponsoringOwnerCount = account.SponsoringOwnerCount
	}
}
