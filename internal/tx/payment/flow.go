package payment

import (
	"fmt"
	"sort"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// flowOpts carries the offer-crossing FillOrKill context that only affects the
// final result-code decision (rippled StrandFlow.h:827-893). Payments and
// non-FillOrKill crossings leave these at their zero values.
type flowOpts struct {
	// fillOrKillEnabled mirrors rippled's fixFillOrKill amendment state.
	fillOrKillEnabled bool
	// offerCrossingSell is true when offerCrossing == OfferCrossing::sell.
	offerCrossingSell bool
	// offersConsidered receives the aggregate number of offer steps walked by
	// this flow when an optional diagnostic caller supplies a counter.
	offersConsidered *uint32
}

// FlowOption configures the FillOrKill termination behavior of Flow.
type FlowOption func(*flowOpts)

// WithFillOrKill threads the FillOrKill sell/amendment context into Flow so the
// under-delivery termination matches rippled's flowCross. It is only meaningful
// when Flow is called with partialPayment=false (a FillOrKill offer crossing).
func WithFillOrKill(fillOrKillEnabled, offerCrossingSell bool) FlowOption {
	return func(o *flowOpts) {
		o.fillOrKillEnabled = fillOrKillEnabled
		o.offerCrossingSell = offerCrossingSell
	}
}

// withOffersConsidered binds an optional diagnostic counter to Flow. The
// counter is updated once when Flow returns, including early-return paths.
func withOffersConsidered(counter *uint32) FlowOption {
	return func(o *flowOpts) {
		o.offersConsidered = counter
	}
}

// Flow executes payment across multiple strands, selecting the best quality paths.
//
// The algorithm matches rippled's StrandFlow.h flow() function:
//  1. Each iteration re-sorts active strands by quality upper bound (best first)
//  2. Execute strands in order; take the FIRST successful strand (break inner loop)
//  3. Track total offers considered across ALL strands and iterations
//  4. Stop when total offers >= 1500 (maxOffersToConsider)
//
// Parameters:
//   - baseView: PaymentSandbox with ledger state
//   - strands: List of executable strands
//   - outReq: Requested output amount
//   - partialPayment: Whether partial payments are allowed
//   - limitQuality: Optional quality limit (nil means no limit)
//   - sendMax: Optional maximum input amount
//   - offerCrossing: Whether this is an offer-crossing flow (vs a payment)
//
// Returns: FlowResult with actual amounts and state changes
func Flow(
	baseView *PaymentSandbox,
	strands []Strand,
	outReq EitherAmount,
	partialPayment bool,
	limitQuality *Quality,
	sendMax *EitherAmount,
	ammCtx *AMMContext,
	offerCrossing bool,
	opts ...FlowOption,
) FlowResult {
	var fo flowOpts
	for _, opt := range opts {
		opt(&fo)
	}
	var offersConsidered uint32
	if fo.offersConsidered != nil {
		defer func() {
			*fo.offersConsidered += offersConsidered
		}()
	}
	if len(strands) == 0 {
		return FlowResult{
			In:              ZeroXRPEitherAmount(),
			Out:             ZeroXRPEitherAmount(),
			Sandbox:         nil,
			RemovableOffers: nil,
			Result:          ter.TecPATH_DRY,
		}
	}

	// Create the main sandbox that accumulates all changes
	accumSandbox := NewChildSandbox(baseView)
	numberContext := accumSandbox.NumberContext()
	rules := accumSandbox.Rules()
	cleanup350 := rules != nil && rules.Enabled(amendment.FeatureFixCleanup3_5_0)

	allOfrsToRm := make(map[[32]byte]bool)

	// Initialize result accumulators
	var totalIn, totalOut EitherAmount
	switch {
	case outReq.IsNative:
		totalOut = ZeroXRPEitherAmount()
	case outReq.IsMPT:
		totalOut = ZeroMPTEitherAmount(outReq.MPTID)
	default:
		totalOut = ZeroIOUEitherAmount(outReq.IOU.Currency, outReq.IOU.Issuer)
	}
	if sendMax != nil {
		switch {
		case sendMax.IsNative:
			totalIn = ZeroXRPEitherAmount()
		case sendMax.IsMPT:
			totalIn = ZeroMPTEitherAmount(sendMax.MPTID)
		default:
			totalIn = ZeroIOUEitherAmount(sendMax.IOU.Currency, sendMax.IOU.Issuer)
		}
		if sendMax.IsNegative() {
			sendMax = nil
		}
	} else {
		totalIn = ZeroXRPEitherAmount()
	}

	// Track remaining output needed
	remainingOut := outReq

	// Track remaining input available (if sendMax specified)
	var remainingIn *EitherAmount
	if sendMax != nil {
		ri := *sendMax
		remainingIn = &ri
	}

	// ActiveStrands: next holds strands to be activated on next iteration.
	// cur holds strands being evaluated this iteration.
	// Reference: rippled StrandFlow.h ActiveStrands class
	next := make([]*Strand, 0, len(strands))
	for i := range strands {
		next = append(next, &strands[i])
	}

	const maxTries = 1000
	var maxOffersToConsider uint32 = 1500

	// Saved amounts for precision: sum from smallest to largest
	// Reference: rippled uses flat_multiset for savedIns/savedOuts
	var savedIns []EitherAmount
	var savedOuts []EitherAmount
	aggregateOverflow := func() FlowResult {
		return FlowResult{
			In:              zeroCrossAmount(FromEitherAmount(savedIns[0])),
			Out:             zeroCrossAmount(FromEitherAmount(outReq)),
			RemovableOffers: allOfrsToRm,
			Result:          ter.TecPATH_DRY,
		}
	}

	// curTry mirrors rippled's loop counter. rippled increments it at the top of
	// each pass and bails with telFAILED_PROCESSING once it reaches maxTries while
	// the strand still owes output — the engine couldn't converge in time.
	// Reference: rippled StrandFlow.h lines 643-650.
	var curTry uint32
	for {
		// Mirror rippled's while-guard: continue only while remainingOut > 0 and
		// (no sendMax or remainingIn > 0). A non-positive remainingOut (zero OR
		// negative) stops the loop — we must not treat a negative remainder as
		// "more to deliver". Over-delivery (negative remainder) is surfaced by the
		// final actualOut > outReq → tefEXCEPTION check.
		// Reference: rippled StrandFlow.h line 643.
		if remainingOut.IsZero() || remainingOut.IsNegative() {
			break
		}
		if remainingIn != nil && (remainingIn.IsNegative() || remainingIn.IsZero()) {
			break
		}

		curTry++
		if curTry >= maxTries {
			return FlowResult{
				In:              ZeroXRPEitherAmount(),
				Out:             ZeroXRPEitherAmount(),
				Sandbox:         nil,
				RemovableOffers: allOfrsToRm,
				Result:          ter.TelFAILED_PROCESSING,
			}
		}
		// activateNext: move next -> cur, optionally re-sorting by quality
		// Reference: rippled ActiveStrands::activateNext()
		var cur []*Strand
		if len(next) > 1 {
			// Re-sort strands by quality upper bound (higher quality = better = first)
			type strandQ struct {
				strand  *Strand
				quality Quality
			}
			var strandQuals []strandQ
			for _, s := range next {
				if s == nil {
					continue
				}
				q := GetStrandQuality(*s, accumSandbox)
				if q == nil {
					continue
				}
				// Filter by limitQuality
				if limitQuality != nil && q.WorseThan(*limitQuality) {
					continue
				}
				strandQuals = append(strandQuals, strandQ{strand: s, quality: *q})
			}
			// Stable sort by quality (better first)
			sort.SliceStable(strandQuals, func(i, j int) bool {
				return strandQuals[i].quality.BetterThan(strandQuals[j].quality)
			})
			cur = make([]*Strand, 0, len(strandQuals))
			for _, sq := range strandQuals {
				cur = append(cur, sq.strand)
			}
		} else {
			cur = next
		}
		next = make([]*Strand, 0, len(cur))

		if len(cur) == 0 {
			break
		}

		// Update AMMContext multiPath for this iteration
		// Reference: rippled StrandFlow.h line 654: ammContext.setMultiPath(activeStrands.size() > 1)
		if ammCtx != nil {
			ammCtx.SetMultiPath(len(cur) > 1)
		}

		// Limit output if one strand and limitQuality is set.
		// This reduces the output to generate exact requested limitQuality
		// when the path contains AMM (non-constant quality).
		// Reference: rippled StrandFlow.h lines 656-662
		limitRemainingOut := remainingOut
		if len(cur) == 1 && limitQuality != nil && cur[0] != nil {
			limitRemainingOut = limitOut(accumSandbox, *cur[0], remainingOut, *limitQuality)
		}
		adjustedRemOut := limitRemainingOut.Compare(remainingOut) != 0

		iterOfrsToRm := make(map[[32]byte]*BookStep)
		budgetLeft := offersConsidered < maxOffersToConsider
		retried := false

		type bestStrand struct {
			in      EitherAmount
			out     EitherAmount
			sandbox *PaymentSandbox
			quality Quality
		}
		var best *bestStrand

		for strandIndex := 0; strandIndex < len(cur); strandIndex++ {
			strand := cur[strandIndex]
			if strand == nil {
				continue
			}

			// Clear AMM liquidity used flag before each strand attempt.
			// Reference: rippled StrandFlow.h line 687: ammContext.clear()
			if ammCtx != nil {
				ammCtx.Clear()
			}

			// During offer crossing with a quality limit, skip any strand whose
			// quality upper bound (the best the strand could deliver — the book
			// tip or AMM) is worse than the taker's limit. This is the gate that
			// prevents the strand's forEachOffer/OfferStream from ever running on
			// a book whose tip is beyond the limit, so a beyond-limit found-
			// unfunded tip is only groomed away when the strand actually executes
			// (its upper bound meets the limit). rippled applies this on EVERY
			// offer-crossing strand; the activateNext sort-filter above only fires
			// for >1 strand, so this is the catch-all for the single-strand case.
			// Reference: rippled StrandFlow.h lines 688-692 (if (offerCrossing &&
			// limitQuality) { qualityUpperBound < limitQuality -> continue }).
			if offerCrossing && limitQuality != nil {
				strandQ := GetStrandQuality(*strand, accumSandbox)
				if strandQ == nil || strandQ.WorseThan(*limitQuality) {
					continue
				}
			}

			// Execute this strand with the potentially limited output.
			// Reference: rippled StrandFlow.h line 694: flow(sb, *strand, remainingIn, limitRemainingOut, j)
			for _, step := range *strand {
				if book, ok := step.(*BookStep); ok {
					book.ranked = cleanup350 && len(cur) > 1
				}
			}
			result := ExecuteStrand(accumSandbox, *strand, remainingIn, limitRemainingOut)
			if result.FatalResult != ter.TesSUCCESS {
				return FlowResult{
					In:      ZeroXRPEitherAmount(),
					Out:     ZeroXRPEitherAmount(),
					Sandbox: nil,
					Result:  result.FatalResult,
				}
			}

			for _, step := range *strand {
				if book, ok := step.(*BookStep); ok {
					for key := range book.PermRemovals() {
						iterOfrsToRm[key] = book
					}
				}
			}
			offersConsidered += result.OffersUsed
			if !result.Success || result.Out.IsZero() {
				if cleanup350 && len(cur) > 1 && budgetLeft && !result.Inactive && len(result.OffsToRm) > 0 {
					next = append(next, cur[strandIndex:]...)
					retried = true
					break
				}
				continue
			}

			// Calculate actual quality
			q := QualityFromAmountsWithNumberContext(result.In, result.Out, numberContext)

			// Check quality limit.
			// limitOut() finds output to generate exact requested limitQuality.
			// But the actual limit quality might be slightly off due to round off.
			// Reference: rippled StrandFlow.h lines 720-731
			if limitQuality != nil && q.WorseThan(*limitQuality) {
				if !adjustedRemOut || !WithinRelativeDistance(numberContext, q, *limitQuality, numberContext.Number(1, -7, state.RoundToNearest)) {
					continue
				}
			}

			// Take the FIRST successful strand, then break.
			// Reference: rippled StrandFlow.h lines 733-741
			if !result.Inactive {
				next = append(next, strand)
			}
			best = &bestStrand{
				in:      result.In,
				out:     result.Out,
				sandbox: result.Sandbox,
				quality: q,
			}
			// Push remaining strands to next
			for ri := strandIndex + 1; ri < len(cur); ri++ {
				next = append(next, cur[ri])
			}
			break
		}

		// Determine if we should break after this iteration
		shouldBreak := !retried && (best == nil || offersConsidered >= maxOffersToConsider)
		checkFunds := cleanup350 && len(savedOuts) != 0
		if best != nil {
			savedIns = append(savedIns, best.in)
			savedOuts = append(savedOuts, best.out)

			// Recalculate remaining from totals for precision.
			// rippled does NOT clamp a negative remainder; it lets the while-guard
			// terminate the loop and surfaces over-delivery via the final
			// actualOut > outReq → tefEXCEPTION check.
			// Reference: rippled StrandFlow.h lines 783-785.
			var ok bool
			totalOut, ok = sumAmountsWithNumberContext(savedOuts, numberContext)
			if !ok {
				return aggregateOverflow()
			}
			remainingOut = outReq.SubWithNumberContext(totalOut, numberContext)
			if sendMax != nil {
				totalIn, ok = sumAmountsWithNumberContext(savedIns, numberContext)
				if !ok {
					return aggregateOverflow()
				}
				ri := sendMax.SubWithNumberContext(totalIn, numberContext)
				remainingIn = &ri
			}

			// Apply the best strand's sandbox changes
			if best.sandbox != nil {
				if err := best.sandbox.Apply(accumSandbox); err != nil {
					return FlowResult{
						In:              totalIn,
						Out:             totalOut,
						Sandbox:         accumSandbox,
						RemovableOffers: allOfrsToRm,
						Result:          ter.TefINTERNAL,
					}
				}
			}
			// Update AMM iteration counter
			// Reference: rippled StrandFlow.h line 798: ammContext.update()
			if ammCtx != nil {
				ammCtx.Update()
			}
		}

		// Delete removable offers from the accumulating sandbox
		if len(iterOfrsToRm) > 0 {
			for _, k := range state.SortedLedgerKeys(iterOfrsToRm) {
				retainOnFailure := false
				if checkFunds {
					var err error
					retainOnFailure, err = iterOfrsToRm[k].removalDependsOnPriorPass(baseView, accumSandbox, k)
					if err != nil {
						return FlowResult{Result: offerCleanupResult(err)}
					}
				}
				if !retainOnFailure {
					allOfrsToRm[k] = true
				}
				if err := offerDeleteInSandbox(accumSandbox, k); err != nil {
					return FlowResult{
						In:      ZeroXRPEitherAmount(),
						Out:     ZeroXRPEitherAmount(),
						Sandbox: nil,
						Result:  offerCleanupResult(err),
					}
				}
			}
		}

		if shouldBreak {
			break
		}
	}

	if sendMax == nil && len(savedIns) > 0 {
		var ok bool
		totalIn, ok = sumAmountsWithNumberContext(savedIns, numberContext)
		if !ok {
			return aggregateOverflow()
		}
	}

	// An XRP-movement guard tripping during crossing aborts the flow with
	// FAILED_PROCESSING, mirroring rippled's Throw<FlowException>(dr) from
	// BookStep::consumeOffer — the whole flow is discarded, no state applied.
	// Defensive: amounts are capped at sender funds, so this never trips in
	// normal operation.
	if accumSandbox.HasFundsFailure() {
		return FlowResult{
			In:              ZeroXRPEitherAmount(),
			Out:             ZeroXRPEitherAmount(),
			Sandbox:         nil,
			RemovableOffers: nil,
			Result:          accumSandbox.failedProcessingResult(),
		}
	}

	// Determine final result code.
	// Reference: rippled StrandFlow.h lines 840-895. The FillOrKill comment block
	// there explains the offer-crossing nuance: under partialPayment=false an
	// offer-crossing flow is a FillOrKill, and whether an under-delivery kills the
	// offer depends on tfSell and the fixFillOrKill amendment.
	//   if (actualOut != outReq) {
	//     if (actualOut > outReq) → tefEXCEPTION (over-delivery; rounding bug)
	//     if (!partialPayment && (!offerCrossing ||
	//          (fixFillOrKill && offerCrossing != sell))) → tecPATH_PARTIAL
	//     else if (actualOut == 0) → tecPATH_DRY
	//   }
	//   if (offerCrossing && !partialPayment &&
	//        (!fixFillOrKill || offerCrossing == sell) && remainingIn != 0)
	//     → tecPATH_PARTIAL  (FillOrKill: all input must be consumed)
	//   otherwise tesSUCCESS.
	resultCode := ter.TesSUCCESS

	if cmp := totalOut.Compare(outReq); cmp != 0 {
		if cmp > 0 {
			// Delivered more than requested. rippled treats this as an
			// engine rounding error and aborts the whole flow with tefEXCEPTION,
			// discarding any state. We do NOT clamp it away (which would hide the
			// condition) — we surface it exactly as rippled does.
			return FlowResult{
				In:              ZeroXRPEitherAmount(),
				Out:             ZeroXRPEitherAmount(),
				Sandbox:         nil,
				RemovableOffers: allOfrsToRm,
				Result:          ter.TefEXCEPTION,
			}
		}
		// cmp < 0: under-delivery.
		// Reference: rippled StrandFlow.h:853-873. For a non-FillOrKill payment
		// (!offerCrossing) partialPayment is true here, so this collapses to the
		// tecPATH_DRY branch. For a FillOrKill offer crossing (partialPayment
		// false) this kills the offer with tecPATH_PARTIAL unless tfSell, whose
		// "spend the whole TakerGets" rule is enforced by the remainingIn check
		// below instead.
		if !partialPayment &&
			(!offerCrossing || (fo.fillOrKillEnabled && !fo.offerCrossingSell)) {
			resultCode = ter.TecPATH_PARTIAL
		} else if partialPayment && totalOut.IsZero() {
			resultCode = ter.TecPATH_DRY
		}
	}

	// FillOrKill sell rule: when offer crossing with partialPayment disabled and
	// either the fixFillOrKill amendment is off or this is a tfSell, the taker
	// must consume the entire input (remainingIn == 0) or the offer is killed.
	// Reference: rippled StrandFlow.h:875-893.
	if resultCode == ter.TesSUCCESS && offerCrossing && !partialPayment &&
		(!fo.fillOrKillEnabled || fo.offerCrossingSell) {
		if remainingIn != nil && !remainingIn.IsZero() {
			resultCode = ter.TecPATH_PARTIAL
		}
	}

	var resultSandbox *PaymentSandbox
	if resultCode == ter.TesSUCCESS {
		resultSandbox = accumSandbox
	}
	return FlowResult{
		In:              totalIn,
		Out:             totalOut,
		Sandbox:         resultSandbox,
		RemovableOffers: allOfrsToRm,
		Result:          resultCode,
	}
}

// limitOut limits the output amount to produce the requested strand limitQuality
// when the path contains AMM (non-constant quality function). Reducing the output
// increases quality of AMM steps, increasing the strand's composite quality.
//
// The function composes QualityFunctions from all steps in the strand, then
// solves for the output that produces the desired average quality.
//
// Returns remainingOut unchanged if:
//   - any step returns nil QualityFunction
//   - the composed QF is constant (all CLOB, no AMM)
//   - the computed output is not less than remainingOut
//   - the computed output is within 1e-9 relative distance of remainingOut
//
// Reference: rippled StrandFlow.h limitOut() lines 369-413
func limitOut(v *PaymentSandbox, strand Strand, remainingOut EitherAmount, limitQuality Quality) EitherAmount {
	var qf *QualityFunction
	dir := DebtDirectionIssues
	for _, step := range strand {
		stepQF, stepDir := step.GetQualityFunc(v, dir)
		if stepQF == nil {
			return remainingOut
		}
		if qf == nil {
			qf = stepQF
		} else {
			qf.Combine(*stepQF)
		}
		dir = stepDir
	}

	// QualityFunction is constant (all CLOB, no AMM)
	if qf == nil || qf.IsConst() {
		return remainingOut
	}

	outAmt := qf.OutFromAvgQ(limitQuality)
	if outAmt == nil {
		return remainingOut
	}

	// Convert the Number result to an EitherAmount matching remainingOut's type.
	// Integral output must be rounded down when the default rounded value would
	// violate the requested average quality.
	var out EitherAmount
	if remainingOut.IsNative {
		prototype := state.NewXRPAmountFromInt(0)
		rounded := qf.math.toAmount(*outAmt, prototype, state.RoundToNearest)
		if rules := v.Rules(); rules != nil && rules.MPTokensV2Enabled() &&
			qf.math.fromAmount(rounded, state.RoundToNearest).Cmp(*outAmt) > 0 &&
			!qf.SatisfiesAvgQ(limitQuality, qf.math.fromAmount(rounded, state.RoundToNearest)) {
			rounded = qf.math.toAmount(*outAmt, prototype, state.RoundDownward)
		}
		out = ToEitherAmount(rounded)
	} else if remainingOut.IsMPT {
		prototype := newMPTAmount(0, remainingOut.MPTID)
		rounded := qf.math.toAmount(*outAmt, prototype, state.RoundToNearest)
		if rules := v.Rules(); rules != nil && rules.MPTokensV2Enabled() &&
			qf.math.fromAmount(rounded, state.RoundToNearest).Cmp(*outAmt) > 0 &&
			!qf.SatisfiesAvgQ(limitQuality, qf.math.fromAmount(rounded, state.RoundToNearest)) {
			rounded = qf.math.toAmount(*outAmt, prototype, state.RoundDownward)
		}
		out = ToEitherAmount(rounded)
	} else {
		out = ToEitherAmount(qf.math.toAmount(*outAmt, remainingOut.IOU, state.RoundToNearest))
	}

	// A tiny difference could be due to round off
	// Reference: rippled withinRelativeDistance(out, remainingOut, Number(1, -9))
	if withinRelativeDistanceAmounts(qf.math.ctx, out, remainingOut, qf.math.number(1, -9, state.RoundToNearest)) {
		return remainingOut
	}

	// Return min(out, remainingOut)
	if out.Compare(remainingOut) < 0 {
		return out
	}
	return remainingOut
}

func sumAmountsWithNumberContext(
	amounts []EitherAmount,
	numberContext state.NumberContext,
) (EitherAmount, bool) {
	if len(amounts) == 0 {
		return ZeroXRPEitherAmount(), true
	}
	if len(amounts) == 1 {
		return amounts[0], true
	}
	// Sort ascending (smallest first) for precision
	sorted := make([]EitherAmount, len(amounts))
	copy(sorted, amounts)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Compare(sorted[j]) < 0
	})
	result := sorted[0]
	for i := 1; i < len(sorted); i++ {
		var ok bool
		result, ok = result.checkedAddWithNumberContext(sorted[i], numberContext)
		if !ok {
			return EitherAmount{}, false
		}
	}
	return result, true
}

// offerDeleteInSandbox deletes an offer from a PaymentSandbox.
// This is the equivalent of rippled's offerDelete() called from StrandFlow.h lines 810-813
// to permanently remove unfunded/expired/degraded-quality offers discovered during flow.
//
// Reference: rippled StrandFlow.h:
//
//	for (auto const& o : ofrsToRm)
//	    if (auto ok = sb.peek(keylet::offer(o)))
//	        offerDelete(sb, ok, j);
func offerDeleteInSandbox(sb *PaymentSandbox, offerKey [32]byte) error {
	return DeleteOfferAtomically(sb, offerKey)
}

// DeleteOfferAtomically removes an offer and adjusts its reserve counters in
// an isolated child sandbox.
func DeleteOfferAtomically(sb *PaymentSandbox, offerKey [32]byte) error {
	offerKL := keylet.Keylet{Key: offerKey}
	offerData, err := sb.Read(offerKL)
	if err != nil {
		return fmt.Errorf("read removable offer: %w", err)
	}
	if offerData == nil {
		return nil
	}

	offer, err := state.ParseLedgerOffer(offerData)
	if err != nil {
		return fmt.Errorf("parse removable offer: %w", err)
	}
	return deleteOfferAtomically(sb, offerKey, offer)
}

func deleteOfferAtomically(sb *PaymentSandbox, offerKey [32]byte, offer *state.LedgerOffer) error {
	ownerID, err := state.DecodeAccountID(offer.Account)
	if err != nil {
		return fmt.Errorf("decode offer owner: %w", err)
	}

	staged := NewChildSandbox(sb)
	removed, err := state.DeleteOffer(staged, keylet.Keylet{Key: offerKey}, offer)
	if err != nil {
		return fmt.Errorf("delete offer: %w", err)
	}
	if !removed {
		return ter.Errorf(ter.TefBAD_LEDGER, "offer removal incomplete")
	}
	if err := tx.DecreaseOwnerCountOnView(staged, ownerID, offer.Sponsor, 1); err != nil {
		return fmt.Errorf("adjust offer owner count: %w", err)
	}
	if err := staged.Apply(sb); err != nil {
		return fmt.Errorf("apply offer removal: %w", err)
	}
	return nil
}

// RippleCalculateResult bundles the outputs of a RippleCalculate run.
type RippleCalculateResult struct {
	ActualIn        EitherAmount
	ActualOut       EitherAmount
	RemovableOffers map[[32]byte]bool
	Sandbox         *PaymentSandbox
	Result          ter.Result
}

// RippleCalculate is the main entry point for path-based payments.
// It converts paths to strands and executes the Flow algorithm.
//
// Parameters:
//   - sandbox: accumulates successful flow changes across calculations
//   - srcAccount: Source account sending the payment
//   - dstAccount: Destination account receiving the payment
//   - dstAmount: Amount to deliver to destination
//   - srcAmount: Maximum amount source will send (SendMax)
//   - paths: Payment paths from transaction
//   - addDefaultPath: Whether to include direct path
//   - partialPayment: Whether partial delivery is allowed
//   - limitQuality: Whether to limit exchange quality
//
// Returns a RippleCalculateResult bundling the actual amounts, removable
// offers, accumulated sandbox, and result code.
func RippleCalculate(
	sandbox *PaymentSandbox,
	srcAccount, dstAccount [20]byte,
	dstAmount tx.Amount,
	srcAmount *tx.Amount,
	paths [][]PathStep,
	addDefaultPath bool,
	partialPayment bool,
	limitQuality bool,
	txHash [32]byte,
	ledgerSeq uint32,
	opts ...RippleCalculateOption,
) (rc RippleCalculateResult) {
	// Apply options
	var rcOpts rippleCalculateOpts
	for _, opt := range opts {
		opt(&rcOpts)
	}

	sandbox.SetTransactionContext(txHash, ledgerSeq)
	if rcOpts.numberContext != nil {
		sandbox.SetNumberContext(*rcOpts.numberContext)
	}
	// Mirror rippled view.open(): the XRP-movement balance guards select the
	// telFAILED_PROCESSING (open) vs tecFAILED_PROCESSING (closed) variant.
	sandbox.SetOpenLedger(rcOpts.openLedger)

	// RippleCalc.cpp in rippled 3.4.1 catches std::exception from payment
	// flow (including strand construction) and returns a fee-claiming
	// tecINTERNAL. Amount arithmetic throws those exceptions in C++; its Go
	// equivalents panic. Do not let them reach the engine's generic
	// tefEXCEPTION boundary, or a valid failed Payment cannot be replayed.
	// Keep this at the payment entry point, not Flow/ExecuteStrand: offer
	// crossing and dry-strand FlowException handling have different semantics.
	defer func() {
		if recovered := recover(); recovered != nil {
			if rcOpts.withoutRippleCalcCatch || !isPaymentFlowArithmeticPanic(recovered) {
				panic(recovered)
			}
			// Discard all accumulated changes, including offer removals. The
			// transaction engine applies only the fee/sequence for tecINTERNAL.
			rc = RippleCalculateResult{
				ActualIn:  ZeroXRPEitherAmount(),
				ActualOut: ZeroXRPEitherAmount(),
				Result:    ter.TecINTERNAL,
			}
		}
	}()

	// Convert paths to strands (offerCrossing=false for payments).
	strandSource := srcAmount
	if srcAmount != nil && srcAmount.IsNegative() && equalTokens(*srcAmount, dstAmount) && GetIssue(*srcAmount).Issuer == srcAccount {
		strandSource = nil
	}
	strands, strandResult := ToStrands(sandbox, srcAccount, dstAccount, dstAmount, strandSource, paths, addDefaultPath, false, rcOpts.parentCloseTime)
	if strandResult != ter.TesSUCCESS || len(strands) == 0 {
		if strandResult == ter.TesSUCCESS {
			strandResult = ter.TecPATH_DRY
		}
		return RippleCalculateResult{
			ActualIn:  ZeroXRPEitherAmount(),
			ActualOut: ZeroXRPEitherAmount(),
			Result:    strandResult,
		}
	}

	// Create AMMContext for this payment
	// Reference: rippled Flow.cpp line 85: AMMContext ammContext(src, false);
	ammCtx := NewAMMContext(srcAccount, false, sandbox.NumberContext())

	// Configure BookSteps with amendment flags for payments.
	configureBookStepsForPayments(strands, rcOpts.parentCloseTime, rcOpts.fixReducedOffersV2)

	// Initialize AMM liquidity on BookSteps.
	// Reference: rippled BookStep constructor reads AMM SLE and creates AMMLiquidity.
	configureAMMOnBookSteps(sandbox, strands, ammCtx, rcOpts.parentCloseTime,
		rcOpts.fixAMMv1_2)

	// Set multiPath after strands are built
	// Reference: rippled Flow.cpp line 112: ammContext.setMultiPath(strands.size() > 1)
	ammCtx.SetMultiPath(len(strands) > 1)

	// Configure BookSteps with domain ID for permissioned domain payments.
	if rcOpts.domainID != nil {
		setDomainOnBookSteps(strands, rcOpts.domainID)
	}

	// Strand construction can fail before the flow engine inspects the amount.
	// A full-width positive output would be negative in its signed MPT range,
	// so even zero delivered exceeds the request.
	if raw, ok := dstAmount.RawMPTValue(); ok && !raw.Negative && raw.Magnitude > maxMPTokenAmount {
		return RippleCalculateResult{
			ActualIn:  ZeroXRPEitherAmount(),
			ActualOut: ZeroXRPEitherAmount(),
			Result:    ter.TefEXCEPTION,
		}
	}
	outReq := ToEitherAmount(dstAmount)

	var sendMax *EitherAmount
	if srcAmount != nil {
		// Strands already carry the source issue. No representable input
		// can exhaust a positive full-width limit.
		if raw, ok := srcAmount.RawMPTValue(); !ok || raw.Negative || raw.Magnitude <= maxMPTokenAmount {
			sm := ToEitherAmount(*srcAmount)
			sendMax = &sm
		}
	}

	// Calculate limit quality if requested
	var qualityLimit *Quality
	if limitQuality && srcAmount != nil && srcAmount.Signum() > 0 {
		q := Quality{Value: state.GetRateWithNumberContext(dstAmount, *srcAmount, sandbox.NumberContext())}
		qualityLimit = &q
	}

	// Execute flow. This is the payment (RippleCalculate) entry, never offer crossing.
	var flowOpts []FlowOption
	if rcOpts.offersConsidered != nil {
		flowOpts = []FlowOption{withOffersConsidered(rcOpts.offersConsidered)}
	}
	result := Flow(sandbox, strands, outReq, partialPayment, qualityLimit, sendMax, ammCtx, false, flowOpts...)

	// Apply flow sandbox changes back to the main sandbox only on success.
	// rippled's finishFlow (Flow.cpp) applies the flow sandbox solely on
	// tesSUCCESS; on tecPATH_PARTIAL (returned only when partial payment is not
	// allowed) it keeps the result code and discards the sandbox, so no partial
	// liquidity is committed. Applying it here would fold partial offer
	// consumption and grooming into the view for a payment that ultimately
	// fails — a state divergence from rippled.
	if result.Result == ter.TesSUCCESS {
		if result.Sandbox != nil {
			if err := result.Sandbox.Apply(sandbox); err != nil {
				return RippleCalculateResult{
					ActualIn:  ZeroXRPEitherAmount(),
					ActualOut: ZeroXRPEitherAmount(),
					Result:    ter.TefINTERNAL,
				}
			}
		}
	}

	if !result.Out.IsNative && !result.Out.IsMPT {
		result.Out.IOU.Currency = dstAmount.Currency
		result.Out.IOU.Issuer = dstAmount.Issuer
	}

	return RippleCalculateResult{
		ActualIn:        result.In,
		ActualOut:       result.Out,
		RemovableOffers: result.RemovableOffers,
		Sandbox:         sandbox,
		Result:          result.Result,
	}
}

// RippleCalculateOption is a functional option for RippleCalculate
type RippleCalculateOption func(*rippleCalculateOpts)

type rippleCalculateOpts struct {
	parentCloseTime    uint32
	fixReducedOffersV2 bool
	domainID           *[32]byte
	// AMM amendment flags
	fixAMMv1_2    bool
	numberContext *state.NumberContext

	// openLedger mirrors rippled's view.open() (Payment.cpp: rcInput.isLedgerOpen
	// = view().open()). It selects the FAILED_PROCESSING TER variant in the
	// XRP-movement balance guards: tel (open) vs tec (closed).
	openLedger bool

	offersConsidered *uint32

	withoutRippleCalcCatch bool
}

// WithAmendments passes amendment flags and ledger timing to RippleCalculate,
// which configures BookSteps with the appropriate behavior flags.
func WithAmendments(parentCloseTime uint32, fixReducedOffersV2 bool) RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.parentCloseTime = parentCloseTime
		o.fixReducedOffersV2 = fixReducedOffersV2
	}
}

// WithAMMAmendments passes AMM-specific amendment flags to RippleCalculate.
// Reference: rippled BookStep reads these from ctx.view.rules()
func WithAMMAmendments(fixAMMv1_2 bool) RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.fixAMMv1_2 = fixAMMv1_2
	}
}

// WithNumberContext passes the transaction's immutable Number context through
// payment and AMM offer arithmetic.
func WithNumberContext(numberContext state.NumberContext) RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.numberContext = &numberContext
	}
}

// WithOffersConsidered binds an optional diagnostic counter to the flow used by
// RippleCalculate. The counter is untouched when nil.
func WithOffersConsidered(counter *uint32) RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.offersConsidered = counter
	}
}

// WithoutRippleCalcCatch lets flow exceptions reach the engine as tefEXCEPTION,
// like rippled callers of flow() outside RippleCalc.
func WithoutRippleCalcCatch() RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.withoutRippleCalcCatch = true
	}
}

// WithOpenLedger threads the view-openness signal (EngineConfig.IsViewOpen)
// into the flow sandbox. When true, an XRP-movement balance guard that trips
// yields telFAILED_PROCESSING (local hold); when false, tecFAILED_PROCESSING.
// Reference: rippled Payment.cpp: rcInput.isLedgerOpen = view().open().
func WithOpenLedger(open bool) RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.openLedger = open
	}
}

// WithDomainID passes a permissioned domain ID to RippleCalculate, causing the
// flow engine to use domain book directories and filter offers by domain membership.
// Reference: rippled Payment.cpp doApply() passes ctx_.tx[~sfDomainID] to rippleCalculate
func WithDomainID(domainID *[32]byte) RippleCalculateOption {
	return func(o *rippleCalculateOpts) {
		o.domainID = domainID
	}
}

// configureBookStepsForPayments sets amendment flags on BookSteps within payment strands.
// These flags control OfferStream-level behavior during offer iteration.
// Reference: rippled OfferStream reads rules from view_ dynamically;
// the Go code passes them as booleans on each BookStep.
func configureBookStepsForPayments(strands []Strand, parentCloseTime uint32, fixReducedOffersV2 bool) {
	for _, strand := range strands {
		for _, step := range strand {
			if bookStep, ok := step.(*BookStep); ok {
				bookStep.parentCloseTime = parentCloseTime
				bookStep.fixReducedOffersV2 = fixReducedOffersV2
			}
		}
	}
}

// setDomainOnBookSteps sets the domain ID on all BookSteps in the given strands.
// This causes each BookStep to use the domain book directory and filter offers
// by domain membership during iteration.
// Reference: rippled RippleCalc::rippleCalculate passes domain to OfferStream
func setDomainOnBookSteps(strands []Strand, domainID *[32]byte) {
	for _, strand := range strands {
		for _, step := range strand {
			if bookStep, ok := step.(*BookStep); ok {
				bookStep.domainID = domainID
				bookStep.book.DomainID = domainID
			}
		}
	}
}

// configureAMMOnBookSteps initializes AMMLiquidity on each BookStep if an AMM pool
// exists for the book's in/out issues.
// Reference: rippled BookStep constructor lines 103-112
func configureAMMOnBookSteps(
	view *PaymentSandbox,
	strands []Strand,
	ammCtx *AMMContext,
	parentCloseTime uint32,
	fixAMMv1_2 bool,
) {
	for _, strand := range strands {
		for _, step := range strand {
			bookStep, ok := step.(*BookStep)
			if !ok {
				continue
			}
			bookStep.initAMMLiquidity(view, ammCtx, parentCloseTime, fixAMMv1_2)
		}
	}
}
