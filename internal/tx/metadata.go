package tx

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// ApplyResult contains the result of applying a transaction
type ApplyResult struct {
	// Result is the transaction result code
	Result ter.Result

	// Applied indicates if the transaction was applied to the ledger
	Applied bool

	// Fee is the fee charged (in drops)
	Fee uint64

	// Metadata contains the changes made by the transaction
	Metadata *Metadata

	// AppliedInnerTransactions contains committed Batch inner
	// transaction results, in execution order.
	AppliedInnerTransactions []AppliedInnerTransaction

	// Message is a human-readable result message
	Message string

	// Cause retains a non-protocol error that caused Result. It is populated
	// only for execution paths that can prove the underlying operation failed;
	// the TER result remains unchanged for protocol callers.
	Cause error `json:"-"`
}

// Metadata tracks changes made by a transaction
type Metadata struct {
	// AffectedNodes lists all nodes that were created, modified, or deleted
	AffectedNodes []AffectedNode

	// TransactionIndex is the index in the ledger
	TransactionIndex uint32

	// TransactionResult is the result code
	TransactionResult ter.Result

	// DeliveredAmount is the actual amount delivered (for partial payments)
	DeliveredAmount *Amount

	// ParentBatchID is the hash of the parent batch transaction.
	// Set only for inner transactions within a batch.
	// Reference: rippled TxMeta.h mParentBatchId
	ParentBatchID *[32]byte
}

// AffectedNode is an alias for state.AffectedNode
type AffectedNode = state.AffectedNode

// MarshalJSON renders the metadata from its binary form, as rippled does,
// with DeliveredAmount under the RPC name delivered_amount.
func (m Metadata) MarshalJSON() ([]byte, error) {
	data, err := m.appendBinary(nil)
	if err != nil {
		return nil, err
	}
	fields, err := binarycodec.DecodeLedgerFields(data)
	if err != nil {
		return nil, err
	}
	if delivered, ok := fields["DeliveredAmount"]; ok {
		delete(fields, "DeliveredAmount")
		fields["delivered_amount"] = delivered
	}
	return json.Marshal(fields)
}

// Field headers of the metadata object's fields.
var (
	transactionIndexHeader  = []byte{0x20, 0x1C}
	parentBatchIDHeader     = []byte{0x50, 0x24}
	deliveredAmountHeader   = []byte{0x60, 0x12}
	affectedNodesHeader     = []byte{0xF8}
	arrayEndMarker          = []byte{0xF1}
	transactionResultHeader = []byte{0x03, 0x10}
)

// appendBinary appends the canonical binary form of m to dst. Affected nodes
// are written from their binary form in LedgerIndex order.
func (m *Metadata) appendBinary(dst []byte) ([]byte, error) {
	code, err := definitions.Get().TransactionResultCode(m.TransactionResult.String())
	if err != nil {
		return nil, err
	}
	if code < 0 || code > math.MaxUint8 {
		return nil, fmt.Errorf("transaction result %s (%d) is not a UInt8", m.TransactionResult, code)
	}
	nodes := m.AffectedNodes
	if !slices.IsSortedFunc(nodes, compareLedgerIndex) {
		nodes = slices.Clone(nodes)
		slices.SortFunc(nodes, compareLedgerIndex)
	}
	size := 64
	for i := range nodes {
		size += len(nodes[i].Binary)
	}
	dst = slices.Grow(dst, size)
	dst = binary.BigEndian.AppendUint32(append(dst, transactionIndexHeader...), m.TransactionIndex)
	if m.ParentBatchID != nil {
		dst = append(append(dst, parentBatchIDHeader...), m.ParentBatchID[:]...)
	}
	if m.DeliveredAmount != nil {
		amount, err := types.EncodeDecodedValue("Amount", deliveredAmountValue(*m.DeliveredAmount))
		if err != nil {
			return nil, fmt.Errorf("DeliveredAmount: %w", err)
		}
		dst = append(append(dst, deliveredAmountHeader...), amount...)
	}
	dst = append(dst, affectedNodesHeader...)
	for i := range nodes {
		if len(nodes[i].Binary) == 0 {
			return nil, fmt.Errorf("affected node %s has no binary form", nodes[i].LedgerIndex)
		}
		dst = append(dst, nodes[i].Binary...)
	}
	dst = append(dst, arrayEndMarker...)
	return append(append(dst, transactionResultHeader...), byte(code)), nil
}

func compareLedgerIndex(a, b AffectedNode) int {
	return strings.Compare(a.LedgerIndex, b.LedgerIndex)
}

func deliveredAmountValue(a Amount) any {
	switch {
	case a.IsMPT():
		return map[string]any{"value": a.Value(), "mpt_issuance_id": a.MPTIssuanceID()}
	case a.Currency == "":
		return a.Value()
	default:
		return map[string]any{"value": a.Value(), "currency": a.Currency, "issuer": a.Issuer}
	}
}
