// Package metatest builds transaction metadata for tests.
package metatest

import (
	"maps"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
)

// Node returns an affected node of nodeType whose inner object holds
// LedgerEntryType, LedgerIndex and fields, encoded by the binary codec.
func Node(tb testing.TB, nodeType, entryType, index string, fields map[string]any) state.AffectedNode {
	tb.Helper()
	inner := map[string]any{"LedgerEntryType": entryType, "LedgerIndex": index}
	maps.Copy(inner, fields)
	data, err := binarycodec.EncodeBytesTrusted(map[string]any{nodeType: inner})
	if err != nil {
		tb.Fatalf("encode %s: %v", nodeType, err)
	}
	return state.AffectedNode{NodeType: nodeType, LedgerEntryType: entryType, LedgerIndex: index, Binary: data}
}
