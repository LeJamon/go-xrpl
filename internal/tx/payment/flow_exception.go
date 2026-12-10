package payment

func flowPanicMessage(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case error:
		return v.Error()
	default:
		return ""
	}
}

func isAmountOverflowPanic(value any) bool {
	switch flowPanicMessage(value) {
	case "IOUAmount overflow",
		"MPT mulRatio overflow",
		"MPT negate overflow",
		"MPT subtraction overflow",
		"MPTAmount overflow",
		"XRPAmount overflow",
		"overflow in muldiv",
		"muldivRound overflow",
		"XRP mulRatio overflow",
		"XRPLNumber→IOUAmountValue overflow",
		"XRPLNumber::addition overflow",
		"XRPLNumber::multiplication overflow",
		"XRPLNumber::normalize overflow",
		"XRPLNumber::operator rep() overflow",
		"XRPLNumber::operator rep() rounding overflow",
		"XRPLNumber::shiftExponent overflow",
		"XRPLNumber: divide by zero",
		"XRPLNumber::root2 nan":
		return true
	default:
		return false
	}
}

// STAmount also reports range failures during canonicalization and multiplication.
// These reach the outer flow handler when an offer catches only arithmetic overflow.
func isAmountRangePanic(value any) bool {
	message := flowPanicMessage(value)
	switch message {
	case "MPT amount out of range", "MPT value overflow",
		"Native currency amount out of range", "Native value overflow":
		return true
	default:
		return isAmountOverflowPanic(message)
	}
}

func isPaymentFlowArithmeticPanic(value any) bool {
	message := flowPanicMessage(value)
	switch message {
	case "division by zero",
		"cannot take square root of negative amount":
		return true
	default:
		return isAmountRangePanic(message)
	}
}

// IsFlowArithmeticPanic reports whether a recovered panic is one of the protocol
// arithmetic exceptions that a payment or offer crossing turns into tecINTERNAL.
func IsFlowArithmeticPanic(value any) bool {
	return isPaymentFlowArithmeticPanic(value)
}
