package payment

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
)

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

func MulRatio(amt EitherAmount, num, den uint32, roundUp bool) EitherAmount {
	return MulRatioWithNumberContext(
		amt,
		num,
		den,
		roundUp,
		state.NewNumberContext(state.MantissaScaleSmall, false),
	)
}

func numberMathForRules(rules *amendment.Rules) numberMath {
	return numberMath{ctx: tx.NumberContextForRules(rules)}
}

func NewCLOBLikeQualityFunction(q Quality) *QualityFunction {
	return newCLOBLikeQualityFunction(legacyNumberMath(), q)
}

func NewAMMQualityFunction(poolGets, poolPays tx.Amount, tradingFee uint16) *QualityFunction {
	return newAMMQualityFunction(legacyNumberMath(), poolGets, poolPays, tradingFee)
}
