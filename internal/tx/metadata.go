package tx

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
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

// MarshalJSON implements custom JSON marshaling for Metadata to match rippled format
func (m Metadata) MarshalJSON() ([]byte, error) {
	// Build the output structure matching rippled's format
	output := make(map[string]any)

	// Sort AffectedNodes by LedgerIndex (ascending) to match rippled's ordering
	sortedNodes := make([]AffectedNode, len(m.AffectedNodes))
	copy(sortedNodes, m.AffectedNodes)
	sort.Slice(sortedNodes, func(i, j int) bool {
		return sortedNodes[i].LedgerIndex < sortedNodes[j].LedgerIndex
	})

	// AffectedNodes with nested structure
	affectedNodes := make([]map[string]any, 0, len(sortedNodes))
	for _, node := range sortedNodes {
		nodeJSON, err := affectedNodeToRippledFormat(node)
		if err != nil {
			return nil, err
		}
		affectedNodes = append(affectedNodes, nodeJSON)
	}
	output["AffectedNodes"] = affectedNodes

	// TransactionIndex
	output["TransactionIndex"] = m.TransactionIndex

	// TransactionResult as string
	output["TransactionResult"] = m.TransactionResult.String()

	// delivered_amount (snake_case per rippled format)
	// Use "unavailable" for legacy compatibility when not explicitly set
	if m.DeliveredAmount != nil {
		output["delivered_amount"] = m.DeliveredAmount
	}

	// ParentBatchID for inner batch transactions
	// Reference: rippled TxMeta.cpp getAsObject() lines 257-258
	if m.ParentBatchID != nil {
		output["ParentBatchID"] = protocol.UpperHex(m.ParentBatchID[:])
	}

	return json.Marshal(output)
}

// affectedNodeToRippledFormat converts an AffectedNode to rippled's nested
// format for JSON output. It wraps the shared inner-node assembly so the
// RPC/JSON metadata and the binary/consensus metadata (MetadataToMap) stay in
// lockstep — including the empty `PreviousFields: {}` (E6 E1) marker and the
// DeletedNode PreviousTxnID placement.
func affectedNodeToRippledFormat(n AffectedNode) (map[string]any, error) {
	return map[string]any{
		n.NodeType: buildAffectedNodeInner(n),
	}, nil
}

// buildAffectedNodeInner assembles the inner content of a single AffectedNode
// (the object under "CreatedNode"/"ModifiedNode"/"DeletedNode"). It is the
// single source of truth shared by the JSON serializer
// (affectedNodeToRippledFormat) and the binary serializer (MetadataToMap), so
// the two encodings can never drift.
//
// The emission rules mirror rippled's ApplyStateTable:
//   - LedgerEntryType / LedgerIndex are always present.
//   - PreviousTxnID + PreviousTxnLgrSeq are emitted as a pair, both or neither
//     (one `if (!prevTxID.isZero())` guard, ApplyStateTable.cpp:560-572), and
//     only for ModifiedNode. On a DeletedNode rippled carries the prior-txn
//     info inside FinalFields via sMD_DeleteFinal, not at the node level; on a
//     CreatedNode there is no prior txn.
//   - FinalFields / PreviousFields / NewFields are omitted when empty, except
//     that an EmitEmptyPreviousFields signal forces an empty `PreviousFields:
//     {}` marker (the E6 E1 wire case) even when no orig value was recorded.
func buildAffectedNodeInner(n AffectedNode) map[string]any {
	inner := make(map[string]any)

	inner["LedgerEntryType"] = n.LedgerEntryType
	inner["LedgerIndex"] = n.LedgerIndex

	if n.NodeType == "ModifiedNode" && n.PreviousTxnID != "" && !isZeroHashHex(n.PreviousTxnID) {
		inner["PreviousTxnID"] = n.PreviousTxnID
		inner["PreviousTxnLgrSeq"] = n.PreviousTxnLgrSeq
	}

	if len(n.FinalFields) > 0 {
		inner["FinalFields"] = n.FinalFields
	}

	if len(n.PreviousFields) > 0 {
		inner["PreviousFields"] = n.PreviousFields
	} else if n.EmitEmptyPreviousFields {
		inner["PreviousFields"] = map[string]any{}
	}

	if len(n.NewFields) > 0 {
		inner["NewFields"] = n.NewFields
	}

	return inner
}

func isZeroHashHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range 64 {
		if s[i] != '0' {
			return false
		}
	}
	return true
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
