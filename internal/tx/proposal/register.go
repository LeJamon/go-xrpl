package proposal

import "github.com/LeJamon/go-xrpl/internal/tx"

// Register registers the Cosign proposal transaction types.
func Register() {
	tx.Register(tx.Descriptor{
		Type: tx.TypeTransactionProposalCreate,
		New: func() tx.Transaction {
			return &TransactionProposalCreate{BaseTx: *tx.NewBaseTx(tx.TypeTransactionProposalCreate, "")}
		},
		Delegation:         tx.NotDelegable,
		Consequences:       tx.NormalConsequences,
		ReserveSponsorable: true,
	})
	tx.Register(tx.Descriptor{
		Type: tx.TypeTransactionProposalCancel,
		New: func() tx.Transaction {
			return &TransactionProposalCancel{BaseTx: *tx.NewBaseTx(tx.TypeTransactionProposalCancel, "")}
		},
		Delegation:   tx.NotDelegable,
		Consequences: tx.NormalConsequences,
	})
}
