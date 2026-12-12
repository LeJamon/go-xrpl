package sign

import (
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
)

// SignTransactionForMultiSignTarget signs for a nested signature object while
// retaining the transaction's outer SigningPubKey in the payload.
func SignTransactionForMultiSignTarget(tx txcore.Transaction, signerAccount string, privateKeyHex string) (string, error) {
	return SignTransactionForMultiSignRole(tx, signerAccount, privateKeyHex, binarycodec.CounterpartyRole, nil)
}
