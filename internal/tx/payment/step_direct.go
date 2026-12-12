package payment

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// DirectStepI handles IOU transfers between two accounts via trust lines.
// This step does not use the order book - it directly transfers IOUs along
// existing trust lines between accounts.
//
// The step considers:
// - Trust line balance and limits
// - QualityIn/QualityOut settings on trust lines
// - Transfer fees when the source is issuing and previous step redeems
//
// In offer crossing mode (offerCrossing=true), this step behaves differently:
// - quality() always returns QUALITY_ONE (ignores trust line quality fields)
// - When isLast, maxFlow returns the full desired amount (ignores trust line limits)
// - rippleCredit creates trust lines automatically when they don't exist
// Reference: rippled DirectIOfferCrossingStep vs DirectIPaymentStep
//
// Based on rippled's DirectStepI implementation.
type DirectStepI struct {
	parentCloseTime uint32
	// src is the source account sending IOUs
	src [20]byte

	// dst is the destination account receiving IOUs
	dst [20]byte

	// currency is the currency code being transferred
	currency string

	// prevStep is the previous step in the strand (for transfer fee calculation)
	prevStep Step

	// isFirst indicates if this is the first step in the strand
	isFirst bool

	// isLast indicates if this is the last step in the strand
	isLast bool

	// offerCrossing indicates this step is used for offer crossing, not payment.
	// Reference: rippled DirectIOfferCrossingStep
	offerCrossing bool

	// cache holds the results from the last Rev() call
	cache *directCache
}

// directCache holds cached values from the reverse pass
type directCache struct {
	in         tx.Amount
	srcToDst   tx.Amount // Amount transferred from src to dst
	out        tx.Amount
	srcDebtDir DebtDirection
}

// NewDirectStepI creates a new DirectStepI for IOU transfers
func NewDirectStepI(src, dst [20]byte, currency string, prevStep Step, isFirst, isLast bool) *DirectStepI {
	return &DirectStepI{
		src:      src,
		dst:      dst,
		currency: currency,
		prevStep: prevStep,
		isFirst:  isFirst,
		isLast:   isLast,
		cache:    nil,
	}
}

// Rev calculates the input needed to produce the requested output
func (s *DirectStepI) Rev(
	sb *PaymentSandbox,
	afView *PaymentSandbox,
	ofrsToRm map[[32]byte]bool,
	out EitherAmount,
) (EitherAmount, EitherAmount) {
	s.cache = nil

	if out.IsNative {
		// Should never happen - DirectStepI only handles IOU
		return ZeroIOUEitherAmount(s.currency, ""), ZeroIOUEitherAmount(s.currency, "")
	}

	// Get maximum flow and debt direction
	var maxSrcToDst tx.Amount
	var srcDebtDir DebtDirection
	line := &trustLineRef{step: s, sb: sb}

	if s.offerCrossing && s.isLast {
		// Offer crossing last step: ignore trust line limits.
		// The issuer can issue any amount; trust line created by rippleCredit if needed.
		// Reference: rippled DirectIOfferCrossingStep::maxFlow() lines 384-403
		maxSrcToDst = out.IOU
		srcDebtDir = DebtDirectionIssues
	} else {
		maxSrcToDst, srcDebtDir = s.maxPaymentFlow(sb, line.get())
	}

	// Get qualities
	srcQOut, dstQIn := s.qualities(sb, line, srcDebtDir, StrandDirectionReverse)

	// Determine issuer for srcToDst
	var issuer string
	if Redeems(srcDebtDir) {
		issuer = state.EncodeAccountIDSafe(s.dst)
	} else {
		issuer = state.EncodeAccountIDSafe(s.src)
	}

	zeroAmt := tx.NewIssuedAmount(0, -100, s.currency, issuer)
	if maxSrcToDst.Compare(zeroAmt) <= 0 {
		// Dry - no liquidity
		s.cache = &directCache{
			in:         zeroAmt,
			srcToDst:   zeroAmt,
			out:        zeroAmt,
			srcDebtDir: srcDebtDir,
		}
		return ZeroIOUEitherAmount(s.currency, issuer), ZeroIOUEitherAmount(s.currency, issuer)
	}

	// Calculate srcToDst = out / dstQIn (round up)
	srcToDst := mulRatioAmount(out.IOU, QualityOne, dstQIn, true, sb.NumberContext())

	if srcToDst.Compare(maxSrcToDst) <= 0 {
		// Non-limiting case
		in := mulRatioAmount(srcToDst, srcQOut, QualityOne, true, sb.NumberContext())
		s.cache = &directCache{
			in:         in,
			srcToDst:   srcToDst,
			out:        out.IOU,
			srcDebtDir: srcDebtDir,
		}

		// Execute the credit
		s.credit(sb, srcToDst)

		return NewIOUEitherAmount(in), out
	}

	// Limiting case
	in := mulRatioAmount(maxSrcToDst, srcQOut, QualityOne, true, sb.NumberContext())
	actualOut := mulRatioAmount(maxSrcToDst, dstQIn, QualityOne, false, sb.NumberContext())

	s.cache = &directCache{
		in:         in,
		srcToDst:   maxSrcToDst,
		out:        actualOut,
		srcDebtDir: srcDebtDir,
	}

	// Execute the credit
	s.credit(sb, maxSrcToDst)

	return NewIOUEitherAmount(in), NewIOUEitherAmount(actualOut)
}

// Fwd executes the step with the given input
func (s *DirectStepI) Fwd(
	sb *PaymentSandbox,
	afView *PaymentSandbox,
	ofrsToRm map[[32]byte]bool,
	in EitherAmount,
) (EitherAmount, EitherAmount) {
	if s.cache == nil {
		return ZeroIOUEitherAmount(s.currency, ""), ZeroIOUEitherAmount(s.currency, "")
	}

	if in.IsNative {
		return ZeroIOUEitherAmount(s.currency, ""), ZeroIOUEitherAmount(s.currency, "")
	}

	// Get maximum flow and debt direction
	var maxSrcToDst tx.Amount
	var srcDebtDir DebtDirection
	line := &trustLineRef{step: s, sb: sb}

	if s.offerCrossing && s.isLast {
		// Offer crossing last step: ignore trust line limits.
		// Use cached srcToDst from reverse pass (not in.IOU).
		// Reference: rippled DirectIOfferCrossingStep::maxFlow() lines 384-403
		maxSrcToDst = s.cache.srcToDst
		srcDebtDir = DebtDirectionIssues
	} else {
		maxSrcToDst, srcDebtDir = s.maxPaymentFlow(sb, line.get())
	}

	// Get qualities
	srcQOut, dstQIn := s.qualities(sb, line, srcDebtDir, StrandDirectionForward)

	// Determine issuer
	var issuer string
	if Redeems(srcDebtDir) {
		issuer = state.EncodeAccountIDSafe(s.dst)
	} else {
		issuer = state.EncodeAccountIDSafe(s.src)
	}

	zeroAmt := tx.NewIssuedAmount(0, -100, s.currency, issuer)
	if maxSrcToDst.Compare(zeroAmt) <= 0 {
		// Dry
		s.cache = &directCache{
			in:         zeroAmt,
			srcToDst:   zeroAmt,
			out:        zeroAmt,
			srcDebtDir: srcDebtDir,
		}
		return ZeroIOUEitherAmount(s.currency, issuer), ZeroIOUEitherAmount(s.currency, issuer)
	}

	// Calculate srcToDst = in / srcQOut (round down)
	srcToDst := mulRatioAmount(in.IOU, QualityOne, srcQOut, false, sb.NumberContext())

	if srcToDst.Compare(maxSrcToDst) <= 0 {
		// Non-limiting case
		out := mulRatioAmount(srcToDst, dstQIn, QualityOne, false, sb.NumberContext())
		s.setCacheLimiting(in.IOU, srcToDst, out, srcDebtDir, sb.NumberContext())

		// Execute the credit
		s.credit(sb, s.cache.srcToDst)

		return NewIOUEitherAmount(s.cache.in), NewIOUEitherAmount(s.cache.out)
	}

	// Limiting case
	actualIn := mulRatioAmount(maxSrcToDst, srcQOut, QualityOne, true, sb.NumberContext())
	out := mulRatioAmount(maxSrcToDst, dstQIn, QualityOne, false, sb.NumberContext())
	s.setCacheLimiting(actualIn, maxSrcToDst, out, srcDebtDir, sb.NumberContext())

	// Execute the credit
	s.credit(sb, s.cache.srcToDst)

	return NewIOUEitherAmount(s.cache.in), NewIOUEitherAmount(s.cache.out)
}

func (s *DirectStepI) credit(sb *PaymentSandbox, amount tx.Amount) {
	result := tx.RippleCredit(sb, s.src, s.dst, amount)
	// Offer crossing preserves the legacy direct-step behavior of ignoring this result.
	if result != ter.TesSUCCESS && !s.offerCrossing {
		throwFlowError(result)
	}
}

// setCacheLimiting updates the cache, keeping minimum values to prevent
// the forward pass from delivering more than the reverse pass. When the
// forward input exceeds the cached reverse input by a large amount (more
// than 1e-9 absolute and either a different exponent, a zero cached
// mantissa, or a mantissa ratio above 1.01) the entire cache is replaced
// with the forward values rather than clamped to the minimums.
// Reference: rippled DirectStep.cpp:590-630 (setCacheLimiting)
func (s *DirectStepI) setCacheLimiting(
	fwdIn, fwdSrcToDst, fwdOut tx.Amount,
	srcDebtDir DebtDirection,
	numberContext state.NumberContext,
) {
	if s.cache == nil {
		s.cache = &directCache{
			in:         fwdIn,
			srcToDst:   fwdSrcToDst,
			out:        fwdOut,
			srcDebtDir: srcDebtDir,
		}
		return
	}

	if s.cache.in.Compare(fwdIn) < 0 {
		diff, _ := fwdIn.SubWithNumberContext(s.cache.in, numberContext, state.RoundToNearest)
		smallDiff := tx.NewIssuedAmount(1, -9, diff.Currency, diff.Issuer)
		if diff.Compare(smallDiff) > 0 {
			if fwdIn.Exponent() != s.cache.in.Exponent() ||
				s.cache.in.Mantissa() == 0 ||
				(float64(fwdIn.Mantissa())/float64(s.cache.in.Mantissa())) > 1.01 {
				s.cache = &directCache{
					in:         fwdIn,
					srcToDst:   fwdSrcToDst,
					out:        fwdOut,
					srcDebtDir: srcDebtDir,
				}
				return
			}
		}
	}

	s.cache.in = fwdIn
	if fwdSrcToDst.Compare(s.cache.srcToDst) < 0 {
		s.cache.srcToDst = fwdSrcToDst
	}
	if fwdOut.Compare(s.cache.out) < 0 {
		s.cache.out = fwdOut
	}
	s.cache.srcDebtDir = srcDebtDir
}

// CachedIn returns the input from the last Rev() call
func (s *DirectStepI) CachedIn() *EitherAmount {
	if s.cache == nil {
		return nil
	}
	result := NewIOUEitherAmount(s.cache.in)
	return &result
}

// CachedOut returns the output from the last Rev() call
func (s *DirectStepI) CachedOut() *EitherAmount {
	if s.cache == nil {
		return nil
	}
	result := NewIOUEitherAmount(s.cache.out)
	return &result
}

// DebtDirection returns whether this step redeems or issues
func (s *DirectStepI) DebtDirection(sb *PaymentSandbox, dir StrandDirection) DebtDirection {
	return s.debtDirection(&trustLineRef{step: s, sb: sb}, dir)
}

func (s *DirectStepI) debtDirection(line *trustLineRef, dir StrandDirection) DebtDirection {
	if dir == StrandDirectionForward && s.cache != nil {
		return s.cache.srcDebtDir
	}

	// Check src's balance toward dst
	srcOwed := s.accountHolds(line.sb, line.get())
	zeroAmt := tx.NewIssuedAmount(0, -100, s.currency, "")
	if srcOwed.Compare(zeroAmt) > 0 {
		return DebtDirectionRedeems
	}
	return DebtDirectionIssues
}

// QualityUpperBound returns the worst-case quality for this step
func (s *DirectStepI) QualityUpperBound(v *PaymentSandbox, prevStepDir DebtDirection) (*Quality, DebtDirection) {
	// Offer crossing: the quality is the identity rate (1.0), but the returned
	// debt direction must be this step's actual direction. rippled's
	// DirectStepI::qualityUpperBound returns debtDirection(v, forward) for every
	// variant — DirectIOfferCrossingStep overrides quality(), not qualityUpperBound
	// or debtDirection. Returning Issues here drops the next step's input transfer
	// rate from the composed QualityFunction used by limitOut, so a quality-limited
	// AMM cross over a transfer-fee input is sized as if the fee were free and then
	// rejected for landing just below the taker's limit.
	if s.offerCrossing {
		q := qualityOne
		return &q, s.DebtDirection(v, StrandDirectionForward)
	}

	line := &trustLineRef{step: s, sb: v}
	srcDebtDir := s.debtDirection(line, StrandDirectionForward)

	// Use the PROPAGATED prevStepDir from the quality-upper-bound walk rather
	// than re-querying the previous step's direction. When this step redeems,
	// the previous direction is irrelevant; otherwise it gates the input
	// transfer rate. Reference: rippled DirectStep.cpp lines 865-867.
	var srcQOut, dstQIn uint32
	if Redeems(srcDebtDir) {
		srcQOut, dstQIn = s.qualitiesSrcRedeems(v, line)
	} else {
		srcQOut, dstQIn = s.qualitiesSrcIssuesDir(v, line, prevStepDir)
	}

	// Quality = srcQOut / dstQIn using precise STAmount division
	// Reference: rippled getRate(STAmount(iss, dstQIn), STAmount(iss, srcQOut))
	// getRate(out, in) = divide(in, out) = srcQOut / dstQIn
	srcQOutAmt := NewIOUEitherAmount(state.NewIssuedAmountFromValue(int64(srcQOut), 0, "", ""))
	dstQInAmt := NewIOUEitherAmount(state.NewIssuedAmountFromValue(int64(dstQIn), 0, "", ""))
	q := QualityFromAmountsWithNumberContext(srcQOutAmt, dstQInAmt, v.NumberContext())

	return &q, srcDebtDir
}

// GetQualityFunc returns the QualityFunction for this step.
// DirectStepI uses the default implementation: CLOB-like QF from QualityUpperBound.
// Reference: rippled Steps.h Step::getQualityFunc() default implementation
func (s *DirectStepI) GetQualityFunc(v *PaymentSandbox, prevStepDir DebtDirection) (*QualityFunction, DebtDirection) {
	q, dir := s.QualityUpperBound(v, prevStepDir)
	if q == nil {
		return nil, dir
	}
	return newCLOBLikeQualityFunction(numberMath{ctx: v.NumberContext()}, *q), dir
}

// IsZero returns true if the amount is zero
func (s *DirectStepI) IsZero(amt EitherAmount) bool {
	if amt.IsNative {
		return true // Native is effectively zero for IOU step
	}
	return amt.IOU.IsZero()
}

// EqualIn returns true if input portions are equal
func (s *DirectStepI) EqualIn(a, b EitherAmount) bool {
	if a.IsNative != b.IsNative {
		return false
	}
	if a.IsNative {
		return a.XRP == b.XRP
	}
	return a.IOU.Compare(b.IOU) == 0
}

// EqualOut returns true if output portions are equal
func (s *DirectStepI) EqualOut(a, b EitherAmount) bool {
	return s.EqualIn(a, b)
}

// Inactive returns false - DirectStepI doesn't become inactive
func (s *DirectStepI) Inactive() bool {
	return false
}

// OffersUsed returns 0 - DirectStepI doesn't use offers
func (s *DirectStepI) OffersUsed() uint32 {
	return 0
}

// DirectStepAccts returns (src, dst) accounts
func (s *DirectStepI) DirectStepAccts() *[2][20]byte {
	return &[2][20]byte{s.src, s.dst}
}

// BookStepBook returns nil - this is not a book step
func (s *DirectStepI) BookStepBook() *Book {
	return nil
}

// LineQualityIn returns the QualityIn for the dst's trust line
func (s *DirectStepI) LineQualityIn(v *PaymentSandbox) uint32 {
	return s.quality(&trustLineRef{step: s, sb: v}, true) // true = QualityDirection::in
}

// ValidFwd validates that the step can correctly execute in forward
func (s *DirectStepI) ValidFwd(sb *PaymentSandbox, afView *PaymentSandbox, in EitherAmount) (bool, EitherAmount) {
	if s.cache == nil {
		return false, ZeroIOUEitherAmount(s.currency, "")
	}

	if in.IsNative {
		return false, ZeroIOUEitherAmount(s.currency, "")
	}

	maxSrcToDst, _ := s.maxPaymentFlow(sb, s.trustLine(sb))

	if maxSrcToDst.Compare(s.cache.srcToDst) < 0 {
		// Exceeded max
		return false, NewIOUEitherAmount(s.cache.out)
	}

	return true, NewIOUEitherAmount(s.cache.out)
}

// maxPaymentFlow returns the maximum amount that can flow and the debt
// direction, given the step's trust line as read by trustLine.
func (s *DirectStepI) maxPaymentFlow(sb *PaymentSandbox, line *state.RippleState) (tx.Amount, DebtDirection) {
	srcOwed := s.accountHolds(sb, line)
	zeroAmt := tx.NewIssuedAmount(0, -100, s.currency, "")

	if srcOwed.Compare(zeroAmt) > 0 {
		// Source holds IOUs from dst - they can redeem up to their balance
		return srcOwed, DebtDirectionRedeems
	}

	// Source has issued IOUs to dst (srcOwed is negative or zero)
	// They can issue up to (credit limit - what they've already issued)
	creditLimit := s.creditLimit(line)
	// srcOwed is negative, so creditLimit + srcOwed = creditLimit - |srcOwed|
	maxIssue, _ := creditLimit.AddWithNumberContext(srcOwed, sb.NumberContext(), state.RoundToNearest)
	return maxIssue, DebtDirectionIssues
}

// qualities returns srcQOut and dstQIn based on debt direction
func (s *DirectStepI) qualities(sb *PaymentSandbox, line *trustLineRef, srcDebtDir DebtDirection, dir StrandDirection) (uint32, uint32) {
	if Redeems(srcDebtDir) {
		return s.qualitiesSrcRedeems(sb, line)
	}
	return s.qualitiesSrcIssues(sb, line, dir)
}

// qualitiesSrcRedeems returns qualities when source redeems
func (s *DirectStepI) qualitiesSrcRedeems(sb *PaymentSandbox, line *trustLineRef) (uint32, uint32) {
	if s.prevStep == nil {
		return QualityOne, QualityOne
	}

	prevStepQIn := s.prevStep.LineQualityIn(sb)
	srcQOut := max(
		// QualityDirection::out
		prevStepQIn, s.quality(line, false))
	return srcQOut, QualityOne
}

// qualitiesSrcIssues returns qualities when source issues. It resolves the
// previous step's debt direction by re-querying it for the given strand
// direction (used by the Rev/Fwd paths).
func (s *DirectStepI) qualitiesSrcIssues(sb *PaymentSandbox, line *trustLineRef, dir StrandDirection) (uint32, uint32) {
	prevDebtDir := DebtDirectionIssues
	if s.prevStep != nil {
		prevDebtDir = s.prevStep.DebtDirection(sb, dir)
	}
	return s.qualitiesSrcIssuesDir(sb, line, prevDebtDir)
}

// qualitiesSrcIssuesDir returns qualities when source issues, charging the
// input transfer rate when the PROPAGATED previous-step direction redeems.
// This mirrors rippled's qualitiesSrcIssues(v, prevStepDebtDirection), which
// takes the direction directly rather than re-deriving it — required by the
// quality-upper-bound walk so the propagated direction is honoured.
// Reference: rippled DirectStep.cpp lines 783-806.
func (s *DirectStepI) qualitiesSrcIssuesDir(sb *PaymentSandbox, line *trustLineRef, prevStepDir DebtDirection) (uint32, uint32) {
	// Charge transfer rate when issuing and previous step redeems
	var srcQOut uint32 = QualityOne
	if Redeems(prevStepDir) {
		srcQOut = tx.GetTransferRateByID(sb, s.src)
	}

	dstQIn := s.quality(line, true) // QualityDirection::in

	// If this is the last step, cap dstQIn at QUALITY_ONE
	if s.isLast && dstQIn > QualityOne {
		dstQIn = QualityOne
	}

	return srcQOut, dstQIn
}

// trustLine returns the src/dst trust line, or nil when it is absent or
// unreadable.
func (s *DirectStepI) trustLine(sb *PaymentSandbox) *state.RippleState {
	data, err := sb.Read(keylet.Line(s.src, s.dst, s.currency))
	if err != nil || data == nil {
		return nil
	}
	rs, err := state.ParseRippleState(data)
	if err != nil {
		return nil
	}
	return rs
}

// trustLineRef reads a step's trust line on first use and reuses it for the
// rest of one Rev, Fwd or quality query, none of which writes the line before
// its last use. The parsed line is read-only.
type trustLineRef struct {
	step *DirectStepI
	sb   *PaymentSandbox
	rs   *state.RippleState
	read bool
}

func (r *trustLineRef) get() *state.RippleState {
	if !r.read {
		r.rs, r.read = r.step.trustLine(r.sb), true
	}
	return r.rs
}

// quality returns the quality setting from the trust line
// isIn: true for QualityIn (dst's perspective), false for QualityOut (src's perspective)
func (s *DirectStepI) quality(line *trustLineRef, isIn bool) uint32 {
	// Offer crossing ignores trust line Quality fields.
	// Reference: rippled DirectIOfferCrossingStep::quality() lines 370-375
	if s.offerCrossing {
		return QualityOne
	}

	if s.src == s.dst {
		return QualityOne
	}

	rs := line.get()
	if rs == nil {
		return QualityOne
	}

	if isIn {
		// QualityIn for dst
		if state.CompareAccountIDs(s.dst, s.src) < 0 {
			if rs.LowQualityIn != 0 {
				return rs.LowQualityIn
			}
		} else {
			if rs.HighQualityIn != 0 {
				return rs.HighQualityIn
			}
		}
	} else {
		// QualityOut for src
		if state.CompareAccountIDs(s.src, s.dst) < 0 {
			if rs.LowQualityOut != 0 {
				return rs.LowQualityOut
			}
		} else {
			if rs.HighQualityOut != 0 {
				return rs.HighQualityOut
			}
		}
	}

	return QualityOne
}

// accountHolds returns the balance src holds of dst's IOUs.
// The result is adjusted by the BalanceHook to account for deferred credits,
// preventing double-counting across payment paths.
// Reference: rippled View.cpp accountHolds() lines 385-465
func (s *DirectStepI) accountHolds(sb *PaymentSandbox, rs *state.RippleState) tx.Amount {
	if rs == nil {
		return tx.NewIssuedAmount(0, -100, s.currency, "")
	}

	// Balance is from low account's perspective (rippled convention):
	// Positive balance = LOW is OWED by HIGH (LOW has credit/can redeem from HIGH)
	// Negative balance = LOW OWES HIGH (LOW has debt to HIGH)
	balance := rs.Balance

	srcIsLow := state.CompareAccountIDs(s.src, s.dst) < 0

	if !srcIsLow {
		// Put balance in src's terms (src is high account)
		balance = balance.Negate()
	}

	// Set issuer to dst (the counterparty) to match rippled's convention.
	// Reference: rippled View.cpp accountHolds() line 453: amount.setIssuer(issuer)
	balance.Issuer = state.EncodeAccountIDSafe(s.dst)

	// Apply the balance hook to account for deferred credits.
	// This prevents self-payments and circular paths from double-counting liquidity.
	// Reference: rippled View.cpp accountHolds() line 464: return view.balanceHook(account, issuer, amount)
	return sb.BalanceHook(s.src, s.dst, balance)
}

// creditLimit returns the credit limit dst has extended to src
func (s *DirectStepI) creditLimit(rs *state.RippleState) tx.Amount {
	if rs == nil {
		return tx.NewIssuedAmount(0, -100, s.currency, "")
	}

	// Return dst's limit (what dst allows src to owe)
	if state.CompareAccountIDs(s.dst, s.src) < 0 {
		// dst is low account
		return rs.LowLimit
	}
	// dst is high account
	return rs.HighLimit
}

// DirectStepSrcAcct returns the source account for NoRipple checking
// Reference: rippled Steps.h directStepSrcAcct()
func (s *DirectStepI) DirectStepSrcAcct() *[20]byte {
	return &s.src
}

// Check validates the step without strand loop detection.
func (s *DirectStepI) Check(sb *PaymentSandbox) ter.Result {
	if result := s.checkAccounts(sb); result != ter.TesSUCCESS {
		return result
	}
	return s.checkLine(sb)
}

// checkAccounts runs the checks rippled performs before loop detection:
// endpoint validity, source existence, freeze and NoRipple.
func (s *DirectStepI) checkAccounts(sb *PaymentSandbox) ter.Result {
	if s.src == ([20]byte{}) || s.dst == ([20]byte{}) || s.src == s.dst {
		return ter.TemBAD_PATH
	}

	exists, err := sb.Exists(keylet.Account(s.src))
	if err != nil {
		return ter.TefINTERNAL
	}
	if !exists {
		return ter.TerNO_ACCOUNT
	}

	// Pure issue/redeem (single-step strand) can't be frozen.
	if !(s.isFirst && s.isLast) {
		if result := checkFreezeAndLPToken(sb, s.src, s.dst, s.currency); result != ter.TesSUCCESS {
			return result
		}
	}

	if prev, ok := s.prevStep.(*DirectStepI); ok {
		if result := checkNoRipple(sb, prev.src, s.src, s.dst, s.currency); result != ter.TesSUCCESS {
			return result
		}
	}

	return ter.TesSUCCESS
}

// checkLine runs the trust line checks rippled performs after loop detection.
func (s *DirectStepI) checkLine(sb *PaymentSandbox) ter.Result {
	if rules := sb.Rules(); rules != nil && rules.Enabled(amendment.FeatureFixCleanup3_5_0) {
		src, err := state.ReadAccountRoot(sb, s.src)
		if err != nil {
			return ter.TefINTERNAL
		}
		holder, issuer := s.src, s.dst
		if src.HasAMMID() {
			holder, issuer = s.dst, s.src
		}
		if result := mptutil.CheckLPTokenAuthorization(sb, holder, issuer, s.currency, s.parentCloseTime); result != ter.TesSUCCESS {
			return result
		}
	}
	// Offer crossing creates trust lines on demand, so it has nothing to check.
	if s.offerCrossing {
		return ter.TesSUCCESS
	}

	// Check trust line exists
	trustLineKey := keylet.Line(s.src, s.dst, s.currency)
	data, err := sb.Read(trustLineKey)
	if err != nil {
		return ter.TefINTERNAL
	}
	if data == nil {
		return ter.TerNO_LINE
	}
	rs, parseErr := state.ParseRippleState(data)

	// Check authorization
	// Reference: rippled DirectStep.cpp checkAuth()
	if result := checkAuth(sb, s.src, s.dst, rs); result != ter.TesSUCCESS {
		return result
	}

	// If previous step is a BookStep, check single-sided NoRipple.
	// Reference: rippled DirectStep.cpp:432-441
	//   if (ctx.prevStep && ctx.prevStep->bookStepBook())
	//       check src's NoRipple on the src↔dst trust line
	if s.prevStep != nil {
		if s.prevStep.BookStepBook() != nil {
			if parseErr != nil {
				return ter.TefINTERNAL
			}
			srcIsHigh := state.CompareAccountIDs(s.src, s.dst) > 0
			var noRippleFlag uint32
			if srcIsHigh {
				noRippleFlag = state.LsfHighNoRipple
			} else {
				noRippleFlag = state.LsfLowNoRipple
			}
			if rs.Flags&noRippleFlag != 0 {
				return ter.TerNO_RIPPLE
			}
		}
	}

	// Check credit limit — if dst's credit with src is exhausted, path is dry.
	// Reference: rippled DirectStep.cpp:445-456, Credit.cpp creditBalance/creditLimit
	//   owed = creditBalance(view, dst_, src_, currency_)
	//     → reads sfBalance; negates if dst_ < src_ (i.e., dst is the low account)
	//   limit = creditLimit(view, dst_, src_, currency_)
	//     → dst_ < src_ ? sfLowLimit : sfHighLimit
	//   if (owed <= 0 && -owed >= limit) → tecPATH_DRY
	{
		if parseErr == nil {
			// creditBalance(dst_, src_): negate when dst_ < src_ (dst is low account)
			owed := rs.Balance
			if state.CompareAccountIDs(s.dst, s.src) < 0 {
				owed = owed.Negate()
			}
			zeroAmt := tx.NewIssuedAmount(0, -100, s.currency, "")
			if owed.Compare(zeroAmt) <= 0 {
				// creditLimit(dst_, src_): dst_ < src_ → LowLimit, else HighLimit
				var limit tx.Amount
				if state.CompareAccountIDs(s.dst, s.src) < 0 {
					limit = rs.LowLimit
				} else {
					limit = rs.HighLimit
				}
				negOwed := owed.Negate()
				if negOwed.Compare(limit) >= 0 {
					return ter.TecPATH_DRY
				}
			}
		}
	}

	return ter.TesSUCCESS
}

// checkAuth checks if the trust line is properly authorized when RequireAuth is set.
// Reference: rippled DirectStep.cpp check() - auth section (lines 420-430)
// Only checks if the SOURCE requires auth and has authorized the trust line.
// The auth flag checked is on the source's own side:
//
//	(src > dst) ? lsfHighAuth : lsfLowAuth
//
// Auth is only checked when the balance is zero. rs is the src/dst trust line
// the caller read from view, nil when it does not parse.
func checkAuth(view *PaymentSandbox, src, dst [20]byte, rs *state.RippleState) ter.Result {
	// Read source account to check RequireAuth
	srcKey := keylet.Account(src)
	srcData, err := view.Read(srcKey)
	if err != nil || srcData == nil {
		return ter.TesSUCCESS
	}

	srcAccount, err := state.ParseAccountRoot(srcData)
	if err != nil {
		return ter.TesSUCCESS
	}

	// Only check auth if source has RequireAuth
	if (srcAccount.Flags & state.LsfRequireAuth) == 0 {
		return ter.TesSUCCESS
	}

	if rs == nil {
		return ter.TefINTERNAL
	}

	// Check the source's own auth flag
	// Reference: rippled DirectStep.cpp L420:
	//   auto const authField = (src_ > dst_) ? lsfHighAuth : lsfLowAuth;
	srcIsHigh := state.CompareAccountIDs(src, dst) > 0
	var authFlag uint32
	if srcIsHigh {
		authFlag = state.LsfHighAuth
	} else {
		authFlag = state.LsfLowAuth
	}

	// Only block if auth flag is NOT set AND balance is zero
	// Reference: rippled DirectStep.cpp L422-430
	if (rs.Flags&authFlag) == 0 && rs.Balance.Signum() == 0 {
		return ter.TerNO_AUTH
	}

	return ter.TesSUCCESS
}

// checkFreezeAndLPToken runs the freeze and LP-token transfer checks common to
// payment and offer-crossing direct steps, reading dst's AccountRoot once.
// Reference: rippled DirectStepI<TDerived>::check() lines 906-912.
func checkFreezeAndLPToken(view *PaymentSandbox, src, dst [20]byte, currency string) ter.Result {
	dstAccount, dstErr := tx.ReadAccountRoot(view, dst)
	if result := checkFreeze(view, src, dst, currency, dstAccount); result != ter.TesSUCCESS {
		return result
	}
	if dstErr != nil {
		return ter.TecINTERNAL
	}
	return mptutil.CanTransferLPTokenOf(view, src, dst, dstAccount)
}

// checkFreeze checks if a trust line is frozen. dstAccount is dst's
// AccountRoot as read from view, nil when absent or unreadable.
// Reference: rippled StepChecks.h checkFreeze()
// Returns terNO_LINE if frozen, tesSUCCESS otherwise.
// Order matches rippled: global freeze → individual freeze → deep freeze.
func checkFreeze(view *PaymentSandbox, src, dst [20]byte, currency string, dstAccount *state.AccountRoot) ter.Result {
	// 1. Check global freeze on destination account
	// Reference: rippled StepChecks.h:43-49
	if tx.IsAccountGlobalFrozen(dstAccount) {
		return ter.TerNO_LINE
	}

	// 2. Read trust line — if it doesn't exist, skip trust-line freeze checks.
	// During offer crossing, trust lines may not exist yet (created on demand).
	// Reference: rippled StepChecks.h:51 — `if (auto sle = view.read(...))`
	trustLineKey := keylet.Line(src, dst, currency)
	data, err := view.Read(trustLineKey)
	if err != nil {
		return ter.TefINTERNAL
	}
	if data != nil {
		rs, err := state.ParseRippleState(data)
		if err != nil {
			return ter.TefINTERNAL
		}

		if tx.IsRippleStateFrozenBy(rs, dst, src) {
			return ter.TerNO_LINE
		}

		// 4. Check deep freeze — either side having deep freeze blocks the line
		// Reference: rippled StepChecks.h:58-62
		if (rs.Flags&state.LsfHighDeepFreeze) != 0 || (rs.Flags&state.LsfLowDeepFreeze) != 0 {
			return ter.TerNO_LINE
		}
	}

	// 5. LP-token arm: a step toward an AMM pseudo-account (the LP-token issuer,
	// i.e. dst) fails when the AMM's underlying assets are frozen for src. An
	// unresolvable AMM SLE is a corrupt-ledger invariant violation and yields
	// tecINTERNAL, before the frozen test.
	// Reference: rippled StepChecks.h:65-83.
	if rules := view.Rules(); rules != nil && rules.Enabled(amendment.FeatureFixFrozenLPTokenTransfer) {
		switch mptutil.LPTokenFrozenOf(view, src, dstAccount) {
		case mptutil.LPTokenAMMUnresolvable:
			return ter.TecINTERNAL
		case mptutil.LPTokenFrozen:
			return ter.TerNO_LINE
		}
	}

	return ter.TesSUCCESS
}

// checkNoRipple checks if the middle account (cur) has NoRipple set on both sides.
// Reference: rippled StepChecks.h checkNoRipple()
func checkNoRipple(view *PaymentSandbox, prev, cur, next [20]byte, currency string) ter.Result {
	// Fetch the ripple lines into and out of this node
	sleInKey := keylet.Line(prev, cur, currency)
	sleOutKey := keylet.Line(cur, next, currency)

	sleInData, err := view.Read(sleInKey)
	if err != nil || sleInData == nil {
		return ter.TerNO_LINE
	}

	sleOutData, err := view.Read(sleOutKey)
	if err != nil || sleOutData == nil {
		return ter.TerNO_LINE
	}

	sleIn, err := state.ParseRippleState(sleInData)
	if err != nil {
		return ter.TefINTERNAL
	}

	sleOut, err := state.ParseRippleState(sleOutData)
	if err != nil {
		return ter.TefINTERNAL
	}

	// Check NoRipple flags
	// Reference: rippled StepChecks.h:105-106
	// The flag to check depends on account ordering in the trust line
	curIsHighIn := state.CompareAccountIDs(cur, prev) > 0
	curIsHighOut := state.CompareAccountIDs(cur, next) > 0

	var noRippleIn, noRippleOut bool
	if curIsHighIn {
		noRippleIn = (sleIn.Flags & state.LsfHighNoRipple) != 0
	} else {
		noRippleIn = (sleIn.Flags & state.LsfLowNoRipple) != 0
	}

	if curIsHighOut {
		noRippleOut = (sleOut.Flags & state.LsfHighNoRipple) != 0
	} else {
		noRippleOut = (sleOut.Flags & state.LsfLowNoRipple) != 0
	}

	// If BOTH sides have NoRipple set, return terNO_RIPPLE
	if noRippleIn && noRippleOut {
		return ter.TerNO_RIPPLE
	}

	return ter.TesSUCCESS
}

// mulRatioAmount multiplies an Amount by num/den
func mulRatioAmount(
	amt tx.Amount,
	num, den uint32,
	roundUp bool,
	numberContext state.NumberContext,
) tx.Amount {
	return amt.MulRatioWithNumberContext(num, den, roundUp, numberContext)
}
