package payment

import (
	"encoding/binary"
	"math"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
)

// QualityOne is the identity transfer rate (1e9). Alias for protocol.QualityOne.
const QualityOne = protocol.QualityOne

// QualityFromKey extracts a Quality from a 32-byte book directory key.
// The quality is stored in the last 8 bytes (24-31) as a big-endian uint64.
// Reference: rippled's getQuality() in Indexes.cpp
func QualityFromKey(key [32]byte) Quality {
	return Quality{Value: binary.BigEndian.Uint64(key[24:])}
}

// Quality represents an exchange rate as output/input ratio.
// Internally stored as a uint64 where higher values represent lower quality
// (worse exchange rate for the taker).
//
// Quality is computed as: in/out, so lower quality means better deal
// (less input required for the same output).
type Quality struct {
	// Value is the encoded quality (same representation as STAmount)
	Value uint64
}

// qualityOne is the identity quality (1:1 exchange rate), equivalent to
// rippled's Quality{STAmount{uRateOne}} where uRateOne is the rate 1.0
// representation. Encoded as mantissa 1e15 with exponent -15 (i.e. the
// normalized STAmount form of the value 1.0). This is the value
// qualityFromFloat64(1.0) produces; defined once so the hot paths share a
// single constant instead of re-encoding it.
var qualityOne = Quality{Value: (uint64(-15+100) << 56) | uint64(1_000_000_000_000_000)}

// QualityFromAmounts creates an input/output quality using the small Number scale.
func QualityFromAmounts(in, out EitherAmount) Quality {
	return QualityFromAmountsWithNumberContext(in, out, state.NewNumberContext(state.MantissaScaleSmall, true))
}

// QualityFromAmountsWithNumberContext preserves integral operands while computing
// the input/output quality under the transaction's Number semantics.
func QualityFromAmountsWithNumberContext(in, out EitherAmount, numberContext state.NumberContext) Quality {
	return Quality{Value: state.GetRateWithNumberContext(FromEitherAmount(out), FromEitherAmount(in), numberContext)}
}

// Compare compares two qualities
// Returns -1 if q < other (better), 0 if equal, 1 if q > other (worse)
func (q Quality) Compare(other Quality) int {
	if q.Value < other.Value {
		return -1
	}
	if q.Value > other.Value {
		return 1
	}
	return 0
}

// BetterThan returns true if q is better quality than other
// Lower value = better quality (less input for same output)
func (q Quality) BetterThan(other Quality) bool {
	return q.Value < other.Value
}

// WorseThan returns true if q is worse quality than other
func (q Quality) WorseThan(other Quality) bool {
	return q.Value > other.Value
}

// RelativeDistance computes the relative distance between two qualities.
// Returns |a-b|/min(a,b) using the encoded mantissa and exponent.
// Reference: rippled Quality.h relativeDistance()
func RelativeDistance(q1, q2 Quality) float64 {
	if q1.Value == q2.Value {
		return 0
	}

	minV, maxV := q1.Value, q2.Value
	if minV > maxV {
		minV, maxV = maxV, minV
	}

	extractMantissa := func(rate uint64) uint64 {
		return rate & ^(uint64(255) << 56)
	}
	extractExponent := func(rate uint64) int {
		return int(rate>>56) - 100
	}

	minVMantissa := extractMantissa(minV)
	maxVMantissa := extractMantissa(maxV)
	expDiff := extractExponent(maxV) - extractExponent(minV)

	minVD := float64(minVMantissa)
	var maxVD float64
	if expDiff != 0 {
		maxVD = float64(maxVMantissa) * math.Pow(10, float64(expDiff))
	} else {
		maxVD = float64(maxVMantissa)
	}

	return (maxVD - minVD) / minVD
}

// QualityFromMantissaExp creates a Quality representing the value mantissa * 10^exponent.
// This mirrors rippled's TheoreticalQuality_test.cpp toQuality() helper which creates
// a Quality from STAmount(noIssue(), mantissa, exponent) / STAmount(noIssue(), 1).
// Reference: rippled TheoreticalQuality_test.cpp lines 501-509
func QualityFromMantissaExp(mantissa uint64, exponent int) Quality {
	one := NewIOUEitherAmount(state.NewIssuedAmountFromValue(1, 0, "", ""))
	v := NewIOUEitherAmount(state.NewIssuedAmountFromValue(int64(mantissa), exponent, "", ""))
	return QualityFromAmounts(v, one)
}

// Increment returns the next better encoded quality.
func (q Quality) Increment() Quality {
	return Quality{Value: q.Value - 1}
}

// Float64 decodes the quality value to a float64 ratio (in/out).
// The quality is stored in STAmount format: top 8 bits = exponent+100, lower 56 bits = mantissa.
// Reference: rippled's amountFromQuality() in STAmount.cpp
func (q Quality) Float64() float64 {
	if q.Value == 0 {
		return 0
	}
	mantissa := q.Value & 0x00FFFFFFFFFFFFFF
	exponent := int((q.Value >> 56)) - 100

	// The encoding already normalized mantissa to [10^15, 10^16) and adjusted
	// exponent accordingly, so we just decode directly: value = mantissa * 10^exponent
	return float64(mantissa) * pow10(exponent)
}

// Rate returns the quality rate as an Amount for precise arithmetic.
// This is equivalent to rippled's quality.rate() which returns an STAmount.
// Reference: rippled's amountFromQuality() in STAmount.cpp
func (q Quality) Rate() tx.Amount {
	if q.Value == 0 {
		return tx.NewIssuedAmount(0, -100, "", "")
	}
	mantissa := int64(q.Value & 0x00FFFFFFFFFFFFFF)
	exponent := int((q.Value >> 56)) - 100
	result := tx.NewIssuedAmount(mantissa, exponent, "", "")
	return result
}

// CeilOutStrict limits the output amount and recalculates input using mulRoundStrict.
// If amount.out > limit, compute result.in = mulRoundStrict(limit, quality.rate(), ...)
// and clamp result.in to amount.in.
// Reference: rippled Quality.cpp ceil_out_impl with mulRoundStrict (lines 115-155)
func (q Quality) CeilOutStrict(amtIn, amtOut EitherAmount, limit EitherAmount, roundUp bool) (EitherAmount, EitherAmount) {
	return q.CeilOutStrictWithNumberContext(
		amtIn,
		amtOut,
		limit,
		roundUp,
		state.NewNumberContext(state.MantissaScaleSmall, false),
	)
}

func (q Quality) CeilOutStrictWithNumberContext(
	amtIn, amtOut EitherAmount,
	limit EitherAmount,
	roundUp bool,
	numberContext state.NumberContext,
) (EitherAmount, EitherAmount) {
	if amtOut.Compare(limit) <= 0 {
		return amtIn, amtOut
	}

	// result.in = mulRoundStrict(limit, quality.rate(), amtIn.asset, roundUp)
	qRate := q.Rate()

	limitAmt := FromEitherAmount(limit)

	var inCurrency, inIssuer string
	if amtIn.IsNative || amtIn.IsMPT {
		inCurrency = ""
		inIssuer = ""
	} else {
		inCurrency = amtIn.IOU.Currency
		inIssuer = amtIn.IOU.Issuer
	}

	var resultInEither EitherAmount
	if amtIn.IsNative {
		// Native input asset: take the strict native canonicalize path of
		// rippled's mulRoundStrict (mulRoundImpl<canonicalizeRoundStrict> with a
		// native asset), which canonicalizes the un-truncated muldiv product to
		// drops. Routing through the IOU MulRoundStrict first collapses the
		// product to a 16-digit mantissa and discards any sub-drop remainder, so
		// the subsequent drops canonicalize has nothing left to round up.
		resultInEither = ceilOutNativeIn(limitAmt, qRate, amtIn, roundUp, numberContext)
	} else if amtIn.IsMPT {
		value := state.MulRoundMPTStrictWithNumberContext(limitAmt, qRate, numberContext, roundUp)
		resultInEither = NewMPTEitherAmount(value, amtIn.MPTID)
	} else {
		resultIn := state.MulRoundStrictWithNumberContext(
			limitAmt,
			qRate,
			inCurrency,
			inIssuer,
			numberContext,
			roundUp,
		)
		resultInEither = NewIOUEitherAmount(tx.NewIssuedAmount(
			resultIn.Mantissa(), resultIn.Exponent(), inCurrency, inIssuer))
	}

	// Clamp: result.in must not exceed amount.in
	if resultInEither.Compare(amtIn) > 0 {
		resultInEither = amtIn
	}

	return resultInEither, limit
}

// ceilOutNativeIn computes the XRP input for a limited output. Under
// fixCleanup3_5_0 an input above the XRP supply yields amtIn, which the
// caller's clamp would return anyway.
func ceilOutNativeIn(
	limitAmt, qRate tx.Amount,
	amtIn EitherAmount,
	roundUp bool,
	numberContext state.NumberContext,
) (result EitherAmount) {
	if numberContext.FixCleanup3_5_0Enabled() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered != "Native currency amount out of range" {
					panic(recovered)
				}
				result = amtIn
			}
		}()
	}
	return NewXRPEitherAmount(
		state.MulRoundNativeStrictWithNumberContext(limitAmt, qRate, numberContext, roundUp),
	)
}

// CeilIn limits the input amount and recalculates output using divRound (non-strict).
// Equivalent to rippled's ceil_in which uses divRound with hardcoded roundUp=true.
// Used when fixReducedOffersV2 is NOT enabled.
// Reference: rippled Quality.cpp ceil_in (lines 100-104) uses divRound (always rounds up)
func (q Quality) CeilIn(amtIn, amtOut EitherAmount, limit EitherAmount) (EitherAmount, EitherAmount) {
	return q.CeilInWithNumberContext(
		amtIn,
		amtOut,
		limit,
		state.NewNumberContext(state.MantissaScaleSmall, false),
	)
}

func (q Quality) CeilInWithNumberContext(
	amtIn, amtOut EitherAmount,
	limit EitherAmount,
	numberContext state.NumberContext,
) (EitherAmount, EitherAmount) {
	if amtIn.Compare(limit) <= 0 {
		return amtIn, amtOut
	}

	qRate := q.Rate()

	limitAmt := FromEitherAmount(limit)

	var outCurrency, outIssuer string
	if amtOut.IsNative || amtOut.IsMPT {
		outCurrency = ""
		outIssuer = ""
	} else {
		outCurrency = amtOut.IOU.Currency
		outIssuer = amtOut.IOU.Issuer
	}

	var resultOutEither EitherAmount
	if amtOut.IsNative {
		// Native output: use DivRoundNative which applies canonicalizeRound(native=true)
		// directly, matching rippled's divRoundImpl when the output asset is XRP.
		// The non-native DivRound path applies IOU canonicalization first, which
		// uses different rounding than the native path and causes off-by-one errors.
		// Reference: rippled STAmount.cpp divRoundImpl + canonicalizeRound(native=true)
		resultOutEither = NewXRPEitherAmount(
			state.DivRoundNativeWithNumberContext(limitAmt, qRate, numberContext, true),
		)
	} else if amtOut.IsMPT {
		value := state.DivRoundMPTWithNumberContext(limitAmt, qRate, numberContext, true)
		resultOutEither = NewMPTEitherAmount(value, amtOut.MPTID)
	} else {
		// Non-strict: divRound with roundUp=true (matching rippled's ceil_in which uses divRound)
		resultOut := state.DivRoundWithNumberContext(
			limitAmt,
			qRate,
			outCurrency,
			outIssuer,
			numberContext,
			true,
		)
		resultOutEither = NewIOUEitherAmount(tx.NewIssuedAmount(
			resultOut.Mantissa(), resultOut.Exponent(), outCurrency, outIssuer))
	}

	// Clamp: result.out must not exceed amount.out
	if resultOutEither.Compare(amtOut) > 0 {
		resultOutEither = amtOut
	}

	return limit, resultOutEither
}

// CeilInStrict limits the input amount and recalculates output using divRoundStrict.
// If amount.in > limit, compute result.out = divRoundStrict(limit, quality.rate(), ...)
// and clamp result.out to amount.out.
// Reference: rippled Quality.cpp ceil_in_impl with divRoundStrict (lines 75-113)
func (q Quality) CeilInStrict(amtIn, amtOut EitherAmount, limit EitherAmount, roundUp bool) (EitherAmount, EitherAmount) {
	return q.CeilInStrictWithNumberContext(
		amtIn,
		amtOut,
		limit,
		roundUp,
		state.NewNumberContext(state.MantissaScaleSmall, false),
	)
}

func (q Quality) CeilInStrictWithNumberContext(
	amtIn, amtOut EitherAmount,
	limit EitherAmount,
	roundUp bool,
	numberContext state.NumberContext,
) (EitherAmount, EitherAmount) {
	if amtIn.Compare(limit) <= 0 {
		return amtIn, amtOut
	}

	qRate := q.Rate()

	limitAmt := FromEitherAmount(limit)

	var outCurrency, outIssuer string
	if amtOut.IsNative || amtOut.IsMPT {
		outCurrency = ""
		outIssuer = ""
	} else {
		outCurrency = amtOut.IOU.Currency
		outIssuer = amtOut.IOU.Issuer
	}

	var resultOutEither EitherAmount
	if amtOut.IsNative {
		// Native output asset: take the native canonicalize path of rippled's
		// divRoundStrict (divRoundImpl<NumberRoundModeGuard> with a native asset),
		// canonicalizing the un-truncated muldiv product to drops. Routing through
		// the IOU DivRoundStrict first collapses the product to a 16-digit mantissa
		// and discards any sub-drop remainder before the drops canonicalize.
		resultOutEither = NewXRPEitherAmount(
			state.DivRoundNativeStrictWithNumberContext(limitAmt, qRate, numberContext, roundUp),
		)
	} else if amtOut.IsMPT {
		value := state.DivRoundMPTStrictWithNumberContext(limitAmt, qRate, numberContext, roundUp)
		resultOutEither = NewMPTEitherAmount(value, amtOut.MPTID)
	} else {
		resultOut := state.DivRoundStrictWithNumberContext(
			limitAmt,
			qRate,
			outCurrency,
			outIssuer,
			numberContext,
			roundUp,
		)
		resultOutEither = NewIOUEitherAmount(tx.NewIssuedAmount(
			resultOut.Mantissa(), resultOut.Exponent(), outCurrency, outIssuer))
	}

	// Clamp: result.out must not exceed amount.out
	if resultOutEither.Compare(amtOut) > 0 {
		resultOutEither = amtOut
	}

	return limit, resultOutEither
}

// Compose multiplies two qualities using the legacy STAmount arithmetic used by
// quality calculations outside a ledger flow.
func (q Quality) Compose(other Quality) Quality {
	return q.composeWithNumberContext(
		other,
		state.NewNumberContext(state.MantissaScaleSmall, false),
	)
}

// composeWithNumberContext multiplies two qualities under the flow's amount
// arithmetic. MulRoundWithNumberContext preserves mulRound's bounded exponent
// handling, including positive underflow rounding and overflow exceptions.
func (q Quality) composeWithNumberContext(other Quality, numberContext state.NumberContext) Quality {
	if q.Value == 0 || other.Value == 0 {
		return Quality{Value: 0}
	}

	lhsRate := q.Rate()
	rhsRate := other.Rate()
	if lhsRate.IsZero() || rhsRate.IsZero() {
		return Quality{Value: 0}
	}

	rate := state.MulRoundWithNumberContext(
		lhsRate,
		rhsRate,
		lhsRate.Currency,
		lhsRate.Issuer,
		numberContext,
		true,
	)
	storedExponent := uint64(rate.Exponent() + 100)
	storedMantissa := uint64(rate.Mantissa())

	return Quality{Value: (storedExponent << 56) | storedMantissa}
}

// qualityFromFloat64 encodes a float64 rate back to Quality format
func qualityFromFloat64(rate float64) Quality {
	if rate <= 0 {
		return Quality{Value: 0}
	}

	// Normalize mantissa to [10^15, 10^16)
	exponent := 0
	mantissa := rate

	minMantissa := 1e15
	maxMantissa := 1e16

	if mantissa != 0 {
		for mantissa < minMantissa {
			mantissa *= 10
			exponent--
		}
		for mantissa >= maxMantissa {
			mantissa /= 10
			exponent++
		}
	}

	// Clamp exponent
	if exponent < -100 {
		return Quality{Value: 0}
	}
	if exponent > 155 {
		return Quality{Value: ^uint64(0)}
	}

	storedExponent := uint64(exponent + 100)
	storedMantissa := uint64(mantissa)

	return Quality{Value: (storedExponent << 56) | (storedMantissa & 0x00FFFFFFFFFFFFFF)}
}

// pow10 returns 10^n for small n values
func pow10(n int) float64 {
	if n == 0 {
		return 1
	}
	if n > 0 {
		result := 1.0
		for range n {
			result *= 10
		}
		return result
	}
	// n < 0
	result := 1.0
	for i := 0; i > n; i-- {
		result /= 10
	}
	return result
}
