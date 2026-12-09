package payment

import (
	"bytes"
	"errors"
	"slices"
	"strings"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

// maxOffersToConsume is the per-execution offer-consumption limit.
// Reference: rippled BookStep.cpp kMaxOffersToConsume{1000}.
func maxOffersToConsume() uint32 {
	return 1000
}

// BookStep consumes liquidity from an order book.
// It iterates through offers at the best quality, consuming them until
// the requested amount is satisfied or liquidity is exhausted.
//
// Three variants exist based on in/out currency types:
// - BookStepII: IOU to IOU
// - BookStepIX: IOU to XRP
// - BookStepXI: XRP to IOU
//
// Based on rippled's BookStep implementation.
type BookStep struct {
	// book specifies the order book (in/out issues)
	book Book

	// strandSrc is the source account of the strand
	strandSrc [20]byte

	// strandDst is the destination account of the strand
	strandDst     [20]byte
	strandDeliver Issue

	// prevStep is the previous step (for transfer fee calculation)
	prevStep Step

	// ownerPaysTransferFee indicates if offer owner pays the transfer fee
	ownerPaysTransferFee bool

	// offerCrossing selects the offer-crossing step semantics (mirrors DirectStepI.offerCrossing).
	offerCrossing bool

	// maxOffersToConsume is the limit on offers consumed per execution
	maxOffersToConsume uint32

	// qualityLimit is the worst quality offer that should be consumed.
	// If set, offers with worse quality (higher value) are not crossed.
	// This is used for offer crossing to only cross offers at or better
	// than the taker's quality.
	qualityLimit *Quality

	// crossLimit is the taker's offer-crossing quality threshold. rippled's
	// BookOfferCrossingStep always carries qualityThreshold_ (from ctx.limitQuality)
	// on EVERY crossing step — direct and autobridge legs alike — and uses it in
	// qualityThreshold(lobQuality) to decide the AMM-offer generation threshold,
	// independent of the default-path-gated per-offer quality bound (qualityLimit).
	// Reference: rippled BookOfferCrossingStep::qualityThreshold_ and
	// BookOfferCrossingStep::qualityThreshold().
	crossLimit *Quality

	// parentCloseTime is the parent ledger close time (Ripple epoch seconds)
	// Used to check offer expiration during iteration
	parentCloseTime uint32

	// defaultPath indicates this step is on the default path (not an explicit path).
	// Used for self-cross detection during offer crossing.
	// Reference: rippled BookOfferCrossingStep::defaultPath_
	defaultPath bool

	// fixReducedOffersV2 gates ceil_in_strict vs ceil_in in limitStepIn.
	// When enabled, uses strict rounding (roundUp=false) to prevent order book blocking.
	// Reference: rippled Offer.h TOffer::limitIn() and fixReducedOffersV2 amendment
	fixReducedOffersV2 bool

	// inactive indicates the step is dry (too many offers consumed)
	inactive bool

	// lastTipFullyConsumed records whether the last offer crossed in the current
	// pass was fully consumed, i.e. whether rippled's eachOffer callback returned
	// true for it (so the do-while runs offers.step() again, grooming trailing
	// found-unfunded offers). The full-take branch always returns true; the
	// partial-take branch (demand met mid-offer) returns offer.fully_consumed(),
	// which is false for a still-funded tip — in that case rippled breaks without
	// another offers.step(), so no trailing groom happens.
	// Reference: rippled BookStep.cpp eachOffer lines 1041-1081.
	lastTipFullyConsumed bool

	// lastConsumedTipKey records the key of the last CLOB offer the callback fully
	// consumed in the current pass; lastConsumedTipValid reports whether the field
	// is set. rippled's forEachOffer do-while calls offers.step() after a
	// fully-consumed tip, and BookTip::step deletes that previous tip from the view
	// before advancing (BookTip.cpp:37-41). goXRPL consumes the tip in place —
	// consumeOffer erases it only when its remainder reaches zero — so a funded-cap
	// full take that drains the owner leaves a became-unfunded offer with a
	// non-zero remainder in the book directory. The trailing-offer drain removes it,
	// replicating that delete-on-advance, so the next flow iteration's strand-
	// quality re-sort and book walk both advance past it instead of re-reading its
	// stale (better) quality.
	lastConsumedTipKey   [32]byte
	lastConsumedTipValid bool

	// offersUsed tracks offers consumed in last execution
	offersUsed uint32

	// cache holds results from the last Rev() call
	cache *bookCache

	// maxIn is the MPT MaximumAmount for the book input. A holder-sourced
	// strand must not send more than this through the first book, even when an
	// offer resting on the book asks for more. It is populated lazily from the
	// issuance SLE because BookStep construction does not own a ledger view.
	maxIn *int64

	// domainID is set for permissioned domain payments.
	// When set, offers are fetched from the domain book directory, and each
	// offer is checked for domain membership before being consumed.
	// Reference: rippled PermissionedDEXHelpers.cpp offerInDomain()
	domainID *[32]byte

	// ammLiquidity provides synthetic AMM offers for this book.
	// Initialized in configureAMMOnBookSteps if an AMM pool exists for the book.
	// Reference: rippled BookStep::ammLiquidity_
	ammLiquidity *AMMLiquidity

	// Per-strand removals survive reverse/forward resets within a liquidity pass.
	permRm       map[[32]byte]bool
	ranked       bool
	removalsSeen uint32
}

// recordPermRm marks an offer key as an unconditional ("perm") removal — the
// rippled FlowOfferStream::permToRemove semantics. Lazily allocates the set.
func (s *BookStep) recordPermRm(key [32]byte) {
	if s.permRm == nil {
		s.permRm = make(map[[32]byte]bool)
	}
	s.permRm[key] = true
	s.removalsSeen++
}

// PermRemovals returns the offers this BookStep removed unconditionally during
// its reverse/forward walks (self-cross, auth, expiry, domain). The strand
// executor restores these into ofrsToRm after a limiting-step reset so they are
// never discarded as spurious over-walk removals.
func (s *BookStep) PermRemovals() map[[32]byte]bool {
	return s.permRm
}

// bookCache holds cached values from the reverse pass
type bookCache struct {
	in  EitherAmount
	out EitherAmount
}

// amountMultiset accumulates the per-offer step amounts a BookStep consumes and
// returns their sum in ascending magnitude order. It mirrors rippled's
// boost::container::flat_multiset<TIn>/<TOut> in BookStep::revImp/fwdImp, whose
// sum() helper folds the elements via std::accumulate over the sorted range
// (BookStep.cpp:1002-1010). Because each STAmount add re-canonicalizes the
// running total to a 16-significant-digit mantissa, the order in which the
// per-offer amounts are added changes the final 1-ULP rounding: summing
// smallest-first (rippled) can land on a different last digit than summing in
// consumption order. Recomputing the total as the ascending sum on every take
// reproduces rippled's result exactly.
type amountMultiset struct {
	elems []EitherAmount
}

// insert adds an amount to the multiset, keeping the slice sorted ascending so a
// later sum() folds smallest-first. Duplicates are retained (multiset).
func (m *amountMultiset) insert(a EitherAmount) {
	i := 0
	for i < len(m.elems) && m.elems[i].Compare(a) < 0 {
		i++
	}
	m.elems = append(m.elems, EitherAmount{})
	copy(m.elems[i+1:], m.elems[i:])
	m.elems[i] = a
}

// erase removes one element equal to a, mirroring rippled's
// savedOuts.erase(lastOut) (which erases the single iterator returned by the
// matching insert). A no-op when no element matches.
func (m *amountMultiset) erase(a EitherAmount) {
	for i := range m.elems {
		if m.elems[i].Compare(a) == 0 {
			m.elems = append(m.elems[:i], m.elems[i+1:]...)
			return
		}
	}
}

// sum folds the elements smallest-first, matching rippled's
// std::accumulate(begin()+1, end(), *begin()) over the sorted flat_multiset.
// zero is returned for an empty set (the currency-tagged zero the caller wants).
func (m *amountMultiset) sum(
	zero EitherAmount,
	numberContext state.NumberContext,
) EitherAmount {
	if len(m.elems) == 0 {
		return zero
	}
	total := m.elems[0]
	for _, e := range m.elems[1:] {
		total = total.AddWithNumberContext(e, numberContext)
	}
	return total
}

func (m amountMultiset) clone() amountMultiset {
	return amountMultiset{elems: slices.Clone(m.elems)}
}

func isAmountOverflowPanic(value any) bool {
	message, ok := value.(string)
	if !ok {
		err, isError := value.(error)
		if !isError {
			return false
		}
		message = err.Error()
	}
	message = strings.ToLower(message)
	return strings.Contains(message, "overflow") || strings.Contains(message, "out of range")
}

func catchesMPTOverflow(sb *PaymentSandbox, book Book) bool {
	if sb == nil || (!book.In.IsMPT && !book.Out.IsMPT) {
		return false
	}
	rules := sb.Rules()
	return rules != nil && rules.MPTokensV2Enabled()
}

// tryMPTGross returns the owner charge for an offer output. MPT amounts are
// integral, so output transfer fees round up and can overflow an int64 even
// when the offer itself is representable. The caller treats that case as an
// unfundable offer and clips it to the owner's available funds.
func tryMPTGross(amount EitherAmount, rate uint32, ctx state.NumberContext) (EitherAmount, bool) {
	if !amount.IsMPT {
		return MulRatioWithNumberContext(amount, rate, QualityOne, false, ctx), true
	}
	value, ok := state.TryMPTMulRatio(amount.MPT, rate, QualityOne, true)
	if !ok {
		return amount, false
	}
	return NewMPTEitherAmount(value, amount.MPTID), true
}

// NewBookStep creates a new BookStep for order book consumption
func NewBookStep(inIssue, outIssue Issue, strandSrc, strandDst [20]byte, prevStep Step, ownerPaysTransferFee bool) *BookStep {
	return &BookStep{
		book: Book{
			In:  inIssue,
			Out: outIssue,
		},
		strandSrc:            strandSrc,
		strandDst:            strandDst,
		strandDeliver:        outIssue,
		prevStep:             prevStep,
		ownerPaysTransferFee: ownerPaysTransferFee,
		maxOffersToConsume:   maxOffersToConsume(),
		qualityLimit:         nil,
		inactive:             false,
		offersUsed:           0,
		cache:                nil,
	}
}

// offerExec carries the post-prologue values forEachOffer hands to a direction
// callback: the offer amounts after the funding cap, the adjusted step amounts,
// and the offer identity. Mirrors the arguments rippled's forEachOffer passes to
// its callback (BookStep.cpp:833-834).
type offerExec struct {
	ofrIn, ofrOut     EitherAmount
	stpIn, stpOut     EitherAmount
	ownerGives        EitherAmount
	offerQuality      Quality
	ofrTrIn, ofrTrOut uint32
	isAMM             bool
	inLimited         bool
	ammOffer          *AMMOffer
	clobOffer         *state.LedgerOffer
}

func (s *BookStep) ensureMPTInputMaximum(view *PaymentSandbox) {
	if s.maxIn != nil || !s.book.In.IsMPT {
		return
	}
	issuance, _, result := mptutil.ReadIssuance(view, s.book.In.MPTID)
	if result != ter.TesSUCCESS {
		return
	}
	maximum := int64(mptutil.MaximumAmount(issuance))
	s.maxIn = &maximum
}

func (s *BookStep) limitOfferInput(
	sb *PaymentSandbox,
	amtIn, amtOut, stepIn, stepOut, ownerGives *EitherAmount,
	trIn, trOut uint32,
	limit EitherAmount,
	isAMM bool,
	ammOffer *AMMOffer,
	offer *state.LedgerOffer,
) {
	if stepIn.Compare(limit) <= 0 {
		return
	}
	*stepIn = limit
	inLimit := MulRatioWithNumberContext(limit, QualityOne, trIn, false, sb.NumberContext())
	if isAMM {
		*amtIn, *amtOut = ammOffer.LimitIn(
			*amtIn, *amtOut, inLimit, false, s.fixReducedOffersV2,
		)
	} else if s.fixReducedOffersV2 {
		*amtIn, *amtOut = s.offerQuality(offer).CeilInStrictWithNumberContext(
			*amtIn, *amtOut, inLimit, false, sb.NumberContext(),
		)
	} else {
		*amtIn, *amtOut = s.offerQuality(offer).CeilInWithNumberContext(
			*amtIn, *amtOut, inLimit, sb.NumberContext(),
		)
	}
	*stepOut = *amtOut
	*ownerGives = MulRatioWithNumberContext(
		*amtOut, trOut, QualityOne, s.book.Out.IsMPT, sb.NumberContext(),
	)
}

// tryConsumeOffer converts an amount overflow while applying an offer into
// the same strand failure rippled uses under MPTokensV2. Arithmetic performed
// before the consume remains handled by forEachOffer, where the offer can be
// removed safely; consumeOffer has already started ledger transfers and must
// instead abort the strand atomically.
func (s *BookStep) tryConsumeOffer(
	sb *PaymentSandbox,
	e offerExec,
	consumedInGross, consumedInNet, consumedOut, ownerGives EitherAmount,
) {
	defer func() {
		if recovered := recover(); recovered != nil {
			rules := sb.Rules()
			if !isAmountOverflowPanic(recovered) || rules == nil || !rules.MPTokensV2Enabled() {
				panic(recovered)
			}
			throwFlowError(ter.TecINTERNAL)
		}
	}()

	var err error
	if e.isAMM {
		err = s.consumeAMMOffer(sb, e.ammOffer, consumedInGross, consumedInNet, consumedOut, ownerGives)
	} else {
		err = s.consumeOffer(sb, e.clobOffer, consumedInGross, consumedInNet, consumedOut, ownerGives)
	}
	if err != nil {
		throwConsumeFailure(err)
	}
}

// forEachOffer runs the shared order-book iteration skeleton: it walks CLOB
// offers at the best quality level (interleaving the synthetic AMM offer), runs
// the common per-offer prologue (quality tracking, self-cross removal, auth and
// quality-limit checks, transfer-rate adjustment and the funding cap), then
// hands the resulting amounts to the direction-specific callback.
//
// remainingZero reports whether the direction's remaining amount is exhausted
// (it stops the iteration); callback decides full vs partial take, consumes the
// offer and updates the direction's accumulators. callback returns false to stop
// iteration (e.g. quality level changed via the threshold check).
//
// Reference: rippled BookStep.cpp forEachOffer lines 717-873 (the C++ version
// takes a single per-direction Callback; revImp/fwdImp supply it).
func (s *BookStep) forEachOffer(
	sb *PaymentSandbox,
	afView *PaymentSandbox,
	ofrsToRm map[[32]byte]bool,
	trIn, trOut uint32,
	remainingZero func() bool,
	callback func(offerExec) bool,
) {
	visited := make(map[[32]byte]bool)
	cursor := bookOfferCursor{root: s.bookBaseKey()}

	// Track the current quality level — forEachOffer processes one quality at a
	// time. Reference: rippled BookStep.cpp forEachOffer lines 751-754:
	//   if (!ofrQ) ofrQ = offer.quality();
	//   else if (*ofrQ != offer.quality()) return false;
	initialRemovals := s.removalsSeen
	var rankedQuality *Quality
	var currentQuality *Quality
	offerAttempted := false

	// At any payment engine iteration the AMM offer can be consumed only once.
	ammProcessed := false
	s.ensureMPTInputMaximum(sb)

	// execOffer runs the shared prologue for a single offer (CLOB or AMM) and
	// then defers the take/consume decision to the direction callback. Returns
	// false to stop iteration. Reference: BookStep.cpp forEachOffer lines 748-835.
	execOffer := func(ofrIn, ofrOut EitherAmount, offerQuality Quality,
		ofrTrIn, ofrTrOut uint32, isAMM bool,
		ammOffer *AMMOffer, clobOffer *state.LedgerOffer, clobKey [32]byte,
	) (result bool) {
		callbackEntered := false
		defer func() {
			if recovered := recover(); recovered != nil {
				if !isAmountOverflowPanic(recovered) {
					panic(recovered)
				}
				rules := sb.Rules()
				if rules == nil || (!rules.MPTokensV2Enabled() &&
					(callbackEntered || !rules.Enabled(amendment.FeatureFixCleanup3_5_0))) {
					panic(recovered)
				}
				// An AMM offer has no key: it is stepped over, not removed.
				if !isAMM {
					if ofrsToRm != nil {
						ofrsToRm[clobKey] = true
					}
					s.recordPermRm(clobKey)
				}
				if !offerAttempted {
					currentQuality = nil
				}
				result = true
			}
		}()

		// Quality tracking
		if currentQuality == nil {
			currentQuality = &offerQuality
			if rankedQuality == nil {
				rankedQuality = &offerQuality
			}
		} else if currentQuality.Value != offerQuality.Value {
			return false
		}

		var offerOwner [20]byte
		if isAMM {
			offerOwner = ammOffer.Owner()
		} else {
			var err error
			offerOwner, err = state.DecodeAccountID(clobOffer.Account)
			if err != nil {
				return true
			}
		}
		// Self-cross detection (CLOB only, default path only)
		if !isAMM && s.defaultPath && s.qualityLimit != nil {
			if !offerQuality.WorseThan(*s.qualityLimit) &&
				s.strandSrc == offerOwner && s.strandDst == offerOwner {
				ofrsToRm[clobKey] = true
				s.recordPermRm(clobKey)
				if !offerAttempted {
					currentQuality = nil
				}
				return true
			}
		}

		mayHold, err := s.offerOwnerMayHoldIn(sb, afView, offerOwner)
		if err != nil {
			throwConsumeFailure(err)
		}
		if !mayHold {
			if !isAMM {
				ofrsToRm[clobKey] = true
				s.recordPermRm(clobKey)
			}
			if !offerAttempted {
				currentQuality = nil
			}
			return true
		}

		// Quality limit check
		if s.qualityLimit != nil && offerQuality.WorseThan(*s.qualityLimit) {
			return false
		}

		// AMM offers use adjustRates to waive output transfer fee
		if isAMM {
			ofrTrIn, ofrTrOut = ammOffer.AdjustRates(ofrTrIn, ofrTrOut)
		}

		// A holder-sourced first book must not send more than the input MPT's
		// MaximumAmount through the issuer. Cap the offer input before applying
		// the transfer fee so grossing up a bid cannot bypass the cap.
		capInMPT := s.prevStep != nil && s.maxIn != nil && s.book.In.IsMPT && offerOwner != s.book.In.Issuer
		amtIn := func(amount EitherAmount) EitherAmount {
			if capInMPT && amount.MPT > *s.maxIn {
				return NewMPTEitherAmount(*s.maxIn, amount.MPTID)
			}
			return amount
		}

		stpIn := MulRatioWithNumberContext(amtIn(ofrIn), ofrTrIn, QualityOne, true, sb.NumberContext())
		stpOut := ofrOut
		ownerGives, grossOutOK := tryMPTGross(ofrOut, ofrTrOut, sb.NumberContext())

		// Funding cap. An IOU issuer has unlimited funds; all other offers use
		// the owner's actual balance. An MPT gross-up overflow is treated as an
		// unfundable offer and enters the same clipping path.
		// Reference: rippled OfferStream reads ownerFunds from view_ (sb),
		// which is the execution sandbox, so consumed balances are visible.
		funds := ownerGives
		if !isAMM {
			funded, err := s.getOfferFundedAmount(sb, clobOffer)
			if err != nil {
				throwConsumeFailure(err)
			}
			funds = funded
			offerGets := s.offerTakerGets(clobOffer)
			offerIssuer := [20]byte{}
			if !offerGets.IsNative {
				if offerGets.IsMPT {
					offerIssuer = mptIssuer(offerGets.MPTID)
				} else if decoded, decodeErr := state.DecodeAccountID(offerGets.IOU.Issuer); decodeErr == nil {
					offerIssuer = decoded
				}
			}
			isFundedByIssuer := !offerGets.IsNative && !offerGets.IsMPT && offerOwner == offerIssuer
			if isFundedByIssuer {
				funds = ownerGives
			}
		}
		if !grossOutOK || funds.Compare(ownerGives) < 0 {
			ownerGives = funds
			stpOut = MulRatioWithNumberContext(ownerGives, QualityOne, ofrTrOut, false, sb.NumberContext())
			ofrIn, ofrOut = offerQuality.CeilOutStrictWithNumberContext(ofrIn, ofrOut, stpOut, false, sb.NumberContext())
			stpIn = MulRatioWithNumberContext(amtIn(ofrIn), ofrTrIn, QualityOne, true, sb.NumberContext())

			// OfferStream cannot see the transfer fee, so a fee clip can produce
			// a zero step amount or zero offer input. Under MPTokensV2 remove it,
			// preserving a working-only deletion when this pass already changed
			// the owner's funds so a later strand reset can restore the offer.
			rules := sb.Rules()
			if rules != nil && rules.MPTokensV2Enabled() && (stpOut.IsZero() || ofrIn.IsZero()) && !isAMM {
				fundsBefore, fundsErr := s.getOfferFundedAmount(afView, clobOffer)
				if fundsErr != nil {
					throwConsumeFailure(fundsErr)
				}
				if fundsBefore.Compare(funds) == 0 {
					ofrsToRm[clobKey] = true
					s.recordPermRm(clobKey)
				}
				if err := s.deleteOffer(sb, clobOffer, offerOwner); err != nil {
					throwOfferCleanupFailure(err)
				}
				if !offerAttempted {
					currentQuality = nil
				}
				return true
			}
			// For MPT output, charge the rounded-up fee for the clipped output.
			if s.book.Out.IsMPT {
				ownerGives = MulRatioWithNumberContext(stpOut, ofrTrOut, QualityOne, true, sb.NumberContext())
			}
		}

		inLimited := false
		if s.book.In.IsMPT && s.prevStep == nil && offerOwner != s.book.In.Issuer {
			available, result := mptutil.IssuerFundsToSelfIssue(sb, s.book.In.MPTID)
			if result == ter.TesSUCCESS {
				if available <= 0 {
					return false
				}
				limit := NewMPTEitherAmount(available, s.book.In.MPTID)
				if stpIn.Compare(limit) > 0 {
					inLimited = true
					s.limitOfferInput(
						sb, &ofrIn, &ofrOut, &stpIn, &stpOut, &ownerGives,
						ofrTrIn, ofrTrOut, limit, isAMM, ammOffer, clobOffer,
					)
				}
			}
		}
		if s.book.In.IsMPT && s.prevStep != nil && s.maxIn != nil && offerOwner != s.book.In.Issuer && ofrIn.MPT > *s.maxIn {
			inLimited = true
			limit := NewMPTEitherAmount(*s.maxIn, s.book.In.MPTID)
			if isAMM {
				ofrIn, ofrOut = ammOffer.LimitIn(ofrIn, ofrOut, limit, false, s.fixReducedOffersV2)
			} else if s.fixReducedOffersV2 {
				ofrIn, ofrOut = offerQuality.CeilInStrictWithNumberContext(
					ofrIn, ofrOut, limit, false, sb.NumberContext(),
				)
			} else {
				ofrIn, ofrOut = offerQuality.CeilInWithNumberContext(
					ofrIn, ofrOut, limit, sb.NumberContext(),
				)
			}
			stpIn = MulRatioWithNumberContext(limit, ofrTrIn, QualityOne, true, sb.NumberContext())
			stpOut = ofrOut
			ownerGives = MulRatioWithNumberContext(
				ofrOut, ofrTrOut, QualityOne, s.book.Out.IsMPT, sb.NumberContext(),
			)
		}

		if s.ranked && rankedQuality.Value != offerQuality.Value && s.removalsSeen != initialRemovals {
			return false
		}
		offerAttempted = true
		callbackEntered = true
		res := callback(offerExec{
			ofrIn:        ofrIn,
			ofrOut:       ofrOut,
			stpIn:        stpIn,
			stpOut:       stpOut,
			ownerGives:   ownerGives,
			offerQuality: offerQuality,
			ofrTrIn:      ofrTrIn,
			ofrTrOut:     ofrTrOut,
			isAMM:        isAMM,
			inLimited:    inLimited,
			ammOffer:     ammOffer,
			clobOffer:    clobOffer,
		})
		// Track the CLOB offer the callback just fully consumed so the trailing
		// drain can replicate BookTip::step's delete-on-advance for a became-
		// unfunded full take whose remainder consumeOffer left in the book.
		if !isAMM {
			if s.lastTipFullyConsumed {
				s.lastConsumedTipKey = clobKey
				s.lastConsumedTipValid = true
			} else {
				s.lastConsumedTipValid = false
			}
		}
		return res
	}

	// tryAMM attempts to process an AMM offer with an optional CLOB quality
	// threshold. Reference: rippled BookStep.cpp forEachOffer lines 838-853.
	tryAMM := func(lobQuality *Quality) bool {
		if ammProcessed || s.ammLiquidity == nil {
			return true
		}
		// AMM doesn't support domain yet
		if s.domainID != nil {
			return true
		}
		// For offer crossing, generate the AMM offer against the LOB tip quality
		// or nil — passing nil when the taker's quality limit is better than the
		// LOB tip lets the AMM produce its maximum offer instead of being capped
		// to the lower-quality LOB tier (which would block an otherwise crossable
		// AMM). Reference: rippled BookStep.cpp tryAMM lines 845-851.
		qualityThreshold := lobQuality
		if lobQuality != nil {
			qualityThreshold = s.tipQualityThreshold(*lobQuality)
		}
		ammOffer := s.getAMMOffer(sb, qualityThreshold)
		if ammOffer == nil {
			return true
		}
		ammProcessed = true
		ofrIn := toEitherAmt(ammOffer.AmountIn())
		ofrOut := toEitherAmt(ammOffer.AmountOut())
		offerQ := ammOffer.Quality()
		return execOffer(ofrIn, ofrOut, offerQ, trIn, trOut, true,
			ammOffer, nil, [32]byte{})
	}

	// Main CLOB iteration with AMM interleaving.
	// Reference: rippled BookStep.cpp forEachOffer lines 855-873.
	firstCLOB := true
	// consumed tracks whether any offer has been crossed in this pass. Before the
	// first cross the walk is bounded by the taker's quality limit; after a cross
	// rippled's do-while keeps stepping, removing offers the cross left unfunded,
	// until the next funded tip fails the quality threshold. The bound never stops
	// the walk at a found-unfunded offer — only at a funded (crossable) one — so a
	// reserve-locked own offer at a beyond-limit tip is still removed.
	// rippled's do-while: `do { if(!execOffer(tip)) break; } while(step())`. The
	// loop is NOT bounded by remaining-amount at the top; instead each step()
	// (getNextOfferSkipVisited) grooms the unfunded/became/tiny run it advances
	// over, and the callback returns false once the demand is met (remainingZero
	// at entry) or a partial fill leaves a still-funded tip. So after the take
	// that meets demand, the loop runs one more getNextOfferSkipVisited — which
	// grooms the trailing run in the SAME (committed) pass — before the next
	// callback returns false and breaks. Reference: BookStep.cpp:855-865.
	consumed := false
	for s.offersUsed < s.maxOffersToConsume {
		offer, offerKey, err := s.getNextOfferSkipVisited(sb, afView, ofrsToRm, visited, !consumed, &cursor)
		if err != nil {
			var cleanupErr *offerCleanupError
			if errors.As(err, &cleanupErr) {
				throwOfferCleanupFailure(cleanupErr)
			}
			throwConsumeFailure(err)
		}
		if offer == nil {
			break
		}

		// getNextOfferSkipVisited applied the single funded/groom rule as it
		// stepped onto this offer (deep-frozen, zero-amount, found/became unfunded
		// or tiny — rippled's OfferStream::step), so every offer it yields is
		// funded and crossable, or the taker's own offer that execOffer's
		// self-cross check removes. No funded check is repeated here.

		// On the first funded CLOB offer, try the AMM with the LOB quality.
		if firstCLOB {
			firstCLOB = false
			lobQ := s.offerQuality(offer)
			if s.ranked && s.removalsSeen != initialRemovals && cursor.rawTip != nil && lobQ.Value != cursor.rawTip.Value {
				tryAMM(cursor.rawTip)
				break
			}
			if !tryAMM(&lobQ) {
				break
			}
			// If the AMM (sized up to the LOB quality) already satisfied the
			// remaining output, stop before crossing the CLOB tip — rippled's
			// forEachOffer ends at remainingOut==0 and never reaches the next offer,
			// so the tip must not be touched by a zero cross.
			//
			// The self-crossed run behind a demand-satisfying AMM is NOT drained
			// here: when the AMM offer's quality differs from the LOB tip (the
			// changeSpotPriceQuality case), rippled's do-while breaks on the
			// same-quality gate (ofrQ != offer.quality()) BEFORE limitSelfCrossQuality
			// runs, so rippled leaves the self-cross too — removing it only on a later
			// flow iteration whose AMM offer is suppressed (spot-price gate) and whose
			// quality then matches. goXRPL's main loop reproduces that gate and removes
			// the self-cross on that later iteration as well (verified against rippled
			// testDirectToDirectPath, AMM B=320.02 with cam's offer1 removed). Draining
			// the self-cross here unconditionally would instead break the gate and let
			// the next iteration re-consume the AMM unbounded by any LOB tip, draining
			// the pool past the taker's limit (B=309) — a divergence, not a fix.
			// Reference: rippled BookStep.cpp forEachOffer do-while 855-863.
			if remainingZero() {
				break
			}
		}

		offerOwner, _ := state.DecodeAccountID(offer.Account)
		ofrTrIn := s.getOfrInRate(offerOwner, trIn)
		ofrTrOut := s.getOfrOutRate(offerOwner, trOut)
		ofrIn := s.offerTakerPays(offer)
		ofrOut := s.offerTakerGets(offer)
		offerQ := s.offerQuality(offer)
		if !execOffer(ofrIn, ofrOut, offerQ, ofrTrIn, ofrTrOut, false,
			nil, offer, offerKey) {
			break
		}
		consumed = true

		// BookTip::step erases a skipped tip from the working view before
		// advancing, even when it was self-crossed/unauthorized rather than
		// consumed. Keep the permanent-removal set for discarded strands, but
		// do not defer this working-view deletion to Flow's sorted cleanup:
		// offer-key order can differ from book order, changing adjacent deleted
		// owner pages' link metadata (testnet ledger 21481628). This write stays
		// in sb, so a reverse/forward reset discards it with the attempted pass.
		if ofrsToRm[offerKey] {
			if err := DeleteOfferAtomically(sb, offerKey); err != nil {
				throwOfferCleanupFailure(err)
			}
		}

		// Per-advance became-unfunded deletion. rippled's forEachOffer do-while
		// runs offers.step() after execOffer returns true (the requested amount is
		// not yet satisfied and the walk continues); that step()'s BookTip::step
		// first deletes the just-consumed tip from the view (offerDelete of
		// m_entry) before advancing to the next offer (BookTip.cpp:35-42). goXRPL's
		// consumeOffer only erases a tip whose remainder reached zero, so a
		// funded-cap full take — where the owner's funds, not the demand, bounded
		// the consume — is left in the book with a non-zero remainder backed by
		// zero owner funds (a became-unfunded tip). Delete it here, as the walk
		// advances past it, so a later tip or the AMM satisfying the demand does
		// not leave it stale in the book (its better quality would otherwise be
		// re-read on the next pass/iteration). The trailing-drain block below only
		// fires when the LAST crossed tip is the fully-consumed one
		// (lastTipFullyConsumed && remainingZero), so it misses an earlier
		// funded-cap tip when the demand is met by a subsequent offer or the AMM. A
		// tip that exactly meets demand breaks above (execOffer returned false) and
		// is not reached here, matching rippled's do-while break-without-step.
		// removeConsumedTipIfUnfunded only deletes when the owner is now drained
		// (funded amount zero) and writes straight into sb, so a limiting-step
		// reset rolls it back with the rest of an over-extended pass (issue #1029)
		// and the re-executed final pass re-derives it.
		if s.lastConsumedTipValid {
			if err := s.removeConsumedTipIfUnfunded(sb); err != nil {
				throwConsumeFailure(err)
			}
		}
	}

	// The bounded walk yielded no crossable tip. Either the book is empty, or its
	// only funded offers sit beyond the taker's quality limit and the walk stopped
	// before crossing any. rippled still seeds the AMM with the raw book tip's
	// quality in the latter case (offers.step() is unbounded by the limit; only
	// the cross is gated), which lets a low-quality LOB tip block an AMM that
	// would otherwise produce its maximum offer. Probe the raw funded tip and seed
	// the AMM with it; fall back to nil only when the book truly has no crossable
	// offer.
	if firstCLOB {
		quality := cursor.rawTip
		var err error
		if !s.ranked || s.removalsSeen == initialRemovals {
			quality, err = s.firstCrossableTipQuality(sb, ofrsToRm, visited)
		}
		if err != nil {
			throwConsumeFailure(err)
		}
		tryAMM(quality)
	}
}

// removeConsumedTipIfUnfunded deletes the just-fully-consumed CLOB tip from the
// working sandbox when its funding cap drained the owner and consumeOffer left a
// non-zero remainder in the book. This replicates rippled's BookTip::step, which
// offerDeletes the previous tip from the view when the forEachOffer do-while
// steps past a fully-consumed offer (BookTip.cpp:37-41). consumeOffer already
// erases a tip whose remainder reached zero, so this only fires for a funded-cap
// full take: in that case stpAmt.out is sourced from the owner's funds, so the
// owner is drained and the remaining offer is became-unfunded. The delete goes
// straight into the working sandbox (the same erase path consumeOffer uses for a
// zero-remainder tip, and the same view offerDelete BookTip::step uses), so it
// rides the sandbox's reset/apply lifecycle: a limiting-step reset rolls it back
// with the rest of an over-extended pass, and the re-executed final pass re-runs
// it. Reference: rippled BookTip.cpp:37-41 (offerDelete of m_entry on view_).
func (s *BookStep) removeConsumedTipIfUnfunded(sb *PaymentSandbox) error {
	key := s.lastConsumedTipKey
	offerData, err := sb.Read(keylet.Keylet{Key: key})
	if err != nil || offerData == nil {
		return nil
	}
	offer, err := state.ParseLedgerOffer(offerData)
	if err != nil {
		return nil
	}
	funds, err := s.getOfferFundedAmount(sb, offer)
	if err != nil {
		return err
	}
	if !funds.IsZero() {
		return nil
	}
	owner, err := state.DecodeAccountID(offer.Account)
	if err != nil {
		return nil
	}
	_ = s.deleteOffer(sb, offer, owner)
	return nil
}

// prevStepDebtDir returns the previous step's debt direction for the given
// strand direction, defaulting to DebtDirectionIssues when this BookStep is the
// first step in the strand (the strand source IS the issuer of the input
// currency), so no transfer fee is charged on the input side.
// Reference: rippled BookStep.cpp revImp lines 1085-1089 / fwdImp lines 1256-1260.
func (s *BookStep) prevStepDebtDir(sb *PaymentSandbox, dir StrandDirection) DebtDirection {
	if s.prevStep != nil {
		return s.prevStep.DebtDirection(sb, dir)
	}
	return DebtDirectionIssues
}

// markInactiveIfOffersExhausted marks the strand inactive when it hit the
// per-execution offer-consumption limit, so it is not consulted further.
// Shared by the tail of Rev and Fwd.
// Reference: rippled BookStep.cpp:1081,1243 (inactive_ = true).
func (s *BookStep) markInactiveIfOffersExhausted() {
	if s.offersUsed >= s.maxOffersToConsume {
		s.inactive = true
	}
}

// Rev calculates the input needed to produce the requested output
// by consuming offers from the order book.
// Matches rippled's BookStep::revImp() + forEachOffer() flow.
// Reference: BookStep.cpp lines 1014-1131 (revImp) + 717-873 (forEachOffer)
func (s *BookStep) Rev(
	sb *PaymentSandbox,
	afView *PaymentSandbox,
	ofrsToRm map[[32]byte]bool,
	out EitherAmount,
) (EitherAmount, EitherAmount) {
	s.cache = nil
	s.offersUsed = 0
	s.lastTipFullyConsumed = false
	s.lastConsumedTipValid = false
	s.maxOffersToConsume = maxOffersToConsume()

	trIn := s.transferRateIn(sb, s.prevStepDebtDir(sb, StrandDirectionReverse))
	trOut := s.transferRateOut(sb)

	totalIn, totalOut := s.zeroIn(), s.zeroOut()
	remainingOut := out

	// savedIns/savedOuts accumulate the per-offer step amounts and are summed
	// smallest-first, matching rippled's flat_multiset<TIn>/<TOut> + sum() in
	// revImp (BookStep.cpp:1026-1072). Re-summing in ascending order on each take
	// reproduces rippled's 16-digit intermediate rounding, which differs from a
	// running consumption-order accumulation.
	var savedIns, savedOuts amountMultiset

	// revImp callback: decide full vs partial take, consume, and update accumulators.
	// Reference: rippled BookStep.cpp revImp callback lines 1056-1083.
	revCallback := func(e offerExec) bool {
		// rippled eachOffer: if (remainingOut <= 0) return false — demand already
		// met, so the do-while breaks (the prior take's step already groomed the run).
		if !remainingOut.IsPositive() {
			return false
		}
		if e.stpOut.Compare(remainingOut) <= 0 {
			// Full take
			// Stage both accumulation sets until the offer is consumed.
			savedInsAdj := savedIns.clone()
			savedOutsAdj := savedOuts.clone()
			savedInsAdj.insert(e.stpIn)
			savedOutsAdj.insert(e.stpOut)
			totalInAdj := savedInsAdj.sum(s.zeroIn(), sb.NumberContext())
			totalOutAdj := savedOutsAdj.sum(s.zeroOut(), sb.NumberContext())
			remainingOutAdj := out.SubWithNumberContext(totalOutAdj, sb.NumberContext())

			s.tryConsumeOffer(sb, e, e.stpIn, e.ofrIn, e.stpOut, e.ownerGives)
			savedIns = savedInsAdj
			savedOuts = savedOutsAdj
			totalIn = totalInAdj
			totalOut = totalOutAdj
			remainingOut = remainingOutAdj
			// An input-limited offer still has a funded remainder and cannot be
			// crossed again in this step. Otherwise the full take advances once so
			// the next offer can be groomed, matching rippled's do-while.
			s.lastTipFullyConsumed = !e.inLimited
		} else {
			// Partial take: limitStepOut
			stpAdjOut := remainingOut
			var ofrAdjIn, ofrAdjOut EitherAmount
			if e.isAMM {
				ofrAdjIn, ofrAdjOut = e.ammOffer.LimitOut(e.ofrIn, e.ofrOut, stpAdjOut, true)
			} else {
				ofrAdjIn, ofrAdjOut = e.offerQuality.CeilOutStrictWithNumberContext(e.ofrIn, e.ofrOut, stpAdjOut, true, sb.NumberContext())
			}
			stpAdjIn := MulRatioWithNumberContext(ofrAdjIn, e.ofrTrIn, QualityOne, true, sb.NumberContext())
			ownerGivesAdj := MulRatioWithNumberContext(stpAdjOut, e.ofrTrOut, QualityOne, s.book.Out.IsMPT, sb.NumberContext())
			_ = ofrAdjOut

			// rippled inserts stpAdjAmt.in into savedIns and sets result.in =
			// sum(savedIns); result.out = out (BookStep.cpp:1069-1072).
			savedInsAdj := savedIns.clone()
			savedOutsAdj := savedOuts.clone()
			savedInsAdj.insert(stpAdjIn)
			totalInAdj := savedInsAdj.sum(s.zeroIn(), sb.NumberContext())
			totalOutAdj := out

			s.tryConsumeOffer(sb, e, stpAdjIn, ofrAdjIn, stpAdjOut, ownerGivesAdj)
			savedIns = savedInsAdj
			savedOuts = savedOutsAdj
			totalIn = totalInAdj
			totalOut = totalOutAdj
			remainingOut = s.zeroOut()
			// Demand met mid-offer: rippled returns offer.fully_consumed() here. A
			// still-funded partially-filled tip is NOT fully consumed, so the
			// do-while breaks without another offers.step() and trailing offers are
			// never groomed.
			s.lastTipFullyConsumed = s.tipFullyConsumed(e)
		}

		// rippled eachOffer return: a full take always returns true ("even if the
		// payment is satisfied, we need to consume the offer"), so the do-while
		// steps once more and grooms the trailing run; a partial fill returns
		// offer.fully_consumed(). lastTipFullyConsumed carries exactly that value.
		return s.lastTipFullyConsumed
	}

	s.forEachOffer(sb, afView, ofrsToRm, trIn, trOut,
		func() bool { return !remainingOut.IsPositive() }, revCallback)

	s.markInactiveIfOffersExhausted()

	// Summing the step amounts at 16 digits can overshoot the request, leaving
	// remainingOut negative; the step then delivers nothing. A zero remainder
	// with a different total is a normalization artifact and delivers out.
	if remainingOut.IsNegative() {
		totalIn, totalOut = s.zeroIn(), s.zeroOut()
	} else if remainingOut.IsZero() {
		totalOut = out
	}

	s.cache = &bookCache{
		in:  totalIn,
		out: totalOut,
	}

	return totalIn, totalOut
}

// Fwd executes the step with the given input.
// Matches rippled's BookStep::fwdImp() + forEachOffer() flow.
// Reference: BookStep.cpp lines 1133-1299 (fwdImp) + 717-873 (forEachOffer)
func (s *BookStep) Fwd(
	sb *PaymentSandbox,
	afView *PaymentSandbox,
	ofrsToRm map[[32]byte]bool,
	in EitherAmount,
) (EitherAmount, EitherAmount) {
	prevCache := s.cache
	s.cache = nil
	s.offersUsed = 0
	s.lastTipFullyConsumed = false
	s.lastConsumedTipValid = false
	s.maxOffersToConsume = maxOffersToConsume()

	trIn := s.transferRateIn(sb, s.prevStepDebtDir(sb, StrandDirectionForward))
	trOut := s.transferRateOut(sb)

	totalIn, totalOut := s.zeroIn(), s.zeroOut()
	remainingIn := in

	// savedIns/savedOuts accumulate the per-offer step amounts and are summed
	// smallest-first, matching rippled's flat_multiset<TIn>/<TOut> + sum() in
	// fwdImp (BookStep.cpp:1172-1242). The ascending-order re-sum reproduces
	// rippled's 16-digit intermediate rounding (see revImp).
	var savedIns, savedOuts amountMultiset

	// fwdImp callback: decide full vs partial take, reconcile against the reverse
	// pass cache, consume, and update accumulators.
	// Reference: rippled BookStep.cpp fwdImp callback lines 1175-1240.
	fwdCallback := func(e offerExec) bool {
		// Keep the accumulator state transactional while amount limits and
		// reconciliation are evaluated. The outer forEachOffer handler removes a
		// malformed MPT offer after a transfer arithmetic overflow; none of this offer's
		// provisional totals may survive that removal.
		savedInsBefore := savedIns.clone()
		savedOutsBefore := savedOuts.clone()
		totalInBefore, totalOutBefore := totalIn, totalOut
		remainingInBefore := remainingIn
		lastTipFullyConsumedBefore := s.lastTipFullyConsumed
		defer func() {
			if recovered := recover(); recovered != nil {
				savedIns = savedInsBefore
				savedOuts = savedOutsBefore
				totalIn, totalOut = totalInBefore, totalOutBefore
				remainingIn = remainingInBefore
				s.lastTipFullyConsumed = lastTipFullyConsumedBefore
				panic(recovered)
			}
		}()

		// rippled fwd eachOffer: once the input is exhausted, break the do-while
		// (the prior take's step already groomed the trailing run).
		if !remainingIn.IsPositive() {
			return false
		}
		processMore := false
		if e.stpIn.Compare(remainingIn) <= 0 {
			// A capped offer has a funded remainder and must stop this step; an
			// ordinary full take advances once to groom the next offer.
			processMore = !e.inLimited
			savedIns.insert(e.stpIn)
			lastOut := e.stpOut
			savedOuts.insert(lastOut)
			totalIn = savedIns.sum(s.zeroIn(), sb.NumberContext())
			totalOut = savedOuts.sum(s.zeroOut(), sb.NumberContext())

			// Forward > reverse cache check
			if prevCache != nil && totalOut.Compare(prevCache.out) > 0 && totalIn.Compare(prevCache.in) <= 0 {
				savedOuts.erase(lastOut)
				remainingCacheOut := prevCache.out.SubWithNumberContext(
					savedOuts.sum(s.zeroOut(), sb.NumberContext()),
					sb.NumberContext(),
				)
				adjOfrIn, adjOfrOut := e.ofrIn, e.ofrOut
				adjStpOut := remainingCacheOut
				if e.isAMM {
					adjOfrIn, adjOfrOut = e.ammOffer.LimitOut(adjOfrIn, adjOfrOut, adjStpOut, true)
				} else {
					adjOfrIn, adjOfrOut = e.offerQuality.CeilOutStrictWithNumberContext(adjOfrIn, adjOfrOut, adjStpOut, true, sb.NumberContext())
				}
				adjStpIn := MulRatioWithNumberContext(
					adjOfrIn,
					e.ofrTrIn,
					QualityOne,
					true,
					sb.NumberContext(),
				)
				_ = adjOfrOut

				if adjStpIn.Compare(remainingIn) == 0 {
					totalIn = in
					totalOut = prevCache.out
					ownerGivesAdj := MulRatioWithNumberContext(
						adjStpOut,
						e.ofrTrOut,
						QualityOne,
						s.book.Out.IsMPT,
						sb.NumberContext(),
					)
					s.tryConsumeOffer(sb, e, adjStpIn, adjOfrIn, adjStpOut, ownerGivesAdj)
					remainingIn = s.zeroIn()
					s.lastTipFullyConsumed = processMore || s.tipFullyConsumed(e)
					return s.lastTipFullyConsumed
				}
				// Reconciliation declined: rippled re-inserts the erased output
				// (BookStep.cpp:1220) so the running totals stay consistent.
				savedOuts.insert(lastOut)
			}

			remainingIn = in.SubWithNumberContext(totalIn, sb.NumberContext())
			s.tryConsumeOffer(sb, e, e.stpIn, e.ofrIn, e.stpOut, e.ownerGives)
		} else {
			// Partial take: limitStepIn
			stpAdjIn := remainingIn
			inLmt := MulRatioWithNumberContext(stpAdjIn, QualityOne, e.ofrTrIn, false, sb.NumberContext())
			var ofrAdjIn, ofrAdjOut EitherAmount
			if e.isAMM {
				ofrAdjIn, ofrAdjOut = e.ammOffer.LimitIn(e.ofrIn, e.ofrOut, inLmt, false, s.fixReducedOffersV2)
			} else {
				if s.fixReducedOffersV2 {
					ofrAdjIn, ofrAdjOut = e.offerQuality.CeilInStrictWithNumberContext(
						e.ofrIn,
						e.ofrOut,
						inLmt,
						false,
						sb.NumberContext(),
					)
				} else {
					ofrAdjIn, ofrAdjOut = e.offerQuality.CeilInWithNumberContext(
						e.ofrIn,
						e.ofrOut,
						inLmt,
						sb.NumberContext(),
					)
				}
			}
			stpAdjOut := ofrAdjOut
			ownerGivesAdj := MulRatioWithNumberContext(
				ofrAdjOut,
				e.ofrTrOut,
				QualityOne,
				s.book.Out.IsMPT,
				sb.NumberContext(),
			)

			// rippled inserts remainingIn into savedIns and stpAdjAmt.out into
			// savedOuts, then sets result.out = sum(savedOuts); result.in = in
			// (BookStep.cpp:1190-1193).
			savedIns.insert(stpAdjIn)
			savedOuts.insert(stpAdjOut)
			totalOut = savedOuts.sum(s.zeroOut(), sb.NumberContext())
			totalIn = in

			// Forward > reverse cache check
			if prevCache != nil && totalOut.Compare(prevCache.out) > 0 && totalIn.Compare(prevCache.in) <= 0 {
				savedOuts.erase(stpAdjOut)
				remainingCacheOut := prevCache.out.SubWithNumberContext(
					savedOuts.sum(s.zeroOut(), sb.NumberContext()),
					sb.NumberContext(),
				)
				revOfrIn, revOfrOut := e.ofrIn, e.ofrOut
				revStpOut := remainingCacheOut
				if e.isAMM {
					revOfrIn, revOfrOut = e.ammOffer.LimitOut(revOfrIn, revOfrOut, revStpOut, true)
				} else {
					revOfrIn, revOfrOut = e.offerQuality.CeilOutStrictWithNumberContext(revOfrIn, revOfrOut, revStpOut, true, sb.NumberContext())
				}
				revStpIn := MulRatioWithNumberContext(
					revOfrIn,
					e.ofrTrIn,
					QualityOne,
					true,
					sb.NumberContext(),
				)
				revOwnerGives := MulRatioWithNumberContext(
					revStpOut,
					e.ofrTrOut,
					QualityOne,
					s.book.Out.IsMPT,
					sb.NumberContext(),
				)
				if revStpIn.Compare(remainingIn) == 0 {
					totalIn = in
					totalOut = prevCache.out
					ofrAdjIn = revOfrIn
					stpAdjIn, stpAdjOut = revStpIn, revStpOut
					ownerGivesAdj = revOwnerGives
				} else {
					// Reconciliation declined: rippled re-inserts the erased output
					// (BookStep.cpp:1220).
					savedOuts.insert(stpAdjOut)
				}
				_ = revOfrOut
			}

			remainingIn = s.zeroIn()
			s.tryConsumeOffer(sb, e, stpAdjIn, ofrAdjIn, stpAdjOut, ownerGivesAdj)
			// Demand met mid-offer: rippled has processMore = false and returns
			// offer.fully_consumed(), so a still-funded tip breaks the do-while
			// without another offers.step() (no trailing groom).
			s.lastTipFullyConsumed = s.tipFullyConsumed(e)
		}

		// rippled fwd eachOffer return: processMore || offer.fully_consumed(). A
		// full take continues unless the input was capped; a partial fill returns
		// offer.fully_consumed().
		s.lastTipFullyConsumed = processMore || s.tipFullyConsumed(e)
		return s.lastTipFullyConsumed
	}

	s.forEachOffer(sb, afView, ofrsToRm, trIn, trOut,
		func() bool { return !remainingIn.IsPositive() }, fwdCallback)

	s.markInactiveIfOffersExhausted()

	if remainingIn.IsNegative() {
		totalIn, totalOut = s.zeroIn(), s.zeroOut()
	} else if remainingIn.IsZero() {
		totalIn = in
	}

	s.cache = &bookCache{
		in:  totalIn,
		out: totalOut,
	}

	return totalIn, totalOut
}

// CachedIn returns the input from the last Rev() call
func (s *BookStep) CachedIn() *EitherAmount {
	if s.cache == nil {
		return nil
	}
	return &s.cache.in
}

// CachedOut returns the output from the last Rev() call
func (s *BookStep) CachedOut() *EitherAmount {
	if s.cache == nil {
		return nil
	}
	return &s.cache.out
}

// DebtDirection returns the debt direction based on who pays transfer fee
func (s *BookStep) DebtDirection(sb *PaymentSandbox, dir StrandDirection) DebtDirection {
	if s.ownerPaysTransferFee {
		return DebtDirectionIssues
	}
	return DebtDirectionRedeems
}

// IsZero returns true if the amount is zero
func (s *BookStep) IsZero(amt EitherAmount) bool {
	return amt.IsZero()
}

// EqualIn compares input amounts
func (s *BookStep) EqualIn(a, b EitherAmount) bool {
	return a.Compare(b) == 0
}

// EqualOut compares output amounts
func (s *BookStep) EqualOut(a, b EitherAmount) bool {
	return a.Compare(b) == 0
}

// Inactive returns whether this step is inactive
func (s *BookStep) Inactive() bool {
	return s.inactive
}

// OffersUsed returns the number of offers consumed
func (s *BookStep) OffersUsed() uint32 {
	return s.offersUsed
}

// DirectStepAccts returns nil - this is not a direct step
func (s *BookStep) DirectStepAccts() *[2][20]byte {
	return nil
}

// BookStepBook returns the book for this step
func (s *BookStep) BookStepBook() *Book {
	return &s.book
}

// LineQualityIn returns QualityOne for book steps
func (s *BookStep) LineQualityIn(v *PaymentSandbox) uint32 {
	return QualityOne
}

// ValidFwd validates that the step can correctly execute in forward
func (s *BookStep) ValidFwd(sb *PaymentSandbox, afView *PaymentSandbox, in EitherAmount) (bool, EitherAmount) {
	if s.cache == nil {
		return false, ZeroXRPEitherAmount()
	}
	return true, s.cache.out
}

// getCLOBTipQuality gets the best quality from CLOB offers only.
//
// It mirrors rippled's BookTip::step, which advances past EMPTY book
// directories: dirFirst returns false for a directory whose pages hold no
// offer entries, and the BookTip loop then steps to the next quality tier
// (BookTip.cpp:44-76). A stale, empty book directory therefore must not be
// reported as the book tip — its quality is not a quality any offer can be
// crossed at. Reading the first directory's quality unconditionally would
// surface that phantom tier, which (e.g. on an autobridge leg whose first
// directory is a left-over empty tier) makes the strand's quality upper bound
// far better than any real liquidity and wrongly keeps the strand active.
func (s *BookStep) getCLOBTipQuality(sb *PaymentSandbox) *Quality {
	bookBase := s.bookBaseKey()
	bookPrefix := bookBase[:24]

	searchKey := bookBase
	for {
		foundKey, foundData, found, err := sb.Succ(searchKey)
		if err != nil || !found {
			return nil
		}
		if !bytes.Equal(foundKey[:24], bookPrefix) {
			return nil
		}

		if s.bookDirHasEntries(sb, foundKey, foundData) {
			q := QualityFromKey(foundKey)
			return &q
		}

		// Empty directory tier — advance to the next quality, like
		// BookTip::step's fall-through when dirFirst returns false.
		searchKey = foundKey
	}
}

// bookDirHasEntries reports whether the book directory rooted at rootKey holds
// at least one offer index across its page chain. Mirrors rippled's dirFirst,
// which walks the page chain (sfIndexNext) and only succeeds when some page has
// a non-empty sfIndexes vector. rootData is the already-read root page.
func (s *BookStep) bookDirHasEntries(sb *PaymentSandbox, rootKey [32]byte, rootData []byte) bool {
	dir, err := state.ParseDirectoryNode(rootData)
	if err != nil {
		return false
	}
	for {
		if len(dir.Indexes) > 0 {
			return true
		}
		if dir.IndexNext == 0 {
			return false
		}
		pageData, err := sb.Read(keylet.DirPage(rootKey, dir.IndexNext))
		if err != nil || pageData == nil {
			return false
		}
		dir, err = state.ParseDirectoryNode(pageData)
		if err != nil {
			return false
		}
	}
}

// bookBaseKey computes the base key for this BookStep's order book.
// Returns the book prefix (24 bytes) with quality bytes (24-31) zeroed.
// This serves as the lowest possible key for this book, suitable as a
// starting point for Succ()-based iteration.
// Reference: rippled BookTip initializes with book base (quality=0).
func (s *BookStep) bookBaseKey() [32]byte {
	base := keylet.BookBase(
		bookSideFromIssue(s.book.In),
		bookSideFromIssue(s.book.Out),
		s.domainID,
	)
	return keylet.Quality(base, 0).Key
}

func bookSideFromIssue(issue Issue) keylet.BookSide {
	if issue.IsMPT {
		return keylet.MPTSide(issue.MPTID)
	}
	return keylet.IssueSide(keylet.CurrencyBytes(issue.Currency), issue.Issuer)
}

// Check validates the BookStep before use
// Reference: rippled BookStep.cpp check() lines 1343-1380
func (s *BookStep) Check(sb *PaymentSandbox) ter.Result {
	// Check for same in/out issue - this is invalid
	// Reference: rippled BookStep.cpp lines 1346-1351
	if s.book.In.Equal(s.book.Out) {
		return ter.TemBAD_PATH
	}

	// Each side's currency and issuer must agree on XRP-ness: a non-XRP currency
	// requires a non-zero issuer and XRP requires the zero issuer. An inconsistent
	// book — e.g. a bare-currency path element that resolved to a zero issuer —
	// cannot be crossed, and this must be rejected before the issuer-exists check
	// so a malformed book yields temBAD_PATH (not a spurious tecNO_ISSUER from
	// reading the zero account).
	// Reference: rippled BookStep.cpp lines 1352-1357 (isConsistent) -> temBAD_PATH
	if !s.book.In.IsConsistent() || !s.book.Out.IsConsistent() {
		return ter.TemBAD_PATH
	}

	// Both the book's in and out issuers must exist on the ledger (XRP exempt).
	// A book that references a deleted or never-created issuer cannot be crossed.
	// Reference: rippled BookStep.cpp lines 1374-1382 (issuerExists) -> tecNO_ISSUER
	issuerExists := func(iss Issue) bool {
		if iss.IsXRP() {
			return true
		}
		data, err := sb.Read(keylet.Account(iss.Issuer))
		return err == nil && data != nil
	}
	if !issuerExists(s.book.In) || !issuerExists(s.book.Out) {
		return ter.TecNO_ISSUER
	}

	// If previous step is a DirectStep, check NoRipple on the trust line
	// between the DirectStep's source and the book's input issuer.
	// Reference: rippled BookStep.cpp lines 1384-1397
	if s.prevStep != nil {
		if prevDirect, ok := s.prevStep.(*DirectStepI); ok {
			prev := prevDirect.src
			cur := s.book.In.Issuer
			if !s.book.In.IsXRP() && !s.book.In.IsMPT {
				sleLineKey := keylet.Line(prev, cur, s.book.In.Currency)
				sleLineData, err := sb.Read(sleLineKey)
				if err != nil || sleLineData == nil {
					return ter.TerNO_LINE
				}
				rs, parseErr := state.ParseRippleState(sleLineData)
				if parseErr != nil {
					return ter.TefINTERNAL
				}
				// Check cur's NoRipple flag on the prev-cur trust line
				curIsHigh := state.CompareAccountIDs(cur, prev) > 0
				var noRippleFlag uint32
				if curIsHigh {
					noRippleFlag = state.LsfHighNoRipple
				} else {
					noRippleFlag = state.LsfLowNoRipple
				}
				if rs.Flags&noRippleFlag != 0 {
					return ter.TerNO_RIPPLE
				}
			}
		}
	}

	for _, issue := range []Issue{s.book.In, s.book.Out} {
		if issue.IsMPT {
			if result := mptutil.CanTrade(sb, issue.MPTID); result != ter.TesSUCCESS {
				return result
			}
		}
	}

	return ter.TesSUCCESS
}

func (s *BookStep) checkMPTDEX(view *PaymentSandbox, owner [20]byte) bool {
	for _, issue := range []Issue{s.book.In, s.book.Out} {
		if issue.IsMPT && mptutil.CanTrade(view, issue.MPTID) != ter.TesSUCCESS {
			return false
		}
	}

	if s.book.In.IsMPT {
		switch {
		case s.prevStep == nil, owner == s.book.In.Issuer:
		case s.prevStep.BookStepBook() != nil:
		default:
			if mptutil.CanTransfer(view, s.book.In.MPTID, owner, owner) != ter.TesSUCCESS {
				return false
			}
		}
	}

	if s.book.Out.IsMPT {
		if s.book.Out.Equal(s.strandDeliver) && s.strandDst == s.book.Out.Issuer {
			return true
		}
		if owner == s.book.Out.Issuer {
			return true
		}
		return mptutil.CanTransfer(view, s.book.Out.MPTID, owner, owner) == ter.TesSUCCESS
	}

	return true
}

// consumeAMMOffer processes an AMM offer through the pool.
// Checks the pool product invariant, transfers funds, and marks the offer consumed.
// Reference: rippled BookStep.cpp consumeOffer() for AMMOffer
func (s *BookStep) consumeAMMOffer(
	sb *PaymentSandbox,
	ammOffer *AMMOffer,
	consumedInGross, consumedInNet, consumedOut, ownerGives EitherAmount,
) error {
	// Check pool product invariant
	if !ammOffer.CheckInvariant(eitherToAmount(consumedInNet), eitherToAmount(consumedOut)) {
		return ter.Errorf(ter.TecINVARIANT_FAILED, "AMM pool product invariant failed")
	}

	// Transfer input: book.in.account → AMM account.
	// Re-tag with the book's IN issue: the EitherAmount magnitude is correct, but
	// its currency/issuer can carry the strand-destination issue rather than this
	// book's own issue. The AMM send routes by amount.Issuer (unlike the CLOB path,
	// which threads s.book.In explicitly), so a mis-tagged amount would hit the
	// wrong trust line. Mirror the CLOB consumeOffer, which passes s.book.In/Out.
	m := ammOffer.ammLiquidity.ammContext.numberMath()
	inAmount := retagToIssue(m, eitherToAmount(consumedInNet), s.book.In)
	if err := ammOffer.Send(sb, s.book.In.Issuer, ammOffer.Owner(), inAmount); err != nil {
		return err
	}

	// Transfer output: AMM account → book.out.account (re-tagged with book.Out).
	outAmount := retagToIssue(m, eitherToAmount(ownerGives), s.book.Out)
	if err := ammOffer.Send(sb, ammOffer.Owner(), s.book.Out.Issuer, outAmount); err != nil {
		return err
	}

	// Mark the offer as consumed
	ammOffer.Consume()

	return nil
}

// initAMMLiquidity checks for an AMM pool for this book's in/out issues,
// and if one exists with non-zero LP token balance, creates an AMMLiquidity.
// Reference: rippled BookStep constructor lines 103-112
func (s *BookStep) initAMMLiquidity(
	view *PaymentSandbox,
	ammCtx *AMMContext,
	parentCloseTime uint32,
	fixAMMv1_2 bool,
) {
	ammKey := keylet.AMMAsset(bookSideFromIssue(s.book.In), bookSideFromIssue(s.book.Out))
	ammData, err := view.Read(ammKey)
	if err != nil || ammData == nil {
		return
	}

	ammEntry, err := amm.ParseAMMData(ammData)
	if err != nil {
		return
	}

	// Check LP token balance is non-zero
	if ammEntry.LPTokenBalance.IsZero() {
		return
	}

	// Get trading fee (may be discounted for auction slot holder)
	tradingFee := getAMMTradingFee(ammEntry, ammCtx.Account(), parentCloseTime)

	s.ammLiquidity = NewAMMLiquidity(
		view,
		ammEntry.Account,
		tradingFee,
		s.book.In, s.book.Out,
		ammCtx,
		fixAMMv1_2,
	)
}

// getAMMOffer retrieves a synthetic AMM offer from the AMMLiquidity provider.
// Returns nil if no AMM pool exists or if CLOB quality is better.
// Reference: rippled BookStep::getAMMOffer()
func (s *BookStep) getAMMOffer(view *PaymentSandbox, clobQuality *Quality) *AMMOffer {
	if s.ammLiquidity == nil {
		return nil
	}
	// AMM liquidity cannot be consumed from a permissioned domain book. Once
	// fixCleanup3_3_0 is enabled, exclude it from quality estimation as well so
	// path ranking reflects only liquidity the domain payment can execute.
	if s.domainID != nil {
		if rules := view.Rules(); rules != nil && rules.Enabled(amendment.FeatureFixCleanup3_3_0) {
			return nil
		}
	}
	return s.ammLiquidity.GetOffer(view, clobQuality)
}

// getAMMTradingFee returns the trading fee for an AMM, potentially discounted
// if the account holds the auction slot or is an authorized account.
// Reference: rippled AMMUtils.cpp getTradingFee()
func getAMMTradingFee(ammEntry *amm.AMMData, account [20]byte, parentCloseTime uint32) uint16 {
	if ammEntry.AuctionSlot != nil {
		// Check if auction slot is not expired
		if parentCloseTime < ammEntry.AuctionSlot.Expiration {
			// Check if account is the auction slot holder
			if ammEntry.AuctionSlot.Account == account {
				return ammEntry.AuctionSlot.DiscountedFee
			}
			// Check authorized accounts
			if slices.Contains(ammEntry.AuctionSlot.AuthAccounts, account) {
				return ammEntry.AuctionSlot.DiscountedFee
			}
		}
	}
	return ammEntry.TradingFee
}
