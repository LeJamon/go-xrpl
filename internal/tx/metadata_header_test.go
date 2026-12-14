package tx

import (
	"bytes"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
)

func TestMetadataFieldHeadersMatchDefinitions(t *testing.T) {
	for name, header := range map[string][]byte{
		"TransactionIndex":  transactionIndexHeader,
		"ParentBatchID":     parentBatchIDHeader,
		"DeliveredAmount":   deliveredAmountHeader,
		"AffectedNodes":     affectedNodesHeader,
		"ArrayEndMarker":    arrayEndMarker,
		"TransactionResult": transactionResultHeader,
	} {
		want, err := serdes.DefaultFieldIDCodec().Encode(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(header, want) {
			t.Errorf("%s header = %X, want %X", name, header, want)
		}
	}
}
