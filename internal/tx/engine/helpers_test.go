package engine

import (
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/invariants"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func (e *Engine) verifySignatures(tx txcore.Transaction) ter.Result {
	return e.verifySignaturesWithFlags(tx, e.config.ApplyFlags, nil)
}

func (e *Engine) preflightStructure(tx txcore.Transaction, common *txcore.Common) ter.Result {
	return e.preflightStructureWithFlags(tx, common, e.config.ApplyFlags)
}

func (e *Engine) preclaimInner(tx txcore.Transaction, txHash [32]byte) ter.Result {
	result, _ := e.preclaimInnerWithCause(tx, txHash, nil)
	return result
}

func wrapTxForInvariants(tx txcore.Transaction) invariants.Transaction {
	return wrapTxForInvariantsWithContext(tx, invariantsTxContext{})
}
