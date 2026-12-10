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
		"MPT amount out of range",
		"MPT mulRatio overflow",
		"MPT value overflow",
		"MPT negate overflow",
		"MPT subtraction overflow",
		"MPTAmount overflow",
		"XRPAmount overflow",
		"Native currency amount out of range",
		"Native value overflow",
		"overflow in muldiv",
		"muldivRound overflow",
		"XRP mulRatio overflow",
		"XRPLNumber→IOUAmountValue overflow",
		"XRPLNumber::normalize overflow",
		"XRPLNumber::operator rep() overflow",
		"XRPLNumber::operator rep() rounding overflow",
		"XRPLNumber::shiftExponent overflow":
		return true
	default:
		return false
	}
}

func isPaymentFlowArithmeticPanic(value any) bool {
	message := flowPanicMessage(value)
	switch message {
	case "XRPLNumber::root2 nan",
		"XRPLNumber: divide by zero",
		"division by zero",
		"cannot take square root of negative amount":
		return true
	default:
		return isAmountOverflowPanic(message)
	}
}

// IsFlowArithmeticPanic reports whether a recovered panic is one of the protocol
// arithmetic exceptions that a payment or offer crossing turns into tecINTERNAL.
func IsFlowArithmeticPanic(value any) bool {
	return isPaymentFlowArithmeticPanic(value)
}
