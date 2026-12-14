package state

import (
	"fmt"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
)

// AffectedNode is one element of the AffectedNodes array of transaction
// metadata.
type AffectedNode struct {
	// NodeType is "CreatedNode", "ModifiedNode", or "DeletedNode"
	NodeType string

	// LedgerEntryType is the type of ledger entry
	LedgerEntryType string

	// LedgerIndex is the key of the entry
	LedgerIndex string

	// Binary is the canonical encoding of the node: its wrapper field header,
	// fields and object end marker.
	Binary []byte
}

// Fields decodes the node's inner object.
func (n AffectedNode) Fields() (map[string]any, error) {
	decoded, err := binarycodec.DecodeLedgerFields(n.Binary)
	if err != nil {
		return nil, err
	}
	inner, ok := decoded[n.NodeType].(map[string]any)
	if !ok || len(decoded) != 1 {
		return nil, fmt.Errorf("affected node %s is not a single %s", n.LedgerIndex, n.NodeType)
	}
	return inner, nil
}

// NewFields returns the node's decoded NewFields, or nil when it has none or
// does not decode.
func (n AffectedNode) NewFields() map[string]any { return n.section("NewFields") }

// FinalFields returns the node's decoded FinalFields, or nil when it has none
// or does not decode.
func (n AffectedNode) FinalFields() map[string]any { return n.section("FinalFields") }

// PreviousFields returns the node's decoded PreviousFields, or nil when it has
// none or does not decode.
func (n AffectedNode) PreviousFields() map[string]any { return n.section("PreviousFields") }

// PreviousTxnID returns the node-level PreviousTxnID, or "" when absent.
func (n AffectedNode) PreviousTxnID() string {
	id, _ := n.field("PreviousTxnID").(string)
	return id
}

// PreviousTxnLgrSeq returns the node-level PreviousTxnLgrSeq, or 0 when absent.
func (n AffectedNode) PreviousTxnLgrSeq() uint32 {
	seq, _ := n.field("PreviousTxnLgrSeq").(uint32)
	return seq
}

func (n AffectedNode) section(name string) map[string]any {
	fields, _ := n.field(name).(map[string]any)
	return fields
}

func (n AffectedNode) field(name string) any {
	inner, err := n.Fields()
	if err != nil {
		return nil
	}
	return inner[name]
}
