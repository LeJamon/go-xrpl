package query

import (
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// SubmitResult contains the result of submitting a transaction
type SubmitResult struct {
	// Result is the engine result code
	Result ter.Result

	// Applied indicates if the transaction was applied to the ledger
	Applied bool

	// Kept indicates that submission retained the transaction for retry.
	Kept bool

	// Relay indicates that the transaction should be sent to peers.
	Relay bool

	Hash [32]byte

	// Fee is the fee charged (in drops)
	Fee uint64

	// Metadata contains the changes made by the transaction
	Metadata *tx.Metadata

	// Message is a human-readable result message
	Message string

	// CurrentLedger is the current open ledger sequence
	CurrentLedger uint32
	// CurrentLedgerCloseTime is the open-ledger close time in Ripple-epoch seconds.
	CurrentLedgerCloseTime int64

	// ValidatedLedger is the highest validated ledger sequence
	ValidatedLedger uint32

	// CurrentLedgerState is the immutable state snapshot captured at submit
	// time. It is nil when no validated ledger exists or the authoritative
	// account/fee state could not be derived.
	CurrentLedgerState *SubmitLedgerState
}

// SubmitLedgerState contains the current-ledger values returned by submit.
// The pointer on SubmitResult distinguishes an unavailable snapshot from
// valid zero-valued fields.
type SubmitLedgerState struct {
	ValidatedLedgerIndex     uint32
	OpenLedgerCost           uint64
	AccountSequenceNext      uint32
	AccountSequenceAvailable uint32
}

// TransactionResult contains a transaction and its metadata
type TransactionResult struct {
	TxData      []byte
	DecodedMeta map[string]any `json:"-"`
	LedgerIndex uint32
	LedgerHash  [32]byte
	Validated   bool
	TxIndex     uint32
	CloseTime   int64

	// MetadataOnlyIndex is true when only the SQL metadata carries a position.
	MetadataOnlyIndex bool `json:"-"`
}

type LedgerContext struct {
	Hash      [32]byte
	CloseTime int64
}

// AccountTxResult contains the result of account_tx query
type AccountTxResult struct {
	Account      string                        `json:"account"`
	LedgerMin    uint32                        `json:"ledger_index_min"`
	LedgerMax    uint32                        `json:"ledger_index_max"`
	Limit        uint32                        `json:"limit"`
	Marker       *relationaldb.AccountTxMarker `json:"marker,omitempty"`
	Transactions []AccountTransaction          `json:"transactions"`
	Validated    bool                          `json:"validated"`
}

// AccountTransaction contains transaction data for account_tx
type AccountTransaction struct {
	Hash        [32]byte `json:"hash"`
	LedgerIndex uint32   `json:"ledger_index"`
	TxnSeq      uint32   `json:"txn_seq"`
	TxBlob      []byte   `json:"tx_blob,omitempty"`
	Meta        []byte   `json:"meta,omitempty"`
}

// TxHistoryResult contains the result of tx_history query
type TxHistoryResult struct {
	Index        uint32               `json:"index"`
	Transactions []AccountTransaction `json:"txs"`
}
