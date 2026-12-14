package adaptor

import (
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// This file collects test-only helpers that were previously declared in
// production source files. They are exercised solely by the package's
// *_test.go files; keeping them here keeps the production binary free of
// test scaffolding.

const progressTimeout = 15 * time.Second

// TransactionToMessage wraps a raw transaction blob into a Transaction message.
func TransactionToMessage(txBlob []byte) *message.Transaction {
	return &message.Transaction{
		RawTransaction:   txBlob,
		Status:           message.TxStatusNew,
		ReceiveTimestamp: uint64(time.Now().UnixNano()),
	}
}

// HaveSetToMessage creates a HaveTransactionSet message.
func HaveSetToMessage(id consensus.TxSetID, status message.TxSetStatus) *message.HaveTransactionSet {
	return &message.HaveTransactionSet{
		Status: status,
		Hash:   id[:],
	}
}

// newLedgerProviderForTest builds a provider over an arbitrary lookup.
func newLedgerProviderForTest(lookup ledgerLookup) *ledgerProvider {
	return &ledgerProvider{svc: lookup}
}

func newTestRouter(engine consensus.Engine, adaptor *Adaptor, inbox <-chan *peermanagement.InboundMessage, opts ...fixtureOption) *Router {
	return NewRouter(engine, adaptor, inbox, opts...)
}

func txSetReplyCapsForTest() (soft, hard int) {
	return txSetSoftMaxReplyNodes, txSetHardMaxReplyNodes
}

func setTxSetReplyCapsForTest(soft, hard int) {
	txSetSoftMaxReplyNodes = soft
	txSetHardMaxReplyNodes = hard
}
