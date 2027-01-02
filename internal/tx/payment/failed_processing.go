package payment

import (
	"errors"

	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// errInsufficientFunds is the sentinel an XRP-movement primitive returns when
// the sender's balance is below the amount being sent. It is a defensive guard:
// the flow engine caps amounts at the sender's available funds, so it should
// never trip during normal operation. It mirrors the insufficient-balance
// branch in rippled's accountSendIOU (native path) / transferXRP, which there
// yields telFAILED_PROCESSING (open view) or tecFAILED_PROCESSING (closed view).
var errInsufficientFunds = errors.New("insufficient XRP balance")

// errXRPBalanceOutOfRange is returned when a sandbox is applied while one of its
// XRP balances does not fit its encoding.
var errXRPBalanceOutOfRange = errors.New("XRP balance exceeds serializable range")

// failedProcessingResult returns the FAILED_PROCESSING TER variant appropriate
// for this sandbox's view openness, mirroring rippled View.cpp where the guard
// returns view.open() ? telFAILED_PROCESSING : tecFAILED_PROCESSING.
func (s *PaymentSandbox) failedProcessingResult() ter.Result {
	if s.IsOpenLedger() {
		return ter.TelFAILED_PROCESSING
	}
	return ter.TecFAILED_PROCESSING
}
