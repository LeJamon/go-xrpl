package engine

import (
	"strconv"

	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// calculateFee returns the fee the transaction declares. Internal and test
// callers that skip required-wire-field validation may omit it; they are
// charged the ordinary signer + sponsor-signer fee, and a failure to compute
// that fee fails the transaction rather than charging nothing.
func (e *Engine) calculateFee(tx txcore.Transaction) (uint64, error) {
	common := tx.GetCommon()
	if common.Fee != "" {
		fee, err := strconv.ParseUint(common.Fee, 10, 64)
		if err == nil {
			return fee, nil
		}
	}
	return sign.CalculateDefaultBaseFee(tx, e.config)
}

// feeErrorResult returns the result a failed fee calculation carries, or
// tefEXCEPTION when it carries none.
func feeErrorResult(err error) ter.Result {
	if resultErr, ok := ter.AsResultError(err); ok {
		return resultErr.Code
	}
	return ter.TefEXCEPTION
}

// parseTxDeclaredFee extracts the fee declared in the transaction itself.
// This is the fee the user authorized, as opposed to the fee actually charged.
// If the transaction doesn't explicitly set a Fee field (e.g., the test env
// auto-computes it), fallback is returned instead.
// Reference: rippled InvariantCheck.cpp TransactionFeeCheck — tx.getFieldAmount(sfFee).xrp()
func parseTxDeclaredFee(tx txcore.Transaction, fallback uint64) uint64 {
	common := tx.GetCommon()
	if common.Fee != "" {
		if fee, err := strconv.ParseUint(common.Fee, 10, 64); err == nil {
			return fee
		}
	}
	// In rippled, sfFee is always present on the transaction. In the Go test env,
	// the fee may be auto-computed by the engine. Use the engine-computed fee as
	// the declared fee in this case, since the engine authorized it on behalf
	// of the test.
	return fallback
}
