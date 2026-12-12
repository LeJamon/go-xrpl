package lmath

import "github.com/LeJamon/go-xrpl/protocol"

func numU(v uint32) N { return num(int64(v), 0) }

func oneN() N { return num(1, 0) }

// LoanPeriodicRate converts an annualized rate (1/10 bips) to a per-period
// rate in the large lending scale.
func LoanPeriodicRate(interestRate uint32, paymentInterval uint32) N {
	return tenthBipsOfValue(numU(paymentInterval), interestRate).Div(numU(protocol.SecondsInYear))
}
