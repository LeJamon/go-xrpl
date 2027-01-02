package applystate

import (
	"bytes"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
)

func TestNodeFieldHeadersMatchDefinitions(t *testing.T) {
	for name, header := range map[string]byte{
		"CreatedNode":       createdNodeHeader,
		"DeletedNode":       deletedNodeHeader,
		"ModifiedNode":      modifiedNodeHeader,
		"PreviousFields":    previousFieldsHeader,
		"FinalFields":       finalFieldsHeader,
		"NewFields":         newFieldsHeader,
		"ObjectEndMarker":   objectEndMarker,
		"LedgerEntryType":   ledgerEntryTypeHeader,
		"PreviousTxnLgrSeq": previousTxnLgrSeqHeader,
		"PreviousTxnID":     previousTxnIDHeader,
		"LedgerIndex":       ledgerIndexHeader,
	} {
		want, err := serdes.DefaultFieldIDCodec().Encode(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal([]byte{header}, want) {
			t.Errorf("%s header = %X, want %X", name, header, want)
		}
	}
}
