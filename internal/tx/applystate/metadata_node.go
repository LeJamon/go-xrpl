package applystate

import (
	"encoding/binary"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// Field headers of an affected node's own fields.
const (
	createdNodeHeader       = 0xE3
	deletedNodeHeader       = 0xE4
	modifiedNodeHeader      = 0xE5
	previousFieldsHeader    = 0xE6
	finalFieldsHeader       = 0xE7
	newFieldsHeader         = 0xE8
	objectEndMarker         = 0xE1
	ledgerEntryTypeHeader   = 0x11
	previousTxnLgrSeqHeader = 0x25
	previousTxnIDHeader     = 0x55
	ledgerIndexHeader       = 0x56
)

// nodeOverhead bounds the bytes of a node outside its field sections.
const nodeOverhead = 96

// nodeWriter assembles the canonical binary form of one affected node. Its
// fields must be appended in canonical order: the node-level fields, then
// PreviousFields, FinalFields and NewFields.
type nodeWriter struct {
	buf []byte
}

func newNodeWriter(header byte, entryType entry.Type, sizeHint int) nodeWriter {
	buf := make([]byte, 0, sizeHint+nodeOverhead)
	return nodeWriter{buf: append(buf, header, ledgerEntryTypeHeader, byte(entryType>>8), byte(entryType))}
}

// previousTxn writes the node-level pointer to the transaction that last
// modified the entry.
func (w *nodeWriter) previousTxn(id [32]byte, seq uint32) {
	w.buf = binary.BigEndian.AppendUint32(append(w.buf, previousTxnLgrSeqHeader), seq)
	w.buf = append(append(w.buf, previousTxnIDHeader), id[:]...)
}

func (w *nodeWriter) ledgerIndex(key [32]byte) {
	w.buf = append(append(w.buf, ledgerIndexHeader), key[:]...)
}

// section writes e's fields that metadata records in section as the object
// field header. An empty object is omitted unless keepEmpty is set.
func (w *nodeWriter) section(header byte, section entry.MetaSection, e, cur entry.Entry, keepEmpty bool) error {
	start := len(w.buf)
	buf, err := e.AppendMetaFields(append(w.buf, header), section, cur)
	if err != nil {
		return err
	}
	if len(buf) == start+1 && !keepEmpty {
		w.buf = buf[:start]
		return nil
	}
	w.buf = append(buf, objectEndMarker)
	return nil
}

// changes writes the PreviousFields section of a modified or deleted node:
// orig's values of the fields that cur changed. rippled also records, as a
// not-present value that serializes to nothing, each PreviousFields-eligible
// field that orig lacks and cur sets, so such a node carries an empty
// PreviousFields object.
func (w *nodeWriter) changes(orig, cur entry.Entry) error {
	return w.section(previousFieldsHeader, entry.MetaPreviousFields, orig, cur, entry.AddsChangeOrigField(orig, cur))
}

func (w *nodeWriter) node(nodeType string, entryType entry.Type, key [32]byte) state.AffectedNode {
	return state.AffectedNode{
		NodeType:        nodeType,
		LedgerEntryType: entryType.String(),
		LedgerIndex:     protocol.UpperHex(key[:]),
		Binary:          append(w.buf, objectEndMarker),
	}
}
